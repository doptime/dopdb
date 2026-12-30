package dopdb

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
)

// ----------------------------------------------------------------------------
// Storage is KVRocks, bound directly (no Store/Codec abstraction). Datasources
// are registered once at startup via dopdb.SetDatasources(...) / dopdb.Serve(...)
// — see kvrocks.go. CBOR is the on-disk format; field names come from the
// `json:"..."` tags, so what is stored and what crosses HTTP carry identical
// names (the former bson tags had no meaning once Mongo was gone).
//
// A Hash collection is ONE Redis hash: field = document id, value = the CBOR
// document. That is the redisdb layout dopdb grew out of, so HGET/HSET/HDEL/
// HEXISTS/HLEN/HKEYS/HVALS/HSCAN/HRANDFIELD are the real commands again. The
// server cannot query by content: Find/Count/FindOne evaluate the filter in-process
// (query.go).
// ----------------------------------------------------------------------------

// ----------------------------------------------------------------------------
// Options
// ----------------------------------------------------------------------------

type config struct {
	db         string // datasource name (""=default)
	collection string
}

// Option configures a Collection at construction.
type Option func(*config)

// WithDB binds this collection to a named datasource from the registry (a config
// [[kvrocks]] name). Defaults to the "default" source. Over HTTP, ?ds=<name> can
// select another datasource per request.
func WithDB(name string) Option { return func(c *config) { c.db = name } }

// WithCollection overrides the collection name (otherwise derived from V's type
// name). Required when V is a scalar or map type. The name may not contain ':', '@',
// '/', whitespace or glob characters; a bad one panics at startup.
func WithCollection(name string) Option { return func(c *config) { c.collection = name } }

// WithKey is an alias of WithCollection kept for familiarity with redisdb/doptime.
func WithKey(name string) Option { return WithCollection(name) }

// ----------------------------------------------------------------------------
// Collection
// ----------------------------------------------------------------------------

// Collection is the typed handle to one document collection: documents of type V
// keyed by K. It is the dopdb analogue of redisdb's HashKey — and on KVRocks it
// is literally that: one Redis hash whose fields are the document ids.
//
// V may be a struct or *struct. K may be any comparable type; it is serialized
// to a single canonical string _id (see serializeKey).
type Collection[K comparable, V any] struct {
	coll string
	ds   string // datasource name for native calls (""=default)
	ctx  context.Context
	plan *writePlan

	structType reflect.Type // V's struct type when V is struct/*struct, else nil
	pkFieldIdx int          // the field Save reads the key from, or -1
	idFieldIdx int          // the string field tagged `json:"_id"`, or -1
}

// New constructs a typed Collection. A programming error — no derivable name, an
// illegal one — panics, so it surfaces at startup. Indexes declared in struct tags are
// built on the collection's first use (index.go).
func New[K comparable, V any](opts ...Option) *Collection[K, V] {
	cfg := &config{}
	for _, o := range opts {
		o(cfg)
	}
	vType := reflect.TypeOf((*V)(nil)).Elem()
	coll := cfg.collection
	if coll == "" {
		coll = collectionNameByType(vType)
	}
	if coll == "" {
		panic("dopdb: cannot derive a collection name from " + vType.String() + "; pass WithCollection(...)")
	}
	if err := checkName(coll); err != nil {
		panic(err.Error())
	}
	c := &Collection[K, V]{
		coll:       coll,
		ds:         cfg.db,
		ctx:        context.Background(),
		plan:       buildWritePlan(vType),
		pkFieldIdx: -1,
		idFieldIdx: -1,
	}
	t := vType
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() == reflect.Struct {
		c.structType = t
		c.idFieldIdx = idFieldIndex(t)
		c.pkFieldIdx = primaryKeyFieldIndex(t, reflect.TypeOf((*K)(nil)).Elem())
		registerUniqueFields(coll, uniqueFieldsFromTags(t))
	}
	return c
}

// Ctx returns the same collection bound to ctx: every call made through it honours the
// deadline and the cancellation.
//
//	user, err := users.Ctx(r.Context()).HGet(id)
func (c *Collection[K, V]) Ctx(ctx context.Context) *Collection[K, V] {
	cp := *c
	cp.ctx = ctx
	return &cp
}

// backendRaw resolves the backend for a datasource name; "" is the collection's own.
func (c *Collection[K, V]) backendRaw(ds string) *kvBackend {
	if ds == "" {
		ds = c.ds
	}
	return backendFor(ds)
}

// Collection returns the underlying collection name.
func (c *Collection[K, V]) Collection() string { return c.coll }

// Kind returns KindHash.
func (c *Collection[K, V]) Kind() Kind { return KindHash }

// HttpOn exposes this collection to the HTTP data-command layer and declares
// which commands the client may call — doptime/redisdb style, e.g.
//
//	dopdb.New[string, *Note](dopdb.WithCollection("notes")).HttpOn()                       // debug: ALL commands on
//	dopdb.New[string, *Note](dopdb.WithCollection("notes")).HttpOn(dopdb.ReadOnly)          // reads only
//	dopdb.New[string, *Note](dopdb.WithCollection("notes")).HttpOn(dopdb.HGet | dopdb.HGetAll | dopdb.HSet | dopdb.HDel)
//
// With NO arguments it enables EVERYTHING (the debug default) — convenient to
// get moving, then have an audit agent tighten it (edit the flags here, or call
// dopdb.SetHttpPerm at runtime). It registers the collection too (no separate
// RegisterHttp call needed) and returns the collection so the call chains.
// Authorization for data commands is decided solely by this bitmask — see
// HttpAllowed; the old per-command Grant/Deny bookkeeping is no longer required.
func (c *Collection[K, V]) HttpOn(perms ...Perm) *Collection[K, V] {
	setHTTPPerm(c.coll, permsFrom(perms))
	RegisterHttp(c)
	return c
}

// ---- value codec ----

// encode runs the write plan (modifiers, timestamps, validation) and returns the bytes
// to store.
func (c *Collection[K, V]) encode(v V) (string, error) {
	if rv := reflect.ValueOf(v); !rv.IsValid() || rv.Kind() == reflect.Pointer && rv.IsNil() || rv.Kind() == reflect.Map && rv.IsNil() {
		return "", invalid("cannot store a nil value in %q", c.coll)
	}
	out, err := c.plan.apply(v)
	if err != nil {
		return "", err
	}
	b, err := encodeCBOR(out)
	return string(b), err
}

// decodeAt decodes a stored document and fills V's `json:"_id"` field, if it has one,
// with the key: the id is the hash field, so nothing else would.
func (c *Collection[K, V]) decodeAt(raw, id string) (V, error) {
	var v V
	if err := decodeCBOR([]byte(raw), &v); err != nil {
		return v, fmt.Errorf("dopdb: decode %s[%s]: %w", c.coll, id, err)
	}
	if c.idFieldIdx >= 0 {
		rv := reflect.ValueOf(&v).Elem()
		for rv.Kind() == reflect.Pointer {
			if rv.IsNil() {
				return v, nil
			}
			rv = rv.Elem()
		}
		rv.Field(c.idFieldIdx).SetString(id)
	}
	return v, nil
}

// fits reports whether a document decodes into V.
func (c *Collection[K, V]) fits(raw string) error {
	_, err := c.decodeAt(raw, "")
	return err
}

func (c *Collection[K, V]) keyIDs(keys []K) ([]string, error) {
	ids := make([]string, len(keys))
	for i, k := range keys {
		var err error
		if ids[i], err = keyString(k); err != nil {
			return nil, err
		}
	}
	return ids, nil
}

func (c *Collection[K, V]) keysFromIDs(ids []string) ([]K, error) {
	out := make([]K, len(ids))
	for i, id := range ids {
		var err error
		if out[i], err = parseKey[K](id); err != nil {
			return nil, fmt.Errorf("dopdb: %s: %w", c.coll, err)
		}
	}
	return out, nil
}

// ---- core methods (redisdb-compatible names) ----

// HSet upserts value under key.
func (c *Collection[K, V]) HSet(key K, value V) error {
	return c.set(key, value, Scope{})
}

// HSetScoped writes value under key only if the stored document is absent or belongs to
// ownerVal, and value itself does; otherwise ErrForbidden. The test and the write are
// one atomic step.
func (c *Collection[K, V]) HSetScoped(key K, value V, ownerField, ownerVal string) error {
	if ownerField == "" || ownerVal == "" {
		return invalid("HSetScoped needs an owner field and an owner")
	}
	return c.set(key, value, Scope{Field: ownerField, Owner: ownerVal})
}

func (c *Collection[K, V]) set(key K, value V, s Scope) error {
	id, err := keyString(key)
	if err != nil {
		return err
	}
	doc, err := c.encode(value)
	if err != nil {
		return err
	}
	return c.backendRaw("").put(c.ctx, c.coll, id, doc, s)
}

// HSetNX inserts only if the key is absent. Returns true if it was inserted.
func (c *Collection[K, V]) HSetNX(key K, value V) (bool, error) {
	id, err := keyString(key)
	if err != nil {
		return false, err
	}
	doc, err := c.encode(value)
	if err != nil {
		return false, err
	}
	return c.backendRaw("").putIfAbsent(c.ctx, c.coll, id, doc)
}

// Save upserts value under the key it carries: the `json:"_id"` field if V has one,
// else a field named ID, else the first field of type K.
func (c *Collection[K, V]) Save(value V) error {
	if c.pkFieldIdx < 0 {
		return fmt.Errorf("dopdb: Save needs a V field assignable to K; none found in %s", c.coll)
	}
	rv := reflect.ValueOf(value)
	for rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return invalid("cannot store a nil value in %q", c.coll)
		}
		rv = rv.Elem()
	}
	key, ok := rv.Field(c.pkFieldIdx).Interface().(K)
	if !ok {
		return fmt.Errorf("dopdb: primary key field is not of key type in %s", c.coll)
	}
	return c.HSet(key, value)
}

// HGet returns the value for key, or ErrNoDoc.
func (c *Collection[K, V]) HGet(key K) (V, error) {
	var zero V
	id, err := keyString(key)
	if err != nil {
		return zero, err
	}
	raw, err := c.backendRaw("").get(c.ctx, c.coll, id)
	if err != nil {
		return zero, err // ErrNoDoc propagates
	}
	return c.decodeAt(raw, id)
}

// HMGet returns values aligned with keys. A missing key yields a zero value.
func (c *Collection[K, V]) HMGet(keys ...K) ([]V, error) {
	ids, err := c.keyIDs(keys)
	if err != nil {
		return nil, err
	}
	docs, err := c.backendRaw("").getMany(c.ctx, c.coll, ids)
	if err != nil {
		return nil, err
	}
	out := make([]V, len(docs))
	for i, raw := range docs {
		if raw == nil {
			continue
		}
		if out[i], err = c.decodeAt(*raw, ids[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// HMSet upserts a batch: all of it or none, up to 500 documents, and per 500 beyond.
func (c *Collection[K, V]) HMSet(kv map[K]V) error {
	ids, docs := make([]string, 0, len(kv)), make([]string, 0, len(kv))
	for k, v := range kv {
		id, err := keyString(k)
		if err != nil {
			return err
		}
		doc, err := c.encode(v)
		if err != nil {
			return err
		}
		ids, docs = append(ids, id), append(docs, doc)
	}
	return c.backendRaw("").putMany(c.ctx, c.coll, ids, docs, Scope{})
}

// HGetAll returns every key/value pair.
func (c *Collection[K, V]) HGetAll() (map[K]V, error) {
	out := map[K]V{}
	err := c.backendRaw("").each(c.ctx, c.coll, Scope{}, func(id, raw string) error {
		k, err := parseKey[K](id)
		if err != nil {
			return fmt.Errorf("dopdb: %s: %w", c.coll, err)
		}
		out[k], err = c.decodeAt(raw, id)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// HDel removes the given keys: all in one atomic step, up to 500.
func (c *Collection[K, V]) HDel(keys ...K) error {
	ids, err := c.keyIDs(keys)
	if err != nil {
		return err
	}
	_, err = c.backendRaw("").del(c.ctx, c.coll, ids, Scope{})
	return err
}

// Del is an alias of HDel for a single key.
func (c *Collection[K, V]) Del(key K) error { return c.HDel(key) }

// HExists reports whether key is present.
func (c *Collection[K, V]) HExists(key K) (bool, error) {
	id, err := keyString(key)
	if err != nil {
		return false, err
	}
	_, err = c.backendRaw("").get(c.ctx, c.coll, id)
	return err == nil, ignoreNoDoc(err)
}

// HKeys returns all keys, sorted by their string form.
func (c *Collection[K, V]) HKeys() ([]K, error) {
	ids, err := c.backendRaw("").ids(c.ctx, c.coll, Scope{})
	if err != nil {
		return nil, err
	}
	return c.keysFromIDs(ids)
}

// HVals returns all values, in key order.
func (c *Collection[K, V]) HVals() ([]V, error) { return c.values(M{}, FindOpt{}) }

// HLen returns the document count.
func (c *Collection[K, V]) HLen() (int64, error) {
	return c.backendRaw("").count(c.ctx, c.coll, Scope{})
}

// HIncrBy atomically adds delta to a number inside key's document (dot path), creating
// the document if it is absent. Integers stay exact 64-bit integers.
func (c *Collection[K, V]) HIncrBy(key K, fieldPath string, delta int64) error {
	return c.incr(key, fieldPath, intNumber(delta))
}

// HIncrByFloat is the float form of HIncrBy.
func (c *Collection[K, V]) HIncrByFloat(key K, fieldPath string, delta float64) error {
	return c.incr(key, fieldPath, floatNumber(delta))
}

func (c *Collection[K, V]) incr(key K, path string, by number) error {
	id, err := keyString(key)
	if err != nil {
		return err
	}
	_, err = c.backendRaw("").incr(c.ctx, c.coll, id, path, by, Scope{}, c.fits)
	return err
}

// ---- queries ----

// Find returns the values matching filter. The filter goes through SanitizeFilter and
// is evaluated in-process, so the cost is a read of the whole collection; see query.go.
func (c *Collection[K, V]) Find(filter M, opt FindOpt) ([]V, error) {
	safe, err := SanitizeFilter(filter)
	if err != nil {
		return nil, err
	}
	return c.values(safe, opt)
}

func (c *Collection[K, V]) values(safe M, opt FindOpt) ([]V, error) {
	rows, err := c.backendRaw("").find(c.ctx, c.coll, safe, opt, Scope{})
	if err != nil {
		return nil, err
	}
	out := make([]V, len(rows))
	for i, r := range rows {
		if out[i], err = c.decodeAt(r.raw, r.id); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// FindOne returns the first match in key order, or ErrNoDoc.
func (c *Collection[K, V]) FindOne(filter M) (V, error) {
	var zero V
	vs, err := c.Find(filter, FindOpt{Limit: 1})
	if err != nil {
		return zero, err
	}
	if len(vs) == 0 {
		return zero, ErrNoDoc
	}
	return vs[0], nil
}

// Count returns how many documents match.
func (c *Collection[K, V]) Count(filter M) (int64, error) {
	safe, err := SanitizeFilter(filter)
	if err != nil {
		return 0, err
	}
	return c.backendRaw("").countFilter(c.ctx, c.coll, safe, Scope{})
}

func isNoDoc(err error) bool { return errors.Is(err, ErrNoDoc) }

// ---- scan / sample ----

// HRandField returns up to count distinct random keys (Redis HRANDFIELD).
func (c *Collection[K, V]) HRandField(count int) ([]K, error) {
	ids, err := c.backendRaw("").sample(c.ctx, c.coll, max(count, 1), Scope{})
	if err != nil {
		return nil, err
	}
	return c.keysFromIDs(ids)
}

// HScan reads one page of keys and values (Redis HSCAN). The cursor is the server's own
// opaque string: pass "0" to start; the scan is complete when "0" comes back. A page may
// be short or empty before that. match is a Redis glob on the key.
func (c *Collection[K, V]) HScan(cursor, match string, count int64) ([]K, []V, string, error) {
	ids, raws, next, err := c.backendRaw("").scan(c.ctx, c.coll, match, cursor, max(count, 1), Scope{})
	if err != nil {
		return nil, nil, "", err
	}
	keys, err := c.keysFromIDs(ids)
	if err != nil {
		return nil, nil, "", err
	}
	vals := make([]V, len(raws))
	for i := range raws {
		if vals[i], err = c.decodeAt(raws[i], ids[i]); err != nil {
			return nil, nil, "", err
		}
	}
	return keys, vals, next, nil
}

// HScanNoValues reads one page of keys.
func (c *Collection[K, V]) HScanNoValues(cursor, match string, count int64) ([]K, string, error) {
	ids, _, next, err := c.backendRaw("").scan(c.ctx, c.coll, match, cursor, max(count, 1), Scope{})
	if err != nil {
		return nil, "", err
	}
	keys, err := c.keysFromIDs(ids)
	return keys, next, err
}

// ----------------------------------------------------------------------------
// reflection helpers
// ----------------------------------------------------------------------------

// disallowedNames are scalar/builtin type names that cannot serve as a
// collection name (ported from redisdb/doptime).
var disallowedNames = map[string]bool{
	"": true, "string": true, "int": true, "int8": true, "int16": true,
	"int32": true, "int64": true, "uint": true, "uint8": true, "uint16": true,
	"uint32": true, "uint64": true, "float32": true, "float64": true,
	"float": true, "bool": true, "byte": true, "rune": true, "complex64": true,
	"complex128": true, "map": true, "interface": true,
}

func collectionNameByType(t reflect.Type) string {
	for t.Kind() == reflect.Ptr || t.Kind() == reflect.Slice || t.Kind() == reflect.Array {
		t = t.Elem()
	}
	name := t.Name()
	if disallowedNames[strings.ToLower(name)] {
		return ""
	}
	return name
}

// idFieldIndex finds the string field tagged `json:"_id"`, or -1.
func idFieldIndex(structT reflect.Type) int {
	for i := 0; i < structT.NumField(); i++ {
		f := structT.Field(i)
		if f.Type.Kind() != reflect.String || !f.IsExported() {
			continue
		}
		if name := strings.Split(f.Tag.Get("json"), ",")[0]; name == "_id" {
			return i
		}
	}
	return -1
}

func primaryKeyFieldIndex(structT, keyT reflect.Type) int {
	first := -1
	for i := 0; i < structT.NumField(); i++ {
		f := structT.Field(i)
		if !f.IsExported() || !f.Type.AssignableTo(keyT) {
			continue
		}
		if name, _, _ := strings.Cut(f.Tag.Get("json"), ","); name == "_id" {
			return i
		}
		if first < 0 || strings.EqualFold(f.Name, "id") && !strings.EqualFold(structT.Field(first).Name, "id") {
			first = i
		}
	}
	return first
}

// uniqueFieldsFromTags reads `index:"unique"` (alone or in a list, as "1,unique"). The
// other values — "1", "-1", "text", "2dsphere" — are accepted and mean nothing on a
// key/value store.
func uniqueFieldsFromTags(t reflect.Type) []string {
	var out []string
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		for _, part := range strings.Split(f.Tag.Get("index"), ",") {
			if strings.TrimSpace(part) != "unique" {
				continue
			}
			name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			if name == "" || name == "-" {
				name = f.Name
			}
			out = append(out, name)
		}
	}
	return out
}
