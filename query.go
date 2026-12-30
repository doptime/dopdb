package dopdb

import (
	"cmp"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// ----------------------------------------------------------------------------
// The query engine.
//
// Mongo evaluated filters, sorts and projections server-side. KVRocks has no
// query language at all, so the same work happens here, in-process, over the
// decoded documents of one collection hash. The FILTER DIALECT IS UNCHANGED —
// the operators below are exactly the allowlist in sanitize.go, so the HTTP wire
// protocol, the client types and the docs did not have to move. What changed is
// only where the evaluation happens.
//
// Consequences worth stating plainly, because they are real:
//   - An unscoped Find/Count/FindOne with a filter reads every document of the
//     collection. Under an owner scope it reads the caller's own (index.go).
//   - Only the fields the filter and the sort name are decoded (lazy.go).
//   - There is no index-backed ordering. Sort happens on the matches.
//   - Sorting orders different types by typeRank, so it is total and never panics.
//     Comparing in a FILTER does not cross types: {age: {$gt: 5}} is about numbers,
//     and a document whose age is a string does not match.
//
// spec/vectors/query.json is the dialect as data; both engines run every line.
// ----------------------------------------------------------------------------

// idsIn returns the ids a filter restricts itself to, by {_id: "a"}, {_id: {$eq: "a"}} or
// {_id: {$in: [...]}} at the top level or under $and. ok is false when it does not. An
// id is always a string, so other values in the list cannot match and are left out.
func idsIn(filter M) (ids []string, ok bool) {
	switch c := filter["_id"].(type) {
	case string:
		return []string{c}, true
	case map[string]any:
		if s, isStr := c["$eq"].(string); isStr {
			return []string{s}, true
		}
		if list, isList := asSlice(c["$in"]); isList {
			seen := map[string]bool{}
			for _, v := range list {
				if s, isStr := v.(string); isStr && !seen[s] {
					seen[s] = true
					ids = append(ids, s)
				}
			}
			return ids, true
		}
	}
	subs, _ := asSlice(filter["$and"])
	for _, s := range subs {
		if f, isF := asFilter(s); isF {
			if ids, ok := idsIn(f); ok {
				return ids, true
			}
		}
	}
	return nil, false
}

// matchFilter reports whether doc satisfies filter. filter must already have
// passed SanitizeFilter; unknown operators are treated as non-matching rather
// than as errors, so a hostile filter can never widen a result set.
func matchFilter(doc map[string]any, filter M) bool {
	for k, cond := range filter {
		switch k {
		case "$and":
			subs, ok := asSlice(cond)
			if !ok {
				return false
			}
			for _, s := range subs {
				sm, ok := asFilter(s)
				if !ok || !matchFilter(doc, sm) {
					return false
				}
			}
		case "$or":
			subs, ok := asSlice(cond)
			if !ok {
				return false
			}
			any := false
			for _, s := range subs {
				if sm, ok := asFilter(s); ok && matchFilter(doc, sm) {
					any = true
					break
				}
			}
			if !any {
				return false
			}
		case "$nor":
			subs, ok := asSlice(cond)
			if !ok {
				return false
			}
			for _, s := range subs {
				if sm, ok := asFilter(s); ok && matchFilter(doc, sm) {
					return false
				}
			}
		default:
			if strings.HasPrefix(k, "$") {
				return false // top-level operator outside the logical set
			}
			if !matchField(doc, k, cond) {
				return false
			}
		}
	}
	return true
}

// matchField evaluates one `field: condition` pair. condition is either an
// operator document ({$gt: 3}) or a literal to compare for equality.
func matchField(doc map[string]any, path string, cond any) bool {
	val, present := lookupPath(doc, path)
	if om, ok := operatorDoc(cond); ok {
		return matchOperators(val, present, om)
	}
	return valueMatches(val, present, cond)
}

// operatorDoc reports whether cond is an operator document — a map whose keys
// all start with '$'. A map with plain keys is an embedded-document equality
// comparison, exactly as in the previous engine.
func operatorDoc(cond any) (map[string]any, bool) {
	m, ok := cond.(map[string]any)
	if !ok || len(m) == 0 {
		return nil, false
	}
	for k := range m {
		if !strings.HasPrefix(k, "$") {
			return nil, false
		}
	}
	return m, true
}

func matchOperators(val any, present bool, ops map[string]any) bool {
	// $regex and $options are one operator split across two keys.
	if rx, hasRx := ops["$regex"]; hasRx {
		opts, _ := ops["$options"].(string)
		if !matchRegex(val, present, rx, opts) {
			return false
		}
	}
	for op, arg := range ops {
		switch op {
		case "$regex", "$options":
			// handled above
		case "$eq":
			if !valueMatches(val, present, arg) {
				return false
			}
		case "$ne":
			if valueMatches(val, present, arg) {
				return false
			}
		case "$gt", "$gte", "$lt", "$lte":
			if !matchCompare(val, present, op, arg) {
				return false
			}
		case "$in":
			if !matchIn(val, present, arg) {
				return false
			}
		case "$nin":
			if matchIn(val, present, arg) {
				return false
			}
		case "$exists":
			want, ok := asBool(arg)
			if !ok || present != want {
				return false
			}
		case "$type":
			if !present || !matchType(val, arg) {
				return false
			}
		case "$size":
			arr, ok := val.([]any)
			if !present || !ok {
				return false
			}
			n, ok := asFloat(arg)
			if !ok || float64(len(arr)) != n {
				return false
			}
		case "$all":
			want, ok := asSlice(arg)
			if !present || !ok {
				return false
			}
			for _, w := range want {
				if !valueMatches(val, true, w) {
					return false
				}
			}
		case "$elemMatch":
			sub, ok := asFilter(arg)
			if !present || !ok {
				return false
			}
			arr, ok := val.([]any)
			if !ok {
				return false
			}
			hit := false
			for _, e := range arr {
				em, ok := e.(map[string]any)
				if !ok {
					// scalar element: apply the condition to the element itself
					if matchOperators(e, true, mustOperatorDoc(sub)) {
						hit = true
						break
					}
					continue
				}
				if matchFilter(em, sub) {
					hit = true
					break
				}
			}
			if !hit {
				return false
			}
		case "$mod":
			pair, ok := asSlice(arg)
			if !present || !ok || len(pair) != 2 {
				return false
			}
			div, ok1 := asFloat(pair[0])
			rem, ok2 := asFloat(pair[1])
			num, ok3 := asFloat(val)
			// truncate BEFORE testing for zero: 0.5 truncates to a zero divisor
			if div = math.Trunc(div); !ok1 || !ok2 || !ok3 || div == 0 {
				return false
			}
			if math.Mod(math.Trunc(num), div) != rem {
				return false
			}
		case "$not":
			sub, ok := operatorDoc(arg)
			if !ok {
				return false
			}
			if matchOperators(val, present, sub) {
				return false
			}
		default:
			return false // outside the allowlist: never matches
		}
	}
	return true
}

// mustOperatorDoc adapts a plain filter map to the operator form used when
// $elemMatch is applied to an array of scalars.
func mustOperatorDoc(m M) map[string]any {
	out := map[string]any{}
	for k, v := range m {
		if strings.HasPrefix(k, "$") {
			out[k] = v
		}
	}
	return out
}

// valueMatches implements equality with the array semantics of the previous
// engine: a field holding an array matches if the array itself equals the
// operand OR any element does.
func valueMatches(val any, present bool, want any) bool {
	if !present {
		return want == nil
	}
	if equalValues(val, want) {
		return true
	}
	if arr, ok := val.([]any); ok {
		for _, e := range arr {
			if equalValues(e, want) {
				return true
			}
		}
	}
	return false
}

func matchCompare(val any, present bool, op string, arg any) bool {
	if !present {
		return false
	}
	test := func(v any) bool {
		x := arg
		if _, isTime := v.(time.Time); isTime {
			if t, ok := parseTime(arg); ok {
				x = t // JSON has no date type, so a filter spells one as a string
			}
		}
		if typeRank(v) != typeRank(x) {
			return false
		}
		c, ok := compareValues(v, x)
		if !ok {
			return false
		}
		switch op {
		case "$gt":
			return c > 0
		case "$gte":
			return c >= 0
		case "$lt":
			return c < 0
		case "$lte":
			return c <= 0
		}
		return false
	}
	if test(val) {
		return true
	}
	if arr, ok := val.([]any); ok {
		for _, e := range arr {
			if test(e) {
				return true
			}
		}
	}
	return false
}

// parseTime reads a filter's spelling of an instant: RFC 3339, or a bare date
// (midnight UTC).
func parseTime(v any) (time.Time, bool) {
	switch t := v.(type) {
	case time.Time:
		return t, true
	case string:
		if len(t) == len("2006-01-02") {
			d, err := time.Parse("2006-01-02", t)
			return d, err == nil
		}
		d, err := time.Parse(time.RFC3339Nano, t)
		return d, err == nil
	}
	return time.Time{}, false
}

func matchIn(val any, present bool, arg any) bool {
	want, ok := asSlice(arg)
	if !ok {
		return false
	}
	for _, w := range want {
		if valueMatches(val, present, w) {
			return true
		}
	}
	return false
}

// maxRegexLen bounds a caller-supplied pattern. Go's RE2 runs in linear time, so
// this is about compile cost and cache hygiene rather than backtracking.
const maxRegexLen = 512

// regexCache maps "flags\x00pattern" to its compiled form (nil = uncompilable). It is
// bounded: the patterns come from callers, and a cache that never forgets is a memory
// leak anybody can drive.
var (
	regexMu    sync.RWMutex
	regexCache = map[string]*regexp.Regexp{}
)

const maxCachedRegexes = 1000

// compileRegex compiles a filter pattern once and reuses it.
//
// This used to compile inside the per-document loop, so a $regex filter over a
// 20k-document collection compiled the same pattern 20,000 times — measured at
// roughly 2x the wall time and 4x the allocations of the same query without a
// regex. The filter is evaluated per document by construction; the pattern is
// not per document.
func compileRegex(pat, flags string) *regexp.Regexp {
	if len(pat) > maxRegexLen {
		return nil
	}
	key := flags + "\x00" + pat
	regexMu.RLock()
	re, ok := regexCache[key]
	regexMu.RUnlock()
	if ok {
		return re
	}
	full := pat
	if flags != "" {
		full = "(?" + flags + ")" + pat
	}
	re, err := regexp.Compile(full)
	if err != nil {
		re = nil
	}
	regexMu.Lock()
	if len(regexCache) >= maxCachedRegexes {
		clear(regexCache)
	}
	regexCache[key] = re
	regexMu.Unlock()
	return re
}

func matchRegex(val any, present bool, pattern any, opts string) bool {
	if !present {
		return false
	}
	pat, ok := pattern.(string)
	if !ok {
		return false
	}
	var flags string
	for _, o := range opts {
		switch o {
		case 'i', 'm', 's':
			flags += string(o)
		}
	}
	re := compileRegex(pat, flags)
	if re == nil {
		return false
	}
	test := func(v any) bool {
		s, ok := v.(string)
		return ok && re.MatchString(s)
	}
	if test(val) {
		return true
	}
	if arr, ok := val.([]any); ok {
		for _, e := range arr {
			if test(e) {
				return true
			}
		}
	}
	return false
}

// matchType accepts the JSON-flavoured type names dopdb's wire protocol uses.
// Mongo's numeric BSON type codes have no meaning here and are rejected.
func matchType(val any, arg any) bool {
	want, ok := arg.(string)
	if !ok {
		return false
	}
	got := typeName(val)
	switch strings.ToLower(want) {
	case "number", "double", "int", "long", "decimal":
		return got == "number"
	case "bool", "boolean":
		return got == "bool"
	case "string":
		return got == "string"
	case "array":
		return got == "array"
	case "object":
		return got == "object"
	case "null":
		return got == "null"
	case "date", "timestamp":
		return got == "date"
	}
	return false
}

func typeName(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case bool:
		return "bool"
	case string:
		return "string"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	case time.Time:
		return "date"
	}
	if _, ok := asFloat(v); ok {
		return "number"
	}
	return "unknown"
}

// ---- field access ----------------------------------------------------------

// lookupPath resolves a dot path against a decoded document. Intermediate
// arrays are traversed the way the previous engine did: "tags.name" against
// {tags:[{name:"a"}]} yields ["a"].
func lookupPath(doc map[string]any, path string) (any, bool) {
	parts := strings.Split(path, ".")
	var cur any = doc
	for i, p := range parts {
		switch node := cur.(type) {
		case map[string]any:
			v, ok := node[p]
			if !ok {
				return nil, false
			}
			cur = v
		case []any:
			// collect the sub-path from every element that has it
			var out []any
			for _, e := range node {
				if em, ok := e.(map[string]any); ok {
					if v, ok := em[p]; ok {
						out = append(out, v)
					}
				}
			}
			if len(out) == 0 {
				return nil, false
			}
			if i == len(parts)-1 {
				return out, true
			}
			cur = out
		default:
			return nil, false
		}
	}
	return cur, true
}

// ---- value comparison ------------------------------------------------------

// typeRank gives a total order across types so sorting a heterogeneous field is
// deterministic. This is dopdb's own ordering, not BSON's.
func typeRank(v any) int {
	switch v.(type) {
	case nil:
		return 0
	case json.Number:
		return 1 // a number, despite being a named string type
	case bool:
		return 3
	case string:
		return 2
	case time.Time:
		return 4
	case []any:
		return 5
	case map[string]any:
		return 6
	}
	if _, ok := asFloat(v); ok {
		return 1
	}
	return 7
}

// compareValues returns -1/0/+1 and whether the two values are comparable at
// all. Values of different types compare by typeRank, so a sort never panics
// and never depends on map iteration order.
func compareValues(a, b any) (int, bool) {
	ra, rb := typeRank(a), typeRank(b)
	if ra != rb {
		if ra < rb {
			return -1, true
		}
		return 1, true
	}
	switch ra {
	case 0:
		return 0, true
	case 1:
		return compareNumbers(a, b), true
	case 2:
		return strings.Compare(a.(string), b.(string)), true
	case 3:
		ba, bb := a.(bool), b.(bool)
		switch {
		case !ba && bb:
			return -1, true
		case ba && !bb:
			return 1, true
		}
		return 0, true
	case 4:
		ta, tb := a.(time.Time), b.(time.Time)
		switch {
		case ta.Before(tb):
			return -1, true
		case ta.After(tb):
			return 1, true
		}
		return 0, true
	}
	// arrays / objects / unknown: equal or incomparable
	if equalValues(a, b) {
		return 0, true
	}
	return 0, false
}

// compareNumbers orders two numbers. Two integers compare as integers: through float64
// 9007199254740993 equals 9007199254740992, and a 64-bit id matches its neighbour.
func compareNumbers(a, b any) int {
	x, ok1 := asInt(a)
	y, ok2 := asInt(b)
	if ok1 && ok2 {
		return cmp.Compare(x, y)
	}
	fa, _ := asFloat(a)
	fb, _ := asFloat(b)
	return cmp.Compare(fa, fb)
}

func asInt(v any) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case int:
		return int64(n), true
	case uint64:
		return int64(n), n <= math.MaxInt64
	case int8, int16, int32, uint8, uint16, uint32:
		f, _ := asFloat(n)
		return int64(f), true
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	}
	return 0, false
}

// equalValues is deep equality with numeric coercion (a document decoded from
// CBOR carries int64 where the JSON filter carries float64).
func equalValues(a, b any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if _, ok := asFloat(a); ok {
		_, ok = asFloat(b)
		return ok && compareNumbers(a, b) == 0
	}
	switch av := a.(type) {
	case string:
		bv, ok := b.(string)
		return ok && av == bv
	case bool:
		bv, ok := b.(bool)
		return ok && av == bv
	case time.Time:
		bv, ok := parseTime(b)
		return ok && av.Equal(bv)
	case []any:
		bv, ok := b.([]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		for i := range av {
			if !equalValues(av[i], bv[i]) {
				return false
			}
		}
		return true
	case map[string]any:
		bv, ok := b.(map[string]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		for k, x := range av {
			y, ok := bv[k]
			if !ok || !equalValues(x, y) {
				return false
			}
		}
		return true
	}
	return false
}

// asFloat coerces every numeric representation CBOR or JSON can produce.
//
// json.Number matters more than it looks: the JWT decoder uses UseNumber(), so a
// numeric `uid` claim arrives here as json.Number and lands straight in the
// owner predicate. Without this case it is neither a number nor a string to the
// comparator, so it equals nothing — the owner filter silently matches no rows,
// and a document written under a numeric uid becomes unreadable, unwritable and
// undeletable by its own owner.
func asFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int8:
		return float64(n), true
	case int16:
		return float64(n), true
	case int32:
		return float64(n), true
	case int64:
		return float64(n), true
	case uint:
		return float64(n), true
	case uint8:
		return float64(n), true
	case uint16:
		return float64(n), true
	case uint32:
		return float64(n), true
	case uint64:
		return float64(n), true
	}
	return 0, false
}

func asBool(v any) (bool, bool) {
	b, ok := v.(bool)
	return b, ok
}

func asSlice(v any) ([]any, bool) {
	s, ok := v.([]any)
	return s, ok
}

func asFilter(v any) (M, bool) {
	m, ok := v.(map[string]any)
	return M(m), ok
}

// ---- result shaping --------------------------------------------------------

// row is one candidate document: its id, the fields decoded so far (nil when nothing
// downstream reads them), and the stored bytes to hand back.
type row struct {
	id  string
	doc map[string]any
	raw string
}

// rowOrder is the comparison a result set is ordered by: the requested sort keys,
// with the document id as the final tiebreak so the order is total and stable.
type rowOrder struct{ keys []SortKey }

func (o rowOrder) less(a, b row) bool {
	for _, k := range o.keys {
		var x, y any
		if k.Field == "_id" {
			x, y = a.id, b.id
		} else {
			x, _ = lookupPath(a.doc, k.Field)
			y, _ = lookupPath(b.doc, k.Field)
		}
		c, ok := compareValues(x, y)
		if !ok || c == 0 {
			continue
		}
		if k.Asc {
			return c < 0
		}
		return c > 0
	}
	return a.id < b.id
}

// topN keeps only the best n rows seen, in O(n) memory and O(log n) per row.
//
// Without it, a query materialised every matching document and only then applied
// skip/limit — so `find({}, limit 10)` against a million-document collection held
// a million decoded documents in memory to return ten. The scan is still
// O(collection) (KVRocks has no index to consult), but the memory is now bounded
// by what the caller actually asked for.
type topN struct {
	rows  []row // max-heap by order: the worst retained row sits at index 0
	n     int
	order rowOrder
}

func newTopN(n int, order rowOrder) *topN {
	return &topN{rows: make([]row, 0, n+1), n: n, order: order}
}

// worse reports whether rows[i] should be evicted before rows[j] — that is,
// whether rows[i] sorts AFTER rows[j] and so is further from the answer.
func (t *topN) worse(i, j int) bool { return t.order.less(t.rows[j], t.rows[i]) }

// push adds a row, keeping the WORST retained row at the root so it is the one
// evicted when the heap is over capacity.
func (t *topN) push(r row) {
	t.rows = append(t.rows, r)
	i := len(t.rows) - 1
	for i > 0 {
		p := (i - 1) / 2
		if !t.worse(i, p) { // child no worse than parent: heap property holds
			break
		}
		t.rows[p], t.rows[i] = t.rows[i], t.rows[p]
		i = p
	}
	if len(t.rows) > t.n {
		t.popWorst()
	}
}

func (t *topN) popWorst() {
	last := len(t.rows) - 1
	t.rows[0] = t.rows[last]
	t.rows = t.rows[:last]
	i := 0
	for {
		l, r, worst := 2*i+1, 2*i+2, i
		if l < len(t.rows) && t.worse(l, worst) {
			worst = l
		}
		if r < len(t.rows) && t.worse(r, worst) {
			worst = r
		}
		if worst == i {
			return
		}
		t.rows[i], t.rows[worst] = t.rows[worst], t.rows[i]
		i = worst
	}
}

// sorted drains the heap into ascending order.
func (t *topN) sorted() []row {
	out := t.rows
	sort.SliceStable(out, func(i, j int) bool { return t.order.less(out[i], out[j]) })
	return out
}

// effectiveSortKeys resolves the sort directives a FindOpt asks for.
func effectiveSortKeys(opt FindOpt) []SortKey {
	if len(opt.SortKeys) > 0 {
		return opt.SortKeys
	}
	if len(opt.Sort) > 0 {
		return sortKeysFromMap(opt.Sort)
	}
	return nil
}

// retainCap is how many rows a query has to keep to answer it, or 0 when it must
// keep everything (no limit given).
func retainCap(opt FindOpt) int {
	if opt.Limit <= 0 {
		return 0
	}
	n := opt.Limit
	if opt.Skip > 0 {
		n += opt.Skip
	}
	if n > 1<<20 { // absurd skip: fall back to unbounded rather than over-allocate
		return 0
	}
	return int(n)
}

// keeper collects matches: the best n when the query has a limit, all of them when it
// does not, and each id once (HSCAN may repeat elements while the server resizes).
type keeper struct {
	order rowOrder
	heap  *topN
	rows  []row
	seen  map[string]struct{}
}

func newKeeper(n int, order rowOrder) *keeper {
	k := &keeper{order: order, seen: map[string]struct{}{}}
	if n > 0 {
		k.heap = newTopN(n, order)
	}
	return k
}

func (k *keeper) push(r row) {
	if _, dup := k.seen[r.id]; dup {
		return
	}
	k.seen[r.id] = struct{}{}
	if k.heap != nil {
		k.heap.push(r)
	} else {
		k.rows = append(k.rows, r)
	}
}

func (k *keeper) sorted() []row {
	if k.heap != nil {
		return k.heap.sorted()
	}
	sort.Slice(k.rows, func(i, j int) bool { return k.order.less(k.rows[i], k.rows[j]) })
	return k.rows
}

// pageOf applies skip and limit.
func pageOf(rows []row, opt FindOpt) []row {
	rows = rows[min(max(opt.Skip, 0), int64(len(rows))):]
	if opt.Limit > 0 {
		rows = rows[:min(opt.Limit, int64(len(rows)))]
	}
	return rows
}

// project replaces each row's document with its projection.
func project(rows []row, proj M) ([]row, error) {
	if len(proj) == 0 {
		return rows, nil
	}
	for i := range rows {
		doc, err := decodeDoc([]byte(rows[i].raw))
		if err != nil {
			return nil, err
		}
		doc["_id"] = rows[i].id
		out := applyProjection(doc, proj)
		b, err := encodeCBOR(out)
		if err != nil {
			return nil, fmt.Errorf("dopdb: project: %w", err)
		}
		rows[i].doc, rows[i].raw = out, string(b)
	}
	return rows, nil
}

// sortKeysFromMap turns the unordered Sort map into ordered directives. Map
// iteration is randomised in Go, so the field names are sorted first to keep a
// multi-key Sort map at least deterministic; SortKeys remains the way to state
// an intended order.
func sortKeysFromMap(m M) []SortKey {
	names := make([]string, 0, len(m))
	for k := range m {
		names = append(names, k)
	}
	sort.Strings(names)
	out := make([]SortKey, 0, len(names))
	for _, k := range names {
		asc := true
		if f, ok := asFloat(m[k]); ok && f < 0 {
			asc = false
		}
		if b, ok := m[k].(bool); ok && !b {
			asc = false
		}
		out = append(out, SortKey{Field: k, Asc: asc})
	}
	return out
}

// applyProjection returns a copy of doc restricted (or reduced) by proj.
// Include mode and exclude mode are mutually exclusive, as before; _id follows
// its own flag and is included by default in include mode.
func applyProjection(doc map[string]any, proj M) map[string]any {
	include := false
	for k, v := range proj {
		if k == "_id" {
			continue
		}
		if truthyProj(v) {
			include = true
			break
		}
	}
	out := map[string]any{}
	if include {
		for k, v := range proj {
			if !truthyProj(v) || k == "_id" {
				continue
			}
			if val, ok := lookupPath(doc, k); ok {
				setPath(out, k, val)
			}
		}
		if idv, ok := proj["_id"]; !ok || truthyProj(idv) {
			if v, ok := doc["_id"]; ok {
				out["_id"] = v
			}
		}
		return out
	}
	for k, v := range doc {
		out[k] = v
	}
	for k, v := range proj {
		if !truthyProj(v) {
			delete(out, k)
		}
	}
	return out
}

func truthyProj(v any) bool {
	if b, ok := v.(bool); ok {
		return b
	}
	if f, ok := asFloat(v); ok {
		return f != 0
	}
	return false
}

func setPath(dst map[string]any, path string, val any) {
	parts := strings.Split(path, ".")
	cur := dst
	for i, p := range parts {
		if i == len(parts)-1 {
			cur[p] = val
			return
		}
		next, ok := cur[p].(map[string]any)
		if !ok {
			next = map[string]any{}
			cur[p] = next
		}
		cur = next
	}
}

// setPathStrict is setPath for a value that is about to be stored: it refuses to
// replace a non-object on the way, which would destroy it.
func setPathStrict(dst map[string]any, path string, val any) error {
	parts := strings.Split(path, ".")
	for i, p := range parts[:len(parts)-1] {
		next, present := dst[p]
		m, ok := next.(map[string]any)
		if !ok {
			if present && next != nil {
				return fmt.Errorf("%w: %s holds %s", ErrFieldType, strings.Join(parts[:i+1], "."), typeName(next))
			}
			m = map[string]any{}
			dst[p] = m
		}
		dst = m
	}
	dst[parts[len(parts)-1]] = val
	return nil
}

// number is an increment: an exact integer, or a float.
type number struct {
	i     int64
	f     float64
	float bool
}

func intNumber(i int64) number     { return number{i: i} }
func floatNumber(f float64) number { return number{f: f, float: true} }

// addTo returns old + n. Integers add as integers, so a counter past 2^53 keeps
// counting. An integral result is stored as an integer: CBOR is typed, and 25.0 where
// the Go field is an int would not decode.
func (n number) addTo(old any, path string) (any, error) {
	if old == nil {
		old = int64(0)
	}
	f, ok := asFloat(old)
	if !ok {
		return nil, fmt.Errorf("%w: %s holds %s", ErrFieldType, path, typeName(old))
	}
	if i, isInt := asInt(old); isInt && !n.float {
		sum := i + n.i
		if (sum > i) != (n.i > 0) && n.i != 0 {
			return nil, fmt.Errorf("%w: %s would overflow a 64-bit integer", ErrFieldType, path)
		}
		return sum, nil
	}
	if !n.float {
		n.f = float64(n.i)
	}
	sum := f + n.f
	if math.IsInf(sum, 0) || math.IsNaN(sum) {
		return nil, fmt.Errorf("%w: %s would not be a finite number", ErrFieldType, path)
	}
	return normalize(sum), nil
}
