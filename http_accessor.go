package dopdb

import (
	"context"
	"encoding/json"
	"math"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync"
)

// ----------------------------------------------------------------------------
// The bridge between HTTP and the typed collections.
//
// The dispatcher knows a collection NAME and a command STRING at run time; the
// collections are generic. HttpCollection is the non-generic surface between them:
// one method, one request value. (v0.2 had five accessor interfaces with some seventy
// methods, most of them in a scoped and an unscoped version, and a dispatcher as long
// as all of them together.)
//
// By the time HttpExec runs, httpserve has authenticated the caller, checked the
// permission, matched the command to the collection's kind and checked the key count.
// What is left to the collection is parsing its own arguments and doing the work. An
// argument that does not parse is an error; it is never replaced by a default
// (?index=abc once meant index 0, and overwrote the head of the list).
// ----------------------------------------------------------------------------

// HttpCollection is any collection reachable over HTTP.
type HttpCollection interface {
	Collection() string
	Kind() Kind
	// HttpExec runs one command and returns the value to send as JSON.
	HttpExec(ctx context.Context, r *HttpReq) (any, error)
}

// HttpWatcher is implemented by collections that can stream changes.
type HttpWatcher interface {
	// HttpWatch calls ready once the subscription is live, then emit per event,
	// until ctx ends or emit fails.
	HttpWatch(ctx context.Context, r *HttpReq, ready func(), emit func(op, id string, doc any) error) error
}

// HttpReq is one authenticated data command.
type HttpReq struct {
	Cmd     string   // canonical upper-case name
	DS      string   // ?ds=; "" is the collection's own datasource
	Keys    []string // ?f=, with @-tags resolved
	Scope   Scope
	Query   url.Values
	Body    []byte
	Context map[string]any // "@name" -> server-controlled value, for json:"@name" fields
}

// Key returns the first ?f=.
func (r *HttpReq) Key() string {
	if len(r.Keys) == 0 {
		return ""
	}
	return r.Keys[0]
}

// Int reads an integer query parameter.
func (r *HttpReq) Int(name string, def int64) (int64, error) {
	s := r.Query.Get(name)
	if s == "" {
		return def, nil
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, invalid("?%s= must be an integer, got %q", name, s)
	}
	return n, nil
}

// Float reads a number; "inf", "+inf" and "-inf" are accepted, as in Redis.
func (r *HttpReq) Float(name string, def float64) (float64, error) {
	s := r.Query.Get(name)
	if s == "" {
		return def, nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) {
		return 0, invalid("?%s= must be a number, got %q", name, s)
	}
	return f, nil
}

// span reads ?start= and ?stop=, defaulting to everything.
func (r *HttpReq) span() (start, stop int64, err error) {
	if start, err = r.Int("start", 0); err != nil {
		return 0, 0, err
	}
	stop, err = r.Int("stop", -1)
	return start, stop, err
}

// member reads one required, non-null member of a JSON object body.
func (r *HttpReq) member(name string) (any, error) {
	m, err := parseObject(r.Body)
	if err != nil {
		return nil, err
	}
	if m[name] == nil {
		return nil, invalid(`%s body needs {"%s":<value>}`, r.Cmd, name)
	}
	return m[name], nil
}

func (r *HttpReq) list(name string) ([]any, error) {
	v, err := r.member(name)
	if err != nil {
		return nil, err
	}
	l, ok := v.([]any)
	if !ok {
		return nil, invalid(`%s body needs {"%s":[...]}`, r.Cmd, name)
	}
	return l, nil
}

// filter reads a FIND-style filter from ?q= or the body; neither means {}.
func (r *HttpReq) filter() (M, error) {
	src := []byte(r.Query.Get("q"))
	if len(src) == 0 {
		src = r.Body
	}
	if len(strings.TrimSpace(string(src))) == 0 {
		return M{}, nil
	}
	return parseObject(src)
}

// shape reads ?s= or ?p=: a JSON object of field -> number/boolean.
func (r *HttpReq) shape(name string) (M, error) {
	src := r.Query.Get(name)
	if src == "" {
		return nil, nil
	}
	m, err := parseObject([]byte(src))
	if err != nil {
		return nil, invalid("invalid ?%s=: expected a JSON object", name)
	}
	for k, v := range m {
		if k == "" || strings.Contains(k, "$") {
			return nil, invalid("invalid ?%s= field %q", name, k)
		}
		if _, isBool := v.(bool); !isBool {
			if _, isNum := asFloat(v); !isNum {
				return nil, invalid("invalid ?%s= value for %q (expected a number or a boolean)", name, k)
			}
		}
	}
	return m, nil
}

var okBody = map[string]any{"ok": true}

func errWrongCommand(cmd string) error { return invalid("%s is not served by this collection", cmd) }

// ---- registry ---------------------------------------------------------------

var (
	httpCollections   = map[string]HttpCollection{}
	httpCollectionsMu sync.RWMutex
)

// RegisterHttp makes a collection reachable by name. HttpOn calls it.
func RegisterHttp(c HttpCollection) {
	httpCollectionsMu.Lock()
	defer httpCollectionsMu.Unlock()
	httpCollections[c.Collection()] = c
}

// LookupHttp resolves a registered collection.
func LookupHttp(coll string) (HttpCollection, bool) {
	httpCollectionsMu.RLock()
	defer httpCollectionsMu.RUnlock()
	c, ok := httpCollections[coll]
	return c, ok
}

// RegisteredCollections returns the names of all registered collections.
func RegisteredCollections() []string {
	httpCollectionsMu.RLock()
	defer httpCollectionsMu.RUnlock()
	out := make([]string, 0, len(httpCollections))
	for k := range httpCollections {
		out = append(out, k)
	}
	return out
}

// ---- the Hash family --------------------------------------------------------

var (
	_ HttpCollection = (*Collection[string, any])(nil)
	_ HttpWatcher    = (*Collection[string, any])(nil)
)

// Limits of the HTTP surface; ts/src/server.ts has the same two.
const (
	defaultLimit = 100  // FIND and SQL without a limit
	maxLimit     = 1000 // the most they, HSCAN and HRANDFIELD return
)

// document is what a stored document looks like on the wire: V's JSON plus "_id".
//
// The id lives in the hash field, not in the document, so v0.2's Go engine left it out
// of FIND results unless V happened to declare a `json:"_id"` field; the TypeScript
// engine always sent it. A client that cannot tell which document it was given cannot
// update it, so both now always do.
type document struct {
	id string
	v  any
}

func (d document) MarshalJSON() ([]byte, error) {
	if m, ok := d.v.(map[string]any); ok && m != nil {
		cp := make(map[string]any, len(m)+1)
		for k, v := range m {
			cp[k] = v
		}
		cp["_id"] = d.id
		return json.Marshal(cp)
	}
	b, err := json.Marshal(d.v)
	if err != nil || len(b) < 2 || b[0] != '{' || hasIDField(reflect.TypeOf(d.v)) {
		return b, err
	}
	id, err := json.Marshal(d.id)
	if err != nil {
		return nil, err
	}
	out := append(append([]byte(`{"_id":`), id...), ',')
	if b[1] == '}' {
		out = out[:len(out)-1]
	}
	return append(out, b[1:]...), nil
}

func hasIDField(t reflect.Type) bool {
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t != nil && t.Kind() == reflect.Struct && idFieldIndex(t) >= 0
}

func (c *Collection[K, V]) document(raw, id string) (any, error) {
	v, err := c.decodeAt(raw, id)
	return document{id: id, v: v}, err
}

func (c *Collection[K, V]) documents(rows []row, projected bool) ([]any, error) {
	out := make([]any, len(rows))
	for i, r := range rows {
		if projected { // exactly the fields asked for, not V's zero values beside them
			out[i] = r.doc
			continue
		}
		var err error
		if out[i], err = c.document(r.raw, r.id); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// encodeBody turns a JSON object into the bytes to store. @-keys come only from the
// verified context, and the owner field only from the scope; whatever the client sent
// under those names is discarded.
func (c *Collection[K, V]) encodeBody(r *HttpReq, body map[string]any, key string) (string, error) {
	for k := range body {
		if strings.HasPrefix(k, "@") {
			delete(body, k)
		}
	}
	delete(body, "_id") // the key says which document this is
	isStruct := c.structType != nil
	if isStruct { // a free-form map must not end up storing the request context
		for k, v := range r.Context {
			body[k] = v
		}
		body["@field"] = key
	}
	if r.Scope.On() {
		body[r.Scope.Field] = c.ownerValue(r.Scope)
	}
	var v V
	if m, isMap := any(&v).(*map[string]any); isMap {
		*m = body // already exact: no round trip through float64
	} else {
		b, err := json.Marshal(body)
		if err != nil {
			return "", err
		}
		if err := json.Unmarshal(b, &v); err != nil {
			return "", invalid("%v", err)
		}
	}
	return c.encode(v)
}

// ownerValue is the caller's id as V's owner field wants it: a numeric claim still fits
// a string field, and a numeric string an integer one.
func (c *Collection[K, V]) ownerValue(s Scope) any {
	if c.structType != nil {
		if f, ok := fieldByJSONName(c.structType, s.Field); ok {
			switch f.Kind() {
			case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
				reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
				return json.Number(s.Owner)
			}
		}
	}
	return s.Owner
}

func fieldByJSONName(t reflect.Type, name string) (reflect.Type, bool) {
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		n, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if n == name || n == "" && f.Name == name {
			ft := f.Type
			for ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			return ft, true
		}
	}
	return nil, false
}

// HttpExec implements HttpCollection.
func (c *Collection[K, V]) HttpExec(ctx context.Context, r *HttpReq) (any, error) {
	b, key, s := c.backendRaw(r.DS), r.Key(), r.Scope
	switch r.Cmd {
	case "HGET":
		raw, err := b.getScoped(ctx, c.coll, key, s)
		if err != nil {
			return nil, err
		}
		return c.document(raw, key)

	case "HSET", "HSETNX":
		if _, err := parseKey[K](key); err != nil {
			return nil, err // a key no reader could decode must not be written
		}
		body, err := parseObject(r.Body)
		if err != nil {
			return nil, err
		}
		doc, err := c.encodeBody(r, body, key)
		if err != nil {
			return nil, err
		}
		// The key goes back to the caller: with ?f=@uuid only the server knows it.
		if r.Cmd == "HSET" {
			return map[string]any{"ok": true, "key": key}, b.put(ctx, c.coll, key, doc, s)
		}
		inserted, err := b.putIfAbsent(ctx, c.coll, key, doc)
		return map[string]any{"inserted": inserted, "key": key}, err

	case "HMSET":
		items, err := parseObject(r.Body)
		if err != nil {
			return nil, err
		}
		if len(items) == 0 {
			return nil, invalid("HMSET requires a body {id:{...}}")
		}
		ids, docs := make([]string, 0, len(items)), make([]string, 0, len(items))
		for id, v := range items {
			body, isObj := v.(map[string]any)
			if id == "" || !isObj {
				return nil, invalid("HMSET requires a body {id:{...}}; %q is not an object", id)
			}
			if _, err := parseKey[K](id); err != nil {
				return nil, err
			}
			doc, err := c.encodeBody(r, body, id)
			if err != nil {
				return nil, err
			}
			ids, docs = append(ids, id), append(docs, doc)
		}
		return okBody, b.putMany(ctx, c.coll, ids, docs, s)

	case "HMGET":
		docs, err := b.getMany(ctx, c.coll, r.Keys)
		if err != nil {
			return nil, err
		}
		out := make([]any, len(docs))
		for i, raw := range docs {
			if raw == nil {
				continue
			}
			if own, err := s.owns(*raw); err != nil {
				return nil, err
			} else if own { // someone else's document reads as missing
				if out[i], err = c.document(*raw, r.Keys[i]); err != nil {
					return nil, err
				}
			}
		}
		return out, nil

	case "HDEL", "DEL":
		n, err := b.del(ctx, c.coll, r.Keys, s)
		return map[string]any{"ok": true, "deleted": n}, err

	case "HEXISTS":
		_, err := b.getScoped(ctx, c.coll, key, s)
		return map[string]any{"exists": err == nil}, ignoreNoDoc(err)

	case "HGETALL":
		out := map[string]any{}
		err := b.each(ctx, c.coll, s, func(id, raw string) (err error) {
			out[id], err = c.document(raw, id)
			return err
		})
		return out, err

	case "HVALS":
		rows, err := b.find(ctx, c.coll, nil, FindOpt{}, s)
		if err != nil {
			return nil, err
		}
		return c.documents(rows, false)

	case "HKEYS":
		ids, err := b.ids(ctx, c.coll, s)
		if err != nil {
			return nil, err
		}
		return c.keysFromIDs(ids)

	case "HLEN":
		n, err := b.count(ctx, c.coll, s)
		return map[string]any{"len": n}, err

	case "HRANDFIELD":
		n, err := r.Int("count", 1)
		if err != nil {
			return nil, err
		}
		ids, err := b.sample(ctx, c.coll, int(min(max(n, 1), maxLimit)), s)
		if err != nil {
			return nil, err
		}
		return c.keysFromIDs(ids)

	case "HSCAN", "HSCANNOVALUES":
		n, err := r.Int("count", 10)
		if err != nil {
			return nil, err
		}
		cursor := r.Query.Get("cursor")
		if cursor == "" {
			cursor = "0"
		}
		ids, raws, next, err := b.scan(ctx, c.coll, r.Query.Get("match"), cursor, min(max(n, 1), maxLimit), s)
		if err != nil {
			return nil, err
		}
		keys, err := c.keysFromIDs(ids)
		if err != nil {
			return nil, err
		}
		out := map[string]any{"cursor": next, "keys": keys}
		if r.Cmd == "HSCAN" {
			vals := make([]any, len(raws))
			for i := range raws {
				if vals[i], err = c.document(raws[i], ids[i]); err != nil {
					return nil, err
				}
			}
			out["values"] = vals
		}
		return out, nil

	case "HINCRBY", "HINCRBYFLOAT":
		field := r.Query.Get("field")
		if field == "" || !r.Query.Has("n") {
			return nil, invalid("%s requires ?field= and ?n=", r.Cmd)
		}
		var by number
		if r.Cmd == "HINCRBY" {
			n, err := r.Int("n", 0)
			if err != nil {
				return nil, err
			}
			by = intNumber(n)
		} else {
			f, err := r.Float("n", 0)
			if err != nil || math.IsInf(f, 0) {
				return nil, invalid("?n= must be a finite number")
			}
			by = floatNumber(f)
		}
		v, err := b.incr(ctx, c.coll, key, field, by, s, c.fits)
		return map[string]any{"ok": true, "value": v}, err

	case "FIND":
		filter, err := r.filter()
		if err != nil {
			return nil, err
		}
		var opt FindOpt
		if opt.Limit, err = r.Int("limit", 0); err != nil {
			return nil, err
		}
		if opt.Skip, err = r.Int("skip", 0); err != nil {
			return nil, err
		}
		if opt.Sort, err = r.shape("s"); err != nil {
			return nil, err
		}
		if opt.Projection, err = r.shape("p"); err != nil {
			return nil, err
		}
		return c.httpFind(ctx, b, filter, opt, s)

	case "FINDONE":
		filter, err := r.filter()
		if err != nil {
			return nil, err
		}
		found, err := c.httpFind(ctx, b, filter, FindOpt{Limit: 1}, s)
		if err != nil {
			return nil, err
		}
		if len(found) == 0 {
			return nil, ErrNoDoc
		}
		return found[0], nil

	case "COUNT":
		filter, err := r.filter()
		if err != nil {
			return nil, err
		}
		if filter, err = SanitizeFilter(filter); err != nil {
			return nil, err
		}
		n, err := b.countFilter(ctx, c.coll, filter, s)
		return map[string]any{"count": n}, err

	case "SQL":
		q, err := ParseSQL(r.statement())
		if err != nil {
			return nil, err
		}
		if err := q.CheckTable(c.coll); err != nil {
			return nil, err
		}
		if !q.Count {
			return c.httpFind(ctx, b, q.Filter, q.Opt, s)
		}
		filter, err := SanitizeFilter(q.Filter)
		if err != nil {
			return nil, err
		}
		n, err := b.countFilter(ctx, c.coll, filter, s)
		return map[string]any{"count": n}, err
	}
	return nil, errWrongCommand(r.Cmd)
}

func ignoreNoDoc(err error) error {
	if err == ErrNoDoc || isNoDoc(err) {
		return nil
	}
	return err
}

// httpFind is FIND with the limits every caller gets.
func (c *Collection[K, V]) httpFind(ctx context.Context, b *kvBackend, filter M, opt FindOpt, s Scope) ([]any, error) {
	safe, err := SanitizeFilter(filter)
	if err != nil {
		return nil, err
	}
	if opt.Limit <= 0 {
		opt.Limit = defaultLimit
	}
	opt.Limit = min(opt.Limit, maxLimit)
	rows, err := b.find(ctx, c.coll, safe, opt, s)
	if err != nil {
		return nil, err
	}
	return c.documents(rows, len(opt.Projection) > 0)
}

// statement reads the SQL text: ?q=, a JSON body {"sql":"..."}, or the bare body.
func (r *HttpReq) statement() string {
	if q := r.Query.Get("q"); q != "" {
		return q
	}
	var wrapper struct {
		SQL string `json:"sql"`
	}
	if json.Unmarshal(r.Body, &wrapper) == nil && wrapper.SQL != "" {
		return wrapper.SQL
	}
	return string(r.Body)
}

// HttpWatch implements HttpWatcher.
func (c *Collection[K, V]) HttpWatch(ctx context.Context, r *HttpReq, ready func(), emit func(op, id string, doc any) error) error {
	return c.backendRaw(r.DS).watch(ctx, c.coll, r.Scope, ready, func(ev changeEvent) error {
		if ev.doc == "" {
			return emit(ev.op, ev.id, nil)
		}
		doc, err := c.document(ev.doc, ev.id)
		if err != nil {
			doc = nil // still announce the change; the reader can fetch it
		}
		return emit(ev.op, ev.id, doc)
	})
}
