package dopdb

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"hash/maphash"
	"math/rand"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
)

// ----------------------------------------------------------------------------
// The KVRocks backend: connections, the one write path, and the reads.
//
// dopdb is bound directly to the Redis protocol; there is no Store abstraction.
// Key names come from layout.go, index declarations from index.go, change events
// from events.go, and the query engine from query.go.
//
// ONE WRITE PATH. Every change to a Hash document — HSET, HSETNX, HDEL, HMSET,
// HINCRBY, scoped or not — is mutate(): read what is stored, decide what it becomes,
// commit the decision only if nothing moved in between (lua/commit.lua). v0.2 had
// six paths that each re-implemented the ownership test, the unique claims, the
// rollback and the event around WATCH or around nothing at all, and the bugs lived
// in the differences between them.
//
// The compare-and-set is per DOCUMENT. WATCH is per key, and a collection is one
// key, so two users writing two different documents used to abort each other.
// ----------------------------------------------------------------------------

// scanPage is how many elements one HSCAN/SCAN round trip asks for, and how many
// documents one HMGET or one commit carries.
const scanPage = 500

//go:embed lua/commit.lua
var commitSource string

var commitScript = redis.NewScript(commitSource)

// kvBackend is one namespace on one server.
type kvBackend struct {
	rdb *redis.Client
	ns  string
	key layout
	hub hub

	opened atomic.Bool
	openMu sync.Mutex

	idxMu   sync.RWMutex
	idx     map[string]indexDecl // coll -> what must be maintained
	buildMu sync.Mutex

	seed  maphash.Seed
	lanes [256]sync.Mutex
}

func newBackend(rdb *redis.Client, ns string) *kvBackend {
	b := &kvBackend{rdb: rdb, ns: ns, key: newLayout(ns), idx: map[string]indexDecl{}, seed: maphash.MakeSeed()}
	b.hub.b = b
	return b
}

// isRedisNil reports the "no such key/field" condition.
func isRedisNil(err error) bool { return errors.Is(err, redis.Nil) }

// ErrLayout is returned when a namespace holds data written by an older dopdb.
var ErrLayout = errors.New("dopdb: namespace is not on key layout v2")

// open checks the namespace once per process. A fresh namespace is stamped with the
// layout version; one that holds unstamped keys is refused, because reading v0.2
// data through the v2 layout would look like an empty database and the first write
// would make that permanent.
func (b *kvBackend) open(ctx context.Context) error {
	if b.opened.Load() {
		return nil
	}
	b.openMu.Lock()
	defer b.openMu.Unlock()
	if b.opened.Load() {
		return nil
	}
	v, err := b.rdb.HGet(ctx, b.key.meta(), "layout").Result()
	switch {
	case err == nil && v == layoutVersion:
	case err == nil:
		return fmt.Errorf("%w: namespace %q is on layout %q; upgrade dopdb", ErrLayout, b.ns, v)
	case !isRedisNil(err):
		return err
	default:
		if b.ns != "" {
			found := ""
			if err := b.eachKey(ctx, escapeGlob(b.key.prefix)+"*", func(keys []string) bool {
				if len(keys) > 0 {
					found = keys[0]
				}
				return found == ""
			}); err != nil {
				return err
			}
			if found != "" {
				return fmt.Errorf("%w: %q already holds keys (e.g. %q). For dopdb v0.2 data run "+
					"`go run github.com/doptime/dopdb/cmd/dopdb-migrate -from %s -to <new namespace>`; "+
					"if they are not dopdb's, run `HSET %s layout %s` once", ErrLayout, b.ns, found, b.ns, b.key.meta(), layoutVersion)
			}
		}
		if err := b.rdb.HSet(ctx, b.key.meta(), "layout", layoutVersion).Err(); err != nil {
			return err
		}
	}
	b.opened.Store(true)
	return nil
}

// ----------------------------------------------------------------------------
// Datasource registry
// ----------------------------------------------------------------------------

// Datasources is the runtime registry of named KVRocks namespaces. The name
// "default" is required; ?ds=<name> (or WithDB) selects another. Safe for
// concurrent use.
type Datasources struct {
	mu  sync.RWMutex
	m   map[string]*kvBackend
	def string
}

// NewDatasources returns an empty registry whose default source name is "default".
func NewDatasources() *Datasources {
	return &Datasources{m: map[string]*kvBackend{}, def: "default"}
}

// Add registers a client + key namespace under name. Call Add("default", ...)
// for the default source.
func (d *Datasources) Add(name string, rdb *redis.Client, namespace string) {
	if err := checkNamespace(namespace); err != nil {
		panic(err.Error())
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.m[name] = newBackend(rdb, namespace)
}

// get resolves a backend by name; "" is the default source. An unknown name is NOT
// the default: falling back sent a typo's writes into the wrong namespace.
func (d *Datasources) get(name string) (*kvBackend, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if name == "" {
		name = d.def
	}
	b, ok := d.m[name]
	return b, ok
}

// Has reports whether a datasource is registered under this name.
func (d *Datasources) Has(name string) bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	_, ok := d.m[name]
	return ok
}

// Names returns the registered datasource names (unsorted).
func (d *Datasources) Names() []string {
	d.mu.RLock()
	defer d.mu.RUnlock()
	out := make([]string, 0, len(d.m))
	for k := range d.m {
		out = append(out, k)
	}
	return out
}

// EndWatches ends every open watch stream (graceful shutdown).
func (d *Datasources) EndWatches() {
	d.mu.RLock()
	defer d.mu.RUnlock()
	for _, b := range d.m {
		b.hub.close()
	}
}

// Close disconnects every registered client.
func (d *Datasources) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	var first error
	seen := map[*redis.Client]bool{}
	for _, b := range d.m {
		b.hub.close()
		if seen[b.rdb] {
			continue
		}
		seen[b.rdb] = true
		if err := b.rdb.Close(); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// DatasourceConfig is the minimal (name, uri, namespace) a datasource needs. The
// config package resolves uri and password from the environment; this is the
// already-resolved form.
type DatasourceConfig struct {
	Name string
	// URI is a redis:// (or rediss://) URL, e.g. redis://localhost:6666.
	URI string
	// Namespace prefixes every key this datasource writes. It is the KVRocks
	// stand-in for a database name. It may not contain ':' (see layout.go).
	Namespace string
	// Password authenticates the connection. On KVRocks the password also
	// selects the server-side namespace when namespace tokens are configured.
	Password string
}

// ConnectDatasources opens a client per source and returns a registry. Typical
// startup wires this from config:
//
//	cfg, _ := config.Load("config.toml")
//	ds, _ := dopdb.ConnectDatasources(ctx, sources)
//	dopdb.SetDatasources(ds)
func ConnectDatasources(ctx context.Context, sources []DatasourceConfig) (*Datasources, error) {
	ds := NewDatasources()
	fail := func(err error) (*Datasources, error) {
		_ = ds.Close() // the sources already opened must not leak
		return nil, err
	}
	for _, s := range sources {
		if err := checkNamespace(s.Namespace); err != nil {
			return fail(err)
		}
		opt, err := redis.ParseURL(s.URI)
		if err != nil {
			return fail(fmt.Errorf("dopdb: datasource %q: bad URI", s.Name)) // the URI may hold a password
		}
		if s.Password != "" {
			opt.Password = s.Password
		}
		applyPoolDefaults(opt)
		client := redis.NewClient(opt)
		if err := client.Ping(ctx).Err(); err != nil {
			_ = client.Close()
			return fail(fmt.Errorf("dopdb: datasource %q: %w", s.Name, err))
		}
		ds.Add(s.Name, client, s.Namespace)
		// A namespace still on the old layout must stop the server from starting,
		// not surface later as an empty database.
		if b, ok := ds.get(s.Name); ok {
			if err := b.open(ctx); err != nil {
				return fail(fmt.Errorf("dopdb: datasource %q: %w", s.Name, err))
			}
		}
	}
	return ds, nil
}

// minPoolSize is the connection-pool floor dopdb applies when the URL does not
// set one. go-redis defaults to 10 per CPU, which starves on a small container: a
// burst of concurrent requests would exhaust it and surface as "connection
// pool timeout" rather than as latency.
const minPoolSize = 64

// applyPoolDefaults raises an unset or too-small pool to minPoolSize. An explicit
// ?pool_size= in the URL always wins.
func applyPoolDefaults(opt *redis.Options) {
	if opt.PoolSize < minPoolSize {
		opt.PoolSize = minPoolSize
	}
	if opt.PoolTimeout == 0 {
		opt.PoolTimeout = 10 * time.Second
	}
}

// process-wide registry, installed by Serve / SetDatasources.
var registered atomic.Pointer[Datasources]

// HasDatasource reports whether the process registry knows this datasource name.
// The HTTP layer uses it to reject an unknown ?ds= instead of silently serving
// the default one.
func HasDatasource(name string) bool {
	d := registered.Load()
	return d != nil && d.Has(name)
}

// SetDatasources installs the process-wide datasource registry.
func SetDatasources(d *Datasources) { registered.Store(d) }

// backendFor resolves the backend for a datasource name (""=default), panicking
// if no registry is configured — the deliberate "fail loud at startup" contract.
func backendFor(ds string) *kvBackend {
	d := registered.Load()
	if d == nil {
		panic("dopdb: no datasources configured; call dopdb.SetDatasources(...) or dopdb.Serve(...) first")
	}
	b, ok := d.get(ds)
	if !ok {
		panic("dopdb: no datasource named " + strconv.Quote(ds) + " is registered")
	}
	return b
}

// ---- the write path ----------------------------------------------------------

// docOp is one operation of a commit; the fields mirror lua/commit.lua.
type docOp struct {
	id     string
	mode   byte   // '*' any, '0' absent, '=' exactly expect
	expect string // the bytes this decision was based on ("" = none)
	act    byte   // 's' store, 'd' delete, 'n' index maintenance only
	doc    string
	event  byte     // 'u' marks an update
	skip   []string // unique fields not to claim (index build)
}

type staleError struct{ op int }

func (e *staleError) Error() string { return "dopdb: document changed concurrently" }

type dupError struct {
	op          int
	coll, field string
}

func (e *dupError) Error() string { return ErrDuplicate.Error() + ": " + e.coll + "." + e.field }
func (e *dupError) Unwrap() error { return ErrDuplicate }

// commit applies ops atomically: all of them, or none. It returns whether each id
// existed. A failed expectation is a *staleError, a taken unique value a *dupError.
func (b *kvBackend) commit(ctx context.Context, coll string, d indexDecl, ops []docOp) ([]bool, error) {
	keys := []string{b.key.docs(coll)}
	names := []string{""} // key index -> unique field, for the error message
	at := map[string]int{}
	keyIdx := func(key, field string) int {
		i, ok := at[key]
		if !ok {
			keys, names = append(keys, key), append(names, field)
			i = len(keys)
			at[key] = i
		}
		return i
	}
	args := make([]any, 0, 2+len(ops)*11)
	args = append(args, b.key.events(coll), len(ops))
	for _, o := range ops {
		was, err := slotsOf(o.expect, d.Unique)
		if err != nil {
			return nil, fmt.Errorf("dopdb: %s[%s]: %w", coll, o.id, err)
		}
		now, err := slotsOf(o.doc, d.Unique)
		if err != nil {
			return nil, err
		}
		oldOwner, err := ownerOf(o.expect, d.Owner)
		if err != nil {
			return nil, err
		}
		owner, err := ownerOf(o.doc, d.Owner)
		if err != nil {
			return nil, err
		}
		about := owner // whose event this is; a delete is its last owner's
		if o.act == 'd' {
			about = oldOwner
		}
		args = append(args, o.id, string(o.mode), o.expect, string(o.act), o.doc, string(o.event), about)

		var claim, free []any
		for _, f := range d.Unique {
			slot, has := now[f]
			if has && !slices.Contains(o.skip, f) {
				claim = append(claim, keyIdx(b.key.uniq(coll, f), f), slot)
			}
			if prev, had := was[f]; had && (!has || prev != slot) {
				free = append(free, keyIdx(b.key.uniq(coll, f), f), prev)
			}
		}
		args = append(append(args, len(claim)/2), claim...)
		args = append(append(args, len(free)/2), free...)
		add, rem := 0, 0
		if owner != "" {
			add = keyIdx(b.key.owned(coll, owner), "")
		}
		if oldOwner != "" && oldOwner != owner {
			rem = keyIdx(b.key.owned(coll, oldOwner), "")
		}
		args = append(args, add, rem)
	}

	res, err := commitScript.Run(ctx, b.rdb, keys, args...).Slice()
	if err != nil {
		return nil, err
	}
	if len(res) < 2 {
		return nil, fmt.Errorf("dopdb: commit answered %v", res)
	}
	switch res[0] {
	case "ok":
		flags, _ := res[1].(string)
		existed := make([]bool, len(ops))
		for i := range existed {
			existed[i] = i < len(flags) && flags[i] == '1'
		}
		if len(res) > 2 && res[2] == int64(1) {
			b.publishAll(ctx, coll, d, ops, existed)
		}
		return existed, nil
	case "stale":
		return nil, &staleError{op: replyIndex(res[1])}
	case "dup":
		field := ""
		if k := replyIndex(res[2]) + 1; k > 0 && k <= len(names) {
			field = names[k-1]
		}
		return nil, &dupError{op: replyIndex(res[1]), coll: coll, field: field}
	}
	return nil, fmt.Errorf("dopdb: commit answered %v", res)
}

// replyIndex turns Lua's 1-based index into a Go one.
func replyIndex(v any) int { n, _ := v.(int64); return int(n) - 1 }

// verdict is what mutate's callback decides a document becomes.
type verdict struct {
	act byte // 's' store doc, 'd' delete, 0 leave alone
	doc string
	ev  byte
}

const maxAttempts = 200

// mutate is the write path. decide sees what is stored under ids[i] and returns what
// it becomes; it runs again if the document changed before the commit, so it must
// have no side effects. The batch lands all-or-nothing up to scanPage documents, and
// per scanPage documents beyond that. blind says decide ignores the stored value, so
// a collection with no indexes is written in one round trip.
func (b *kvBackend) mutate(ctx context.Context, coll string, ids []string, blind bool, decide func(i int, old string, exists bool) (verdict, error)) ([]bool, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	d, err := b.indexes(ctx, coll)
	if err != nil {
		return nil, err
	}
	existed := make([]bool, 0, len(ids))
	for from := 0; from < len(ids); from += scanPage {
		to := min(from+scanPage, len(ids))
		off := from
		e, err := b.mutatePage(ctx, coll, d, ids[from:to], blind && d.empty(), func(i int, old string, ok bool) (verdict, error) {
			return decide(off+i, old, ok)
		})
		if err != nil {
			return nil, err
		}
		existed = append(existed, e...)
	}
	return existed, nil
}

func (b *kvBackend) mutatePage(ctx context.Context, coll string, d indexDecl, ids []string, blind bool, decide func(int, string, bool) (verdict, error)) ([]bool, error) {
	if len(ids) == 1 && !blind {
		// Writers of one document in this process queue here instead of failing each
		// other's compare-and-set; only other processes are left to retry against.
		lane := &b.lanes[maphash.String(b.seed, coll+"\x00"+ids[0])%uint64(len(b.lanes))]
		lane.Lock()
		defer lane.Unlock()
	}
	for attempt := 0; attempt < maxAttempts; attempt++ {
		olds := make([]*string, len(ids))
		if !blind {
			var err error
			if olds, err = b.getMany(ctx, coll, ids); err != nil {
				return nil, err
			}
		}
		existed := make([]bool, len(ids))
		ops := make([]docOp, 0, len(ids))
		opAt := make([]int, 0, len(ids))
		for i, id := range ids {
			o := docOp{id: id, mode: '*'}
			if !blind {
				if o.mode = '0'; olds[i] != nil {
					o.mode, o.expect, existed[i] = '=', *olds[i], true
				}
			}
			v, err := decide(i, o.expect, existed[i])
			if err != nil {
				return nil, err
			}
			if v.act == 0 || v.act == 'd' && !blind && !existed[i] {
				continue
			}
			o.act, o.doc, o.event = v.act, v.doc, v.ev
			ops, opAt = append(ops, o), append(opAt, i)
		}
		if len(ops) == 0 {
			return existed, nil
		}
		flags, err := b.commit(ctx, coll, d, ops)
		var stale *staleError
		if errors.As(err, &stale) {
			if err := pause(ctx, attempt); err != nil {
				return nil, err
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		for k, i := range opAt {
			existed[i] = flags[k]
		}
		return existed, nil
	}
	return nil, fmt.Errorf("dopdb: write contention on %s:%s", coll, ids[0])
}

// pause backs off with jitter so that retrying writers spread out.
func pause(ctx context.Context, attempt int) error {
	limit := min(time.Duration(attempt+1)*200*time.Microsecond, 20*time.Millisecond)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(time.Duration(rand.Int63n(int64(limit) + 1))):
		return nil
	}
}

// put stores one document. scope, when on, must own what is stored there now.
func (b *kvBackend) put(ctx context.Context, coll, id, doc string, s Scope) error {
	return b.putMany(ctx, coll, []string{id}, []string{doc}, s)
}

func (b *kvBackend) putMany(ctx context.Context, coll string, ids, docs []string, s Scope) error {
	for i := range docs {
		if ok, err := s.owns(docs[i]); err != nil {
			return err
		} else if !ok {
			return fmt.Errorf("dopdb: collection %q is scoped by %q, but the encoded document does not carry the caller's id there "+
				"(is the field missing from the Go type, or rewritten by a mod tag?)", coll, s.Field)
		}
	}
	_, err := b.mutate(ctx, coll, ids, !s.On(), func(i int, old string, exists bool) (verdict, error) {
		if exists {
			if ok, err := s.owns(old); err != nil {
				return verdict{}, err
			} else if !ok {
				return verdict{}, ErrForbidden
			}
		}
		return verdict{act: 's', doc: docs[i]}, nil
	})
	return err
}

// putIfAbsent stores a document only when the id is free, whoever holds it.
func (b *kvBackend) putIfAbsent(ctx context.Context, coll, id, doc string) (bool, error) {
	existed, err := b.mutate(ctx, coll, []string{id}, false, func(_ int, _ string, exists bool) (verdict, error) {
		if exists {
			return verdict{}, nil
		}
		return verdict{act: 's', doc: doc}, nil
	})
	return err == nil && !existed[0], err
}

// del removes documents and returns how many existed. Under a scope every id must be
// the caller's: a foreign or absent one is ErrForbidden and then nothing is deleted.
func (b *kvBackend) del(ctx context.Context, coll string, ids []string, s Scope) (int64, error) {
	ids = dedupe(ids)
	existed, err := b.mutate(ctx, coll, ids, !s.On(), func(_ int, old string, exists bool) (verdict, error) {
		if s.On() {
			if ok, err := s.owns(old); err != nil {
				return verdict{}, err
			} else if !exists || !ok {
				return verdict{}, ErrForbidden
			}
		}
		return verdict{act: 'd'}, nil
	})
	var n int64
	for _, e := range existed {
		if e {
			n++
		}
	}
	return n, err
}

// incr adds to a number inside a document and returns the new value. An absent field,
// or a null one, starts from zero; anything else that is not a number is refused. An
// absent document is created — except under a scope, where that would make a row
// nobody owns.
//
// check decodes the result into the collection's type before it is stored. Without it,
// incrementing a string field that a document happened to lack stored a number there,
// and from then on every read of the whole collection failed on that one document.
func (b *kvBackend) incr(ctx context.Context, coll, id, path string, by number, s Scope, check func(doc string) error) (any, error) {
	if path == "" || path == "_id" || hasPrefixByte(path, '$') {
		return nil, invalid("cannot increment field %q", path)
	}
	var result any
	next := func(old any) (any, error) {
		v, err := by.addTo(old, path)
		result = v
		return v, err
	}
	_, err := b.mutate(ctx, coll, []string{id}, false, func(_ int, old string, exists bool) (verdict, error) {
		if s.On() {
			if ok, err := s.owns(old); err != nil {
				return verdict{}, err
			} else if !exists || !ok {
				return verdict{}, ErrForbidden
			}
		}
		doc, done := "", false
		var err error
		if exists {
			if doc, done, err = spliceNumber(old, path, next); err != nil {
				return verdict{}, err
			}
		}
		if !done {
			m, err := decodeDoc([]byte(old))
			if err != nil {
				return verdict{}, err
			}
			cur, _ := lookupPath(m, path)
			v, err := next(cur)
			if err != nil {
				return verdict{}, err
			}
			if err := setPathStrict(m, path, v); err != nil {
				return verdict{}, err
			}
			enc, err := encodeCBOR(m)
			if err != nil {
				return verdict{}, err
			}
			doc = string(enc)
		}
		if ok, err := s.owns(doc); err != nil {
			return verdict{}, err
		} else if !ok {
			return verdict{}, ErrForbidden // the increment would give the document away
		}
		if err := check(doc); err != nil {
			return verdict{}, fmt.Errorf("%w: %s cannot hold that number: %w", ErrFieldType, path, err)
		}
		return verdict{act: 's', doc: doc, ev: 'u'}, nil
	})
	return result, err
}

func hasPrefixByte(s string, c byte) bool { return len(s) > 0 && s[0] == c }

func dedupe(ids []string) []string {
	if len(ids) < 2 {
		return ids
	}
	seen := make(map[string]bool, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// ---- reads -------------------------------------------------------------------

func (b *kvBackend) get(ctx context.Context, coll, id string) (string, error) {
	if err := b.open(ctx); err != nil {
		return "", err
	}
	raw, err := b.rdb.HGet(ctx, b.key.docs(coll), id).Result()
	if isRedisNil(err) {
		return "", ErrNoDoc
	}
	return raw, err
}

// getScoped is get, with someone else's document reported as absent.
func (b *kvBackend) getScoped(ctx context.Context, coll, id string, s Scope) (string, error) {
	raw, err := b.get(ctx, coll, id)
	if err != nil {
		return "", err
	}
	if ok, err := s.owns(raw); err != nil || !ok {
		return "", errors.Join(err, ErrNoDoc)
	}
	return raw, nil
}

// getMany returns documents aligned with ids; nil means absent.
func (b *kvBackend) getMany(ctx context.Context, coll string, ids []string) ([]*string, error) {
	if err := b.open(ctx); err != nil {
		return nil, err
	}
	out := make([]*string, 0, len(ids))
	for from := 0; from < len(ids); from += scanPage {
		page := ids[from:min(from+scanPage, len(ids))]
		vals, err := b.rdb.HMGet(ctx, b.key.docs(coll), page...).Result()
		if err != nil {
			return nil, err
		}
		for i := range page {
			var p *string
			if i < len(vals) {
				if s, ok := vals[i].(string); ok {
					p = &s
				}
			}
			out = append(out, p)
		}
	}
	return out, nil
}

// owned reports whether the owner index can answer for this scope.
func (b *kvBackend) owned(ctx context.Context, coll string, s Scope) (string, bool, error) {
	if !s.On() {
		return "", false, b.open(ctx)
	}
	d, err := b.indexes(ctx, coll)
	return b.key.owned(coll, s.Owner), err == nil && d.Owner == s.Field, err
}

// ids lists the ids in scope, sorted.
func (b *kvBackend) ids(ctx context.Context, coll string, s Scope) ([]string, error) {
	set, indexed, err := b.owned(ctx, coll, s)
	if err != nil {
		return nil, err
	}
	var out []string
	switch {
	case indexed:
		out, err = b.rdb.SMembers(ctx, set).Result()
	case !s.On():
		out, err = b.rdb.HKeys(ctx, b.key.docs(coll)).Result()
	default:
		err = b.each(ctx, coll, s, func(id, _ string) error { out = append(out, id); return nil })
	}
	slices.Sort(out)
	return slices.Compact(out), err
}

func (b *kvBackend) count(ctx context.Context, coll string, s Scope) (int64, error) {
	set, indexed, err := b.owned(ctx, coll, s)
	switch {
	case err != nil:
		return 0, err
	case indexed:
		return b.rdb.SCard(ctx, set).Result()
	case !s.On():
		return b.rdb.HLen(ctx, b.key.docs(coll)).Result()
	}
	ids, err := b.ids(ctx, coll, s)
	return int64(len(ids)), err
}

// each visits every document in scope once, in no particular order. A scoped visit
// follows the owner index, so it reads what the caller owns and nothing else; the
// owner is still checked on every document, so a stale index can only hide a row,
// never reveal one.
func (b *kvBackend) each(ctx context.Context, coll string, s Scope, fn func(id, raw string) error) error {
	set, indexed, err := b.owned(ctx, coll, s)
	if err != nil {
		return err
	}
	if indexed {
		ids, err := b.rdb.SMembers(ctx, set).Result()
		if err != nil {
			return err
		}
		return b.eachOf(ctx, coll, ids, s, fn)
	}
	return b.pages(ctx, coll, func(ids, raws []string) error {
		for i := range ids {
			if ok, err := s.owns(raws[i]); err != nil {
				return err
			} else if ok {
				if err := fn(ids[i], raws[i]); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// eachOf visits the given documents, as far as they exist and are in scope.
func (b *kvBackend) eachOf(ctx context.Context, coll string, ids []string, s Scope, fn func(id, raw string) error) error {
	for from := 0; from < len(ids); from += scanPage {
		page := ids[from:min(from+scanPage, len(ids))]
		docs, err := b.getMany(ctx, coll, page)
		if err != nil {
			return err
		}
		for i, raw := range docs {
			if raw == nil {
				continue
			}
			if ok, err := s.owns(*raw); err != nil {
				return err
			} else if ok {
				if err := fn(page[i], *raw); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// candidates visits every document in scope that filter could match. A filter that names
// its ids is answered by HMGET; anything else has to look at everything in scope.
func (b *kvBackend) candidates(ctx context.Context, coll string, filter M, s Scope, fn func(id, raw string) error) error {
	if ids, ok := idsIn(filter); ok {
		return b.eachOf(ctx, coll, ids, s, fn)
	}
	return b.each(ctx, coll, s, fn)
}

// pages walks the whole documents hash. HSCAN may return an element more than once
// while the server resizes the hash, so callers that count or collect deduplicate.
func (b *kvBackend) pages(ctx context.Context, coll string, fn func(ids, raws []string) error) error {
	for cursor := "0"; ; {
		flat, next, err := b.scanCmd(ctx, "HSCAN", b.key.docs(coll), cursor, "COUNT", scanPage)
		if err != nil {
			return err
		}
		ids, raws := make([]string, 0, len(flat)/2), make([]string, 0, len(flat)/2)
		for i := 0; i+1 < len(flat); i += 2 {
			ids, raws = append(ids, flat[i]), append(raws, flat[i+1])
		}
		if len(ids) > 0 {
			if err := fn(ids, raws); err != nil {
				return err
			}
		}
		if cursor = next; cursor == "0" {
			return nil
		}
	}
}

// scanCmd is one SCAN-family round trip. The cursor is the server's own opaque
// string (on KVRocks it is an element name, not a number), so go-redis's typed
// commands, which parse it as an integer, cannot be used.
func (b *kvBackend) scanCmd(ctx context.Context, args ...any) ([]string, string, error) {
	val, err := b.rdb.Do(ctx, args...).Slice()
	if err != nil {
		return nil, "", err
	}
	if len(val) == 2 {
		cursor, ok1 := val[0].(string)
		raw, ok2 := val[1].([]any)
		if ok1 && ok2 {
			out := make([]string, len(raw))
			for i, e := range raw {
				out[i], _ = e.(string)
			}
			return out, cursor, nil
		}
	}
	return nil, "", fmt.Errorf("dopdb: %v answered an unexpected shape", args[0])
}

// eachKey walks the keyspace with SCAN; fn returning false stops it.
func (b *kvBackend) eachKey(ctx context.Context, pattern string, fn func(keys []string) bool) error {
	for cursor := "0"; ; {
		keys, next, err := b.scanCmd(ctx, "SCAN", cursor, "MATCH", pattern, "COUNT", scanPage)
		if err != nil {
			return err
		}
		if !fn(keys) || next == "0" {
			return nil
		}
		cursor = next
	}
}

// scanKeys collects the keys matching a pattern, sorted and distinct.
func (b *kvBackend) scanKeys(ctx context.Context, pattern string) ([]string, error) {
	var out []string
	err := b.eachKey(ctx, pattern, func(keys []string) bool { out = append(out, keys...); return true })
	slices.Sort(out)
	return slices.Compact(out), err
}

// sample returns up to count distinct random ids in scope (HRANDFIELD).
func (b *kvBackend) sample(ctx context.Context, coll string, count int, s Scope) ([]string, error) {
	set, indexed, err := b.owned(ctx, coll, s)
	if err != nil {
		return nil, err
	}
	var ids []string
	switch {
	case indexed:
		ids, err = b.rdb.SRandMemberN(ctx, set, int64(count)).Result()
	case !s.On():
		ids, err = b.rdb.HRandField(ctx, b.key.docs(coll), count).Result()
	default:
		if ids, err = b.ids(ctx, coll, s); err == nil {
			rand.Shuffle(len(ids), func(i, j int) { ids[i], ids[j] = ids[j], ids[i] })
			ids = ids[:min(count, len(ids))]
		}
	}
	if isRedisNil(err) {
		err = nil
	}
	return ids, err
}

// scan is one HSCAN page. The cursor belongs to the server: pass "0" to start, stop
// when "0" comes back; a page may be short or empty before that.
func (b *kvBackend) scan(ctx context.Context, coll, match, cursor string, count int64, s Scope) (ids, raws []string, next string, err error) {
	set, indexed, err := b.owned(ctx, coll, s)
	if err != nil {
		return nil, nil, "", err
	}
	if match == "" {
		match = "*"
	}
	if indexed {
		if ids, next, err = b.scanCmd(ctx, "SSCAN", set, cursor, "MATCH", match, "COUNT", count); err != nil {
			return nil, nil, "", err
		}
		docs, err := b.getMany(ctx, coll, ids)
		if err != nil {
			return nil, nil, "", err
		}
		all := ids
		ids = make([]string, 0, len(all))
		for i, d := range docs {
			if d == nil {
				continue
			}
			if ok, err := s.owns(*d); err != nil {
				return nil, nil, "", err
			} else if ok {
				ids, raws = append(ids, all[i]), append(raws, *d)
			}
		}
		return ids, raws, next, nil
	}
	flat, next, err := b.scanCmd(ctx, "HSCAN", b.key.docs(coll), cursor, "MATCH", match, "COUNT", count)
	if err != nil {
		return nil, nil, "", err
	}
	for i := 0; i+1 < len(flat); i += 2 {
		if ok, err := s.owns(flat[i+1]); err != nil {
			return nil, nil, "", err
		} else if ok {
			ids, raws = append(ids, flat[i]), append(raws, flat[i+1])
		}
	}
	return ids, raws, next, nil
}

// find is FIND: match, order, page, and optionally project.
func (b *kvBackend) find(ctx context.Context, coll string, filter M, opt FindOpt, s Scope) ([]row, error) {
	order := rowOrder{keys: effectiveSortKeys(opt)}

	// "The next page of ids" needs no document but the ones it returns.
	if len(filter) == 0 && len(order.keys) == 0 && opt.Limit > 0 {
		ids, err := b.ids(ctx, coll, s)
		if err != nil {
			return nil, err
		}
		ids = ids[min(max(opt.Skip, 0), int64(len(ids))):]
		ids = ids[:min(opt.Limit, int64(len(ids)))]
		docs, err := b.getMany(ctx, coll, ids)
		if err != nil {
			return nil, err
		}
		rows := make([]row, 0, len(ids))
		for i, d := range docs {
			if d == nil {
				continue // deleted since the ids were listed
			}
			if ok, err := s.owns(*d); err != nil {
				return nil, err
			} else if ok {
				rows = append(rows, row{id: ids[i], raw: *d})
			}
		}
		return project(rows, opt.Projection)
	}

	want := filterFields(filter, order.keys)
	keep := newKeeper(retainCap(opt), order)
	var doc map[string]any // reused until a kept row needs it for sorting
	err := b.candidates(ctx, coll, filter, s, func(id, raw string) (err error) {
		if doc == nil {
			doc = make(map[string]any, len(want)+1)
		}
		doc, err = pickInto(doc, raw, want)
		if err != nil {
			return fmt.Errorf("dopdb: %s[%s]: %w", coll, id, err)
		}
		doc["_id"] = id
		if matchFilter(doc, filter) {
			r := row{id: id, raw: raw}
			if len(order.keys) > 0 {
				r.doc, doc = doc, nil
			}
			keep.push(r)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return project(pageOf(keep.sorted(), opt), opt.Projection)
}

// countFilter counts the documents in scope that match.
func (b *kvBackend) countFilter(ctx context.Context, coll string, filter M, s Scope) (int64, error) {
	if len(filter) == 0 {
		return b.count(ctx, coll, s) // one HLEN or SCARD, not a scan
	}
	want := filterFields(filter, nil)
	hits := map[string]struct{}{}
	doc := make(map[string]any, len(want)+1)
	err := b.candidates(ctx, coll, filter, s, func(id, raw string) (err error) {
		doc, err = pickInto(doc, raw, want)
		if err != nil {
			return fmt.Errorf("dopdb: %s[%s]: %w", coll, id, err)
		}
		doc["_id"] = id
		if matchFilter(doc, filter) {
			hits[id] = struct{}{}
		}
		return nil
	})
	return int64(len(hits)), err
}
