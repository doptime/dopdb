package dopdb

import (
	"context"
	"encoding/json"
	"reflect"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

// ----------------------------------------------------------------------------
// entries — the handle behind the String/List/Set/ZSet collection types.
//
// Each entry is one native Redis key, so there is no write plan, no index and no
// wrapper document: just a name, a datasource, a context, and whose entries they are.
//
// The four types embed it. In v0.2 they had only Http* methods taking a scope map and
// a datasource string, so server code that wanted to push a job onto a queue had to
// impersonate the HTTP layer; they now have ordinary typed methods, and the HTTP
// layer calls the same ones.
// ----------------------------------------------------------------------------

type entries[K comparable] struct {
	kind  Kind
	coll  string
	ds    string // bound datasource (""=default)
	ctx   context.Context
	scope Scope
}

func newEntries[K comparable](fn string, kind Kind, opts []Option) entries[K] {
	cfg := &config{}
	for _, o := range opts {
		o(cfg)
	}
	if cfg.collection == "" {
		panic("dopdb: " + fn + " needs a name; pass WithCollection(...)")
	}
	if err := checkName(cfg.collection); err != nil {
		panic(err.Error())
	}
	return entries[K]{kind: kind, coll: cfg.collection, ds: cfg.db, ctx: context.Background()}
}

// Collection returns the collection name.
func (e entries[K]) Collection() string { return e.coll }

// Kind returns the Redis type behind the collection.
func (e entries[K]) Kind() Kind { return e.kind }

// as narrows the handle to one owner's entries.
func (e entries[K]) as(owner any) entries[K] {
	id, ok := identity(owner)
	if !ok {
		panic("dopdb: As needs a non-empty string or a number, the value of the owner claim")
	}
	e.scope = Scope{Field: ownerFieldOf(e.coll), Owner: id}
	return e
}

// at resolves the backend and the Redis key of one entry.
func (e entries[K]) at(key K) (*redis.Client, string, error) {
	id, err := keyString(key)
	if err != nil {
		return nil, "", err
	}
	if id == "" {
		return nil, "", invalid("empty key")
	}
	b := backendFor(e.ds)
	if err := b.open(e.ctx); err != nil {
		return nil, "", err
	}
	return b.rdb, b.key.entries(e.kind, e.coll, e.scope) + id, nil
}

// request rebinds the handle to one HTTP request.
func (e entries[K]) request(ctx context.Context, r *HttpReq) entries[K] {
	e.ctx, e.scope = ctx, r.Scope
	if r.DS != "" {
		e.ds = r.DS
	}
	return e
}

// keyString is the one canonical form of a key: strings as they are, integers in base
// 10, anything else as JSON.
func keyString[K comparable](k K) (string, error) {
	rv := reflect.ValueOf(k)
	switch {
	case !rv.IsValid():
		return "", invalid("nil key")
	case rv.Kind() == reflect.String:
		return rv.String(), nil
	case rv.CanInt():
		return strconv.FormatInt(rv.Int(), 10), nil
	case rv.CanUint():
		return strconv.FormatUint(rv.Uint(), 10), nil
	}
	b, err := json.Marshal(k)
	return string(b), err
}

// parseKey is the inverse of keyString.
func parseKey[K comparable](id string) (K, error) {
	var k K
	rv := reflect.ValueOf(&k).Elem()
	switch {
	case rv.Kind() == reflect.String:
		rv.SetString(id)
	case rv.CanInt():
		n, err := strconv.ParseInt(id, 10, 64)
		if err != nil || rv.OverflowInt(n) {
			return k, invalid("key %q is not a %s", id, rv.Type())
		}
		rv.SetInt(n)
	case rv.CanUint():
		n, err := strconv.ParseUint(id, 10, 64)
		if err != nil || rv.OverflowUint(n) {
			return k, invalid("key %q is not a %s", id, rv.Type())
		}
		rv.SetUint(n)
	default:
		if err := json.Unmarshal([]byte(id), &k); err != nil {
			return k, invalid("key %q does not decode: %v", id, err)
		}
	}
	return k, nil
}

func encodeAll[T any](items []T) ([]any, error) {
	out := make([]any, len(items))
	for i, it := range items {
		b, err := encodeValue(it)
		if err != nil {
			return nil, err
		}
		out[i] = b
	}
	return out, nil
}

func decodeOne[T any](raw string, err error) (T, error) {
	var v T
	if isRedisNil(err) {
		return v, ErrNoDoc
	}
	if err != nil {
		return v, err
	}
	return v, decodeCBOR([]byte(raw), &v)
}

func decodeAll[T any](raws []string, err error) ([]T, error) {
	if err != nil {
		return nil, err
	}
	out := make([]T, len(raws)) // never nil: an absent key reads as [], not null
	for i, r := range raws {
		if out[i], err = decodeOne[T](r, nil); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ttlArg converts an optional expiry; go-redis treats 0 as "keep forever".
func ttlArg(ttl []time.Duration) time.Duration {
	if len(ttl) > 0 && ttl[0] > 0 {
		return ttl[0]
	}
	return 0
}
