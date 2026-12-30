package dopdb

import (
	"context"
	"math"
	"strings"
	"time"
)

// ----------------------------------------------------------------------------
// StringCollection — the Redis String type: one CBOR value per key, native TTL.
// ----------------------------------------------------------------------------

// StringCollection is the handle to a Redis-String collection.
type StringCollection[K comparable] struct{ entries[K] }

// NewString constructs a String collection. WithCollection names it.
func NewString[K comparable](opts ...Option) *StringCollection[K] {
	return &StringCollection[K]{newEntries[K]("NewString", KindString, opts)}
}

// HttpOn exposes this collection over HTTP and declares its command set.
func (s *StringCollection[K]) HttpOn(perms ...Perm) *StringCollection[K] {
	setHTTPPerm(s.coll, permsFrom(perms))
	RegisterHttp(s)
	return s
}

// Ctx returns the same collection bound to ctx (deadline, cancellation).
func (s *StringCollection[K]) Ctx(ctx context.Context) *StringCollection[K] {
	c := *s
	c.ctx = ctx
	return &c
}

// As returns the entries of one owner of an owner-scoped collection — what that user
// sees over HTTP. Without it you address the collection's unowned entries, which no
// user can see.
func (s *StringCollection[K]) As(owner any) *StringCollection[K] {
	return &StringCollection[K]{s.as(owner)}
}

// EnsureTTL does nothing: KVRocks expires keys itself.
//
// Deprecated: kept for source compatibility.
func (s *StringCollection[K]) EnsureTTL(context.Context, string) error { return nil }

// Get returns the value at key, or ErrNoDoc.
func (s *StringCollection[K]) Get(key K) (any, error) {
	var v any
	err := s.GetInto(key, &v)
	return v, err
}

// GetInto decodes the value at key into out, a pointer. Missing is ErrNoDoc.
func (s *StringCollection[K]) GetInto(key K, out any) error {
	r, k, err := s.at(key)
	if err != nil {
		return err
	}
	raw, err := r.Get(s.ctx, k).Bytes()
	if isRedisNil(err) {
		return ErrNoDoc
	}
	if err != nil {
		return err
	}
	return decodeCBOR(raw, out)
}

// Set stores value at key, expiring after ttl if one is given.
func (s *StringCollection[K]) Set(key K, value any, ttl ...time.Duration) error {
	r, k, err := s.at(key)
	if err != nil {
		return err
	}
	raw, err := encodeValue(value)
	if err != nil {
		return err
	}
	return r.Set(s.ctx, k, raw, ttlArg(ttl)).Err()
}

// SetAll stores many values in one MSET, which is atomic. They do not expire.
func (s *StringCollection[K]) SetAll(items map[K]any) error {
	if len(items) == 0 {
		return nil
	}
	args := make([]any, 1, 1+2*len(items))
	args[0] = "MSET"
	b := backendFor(s.ds)
	for key, v := range items {
		_, k, err := s.at(key)
		if err != nil {
			return err
		}
		raw, err := encodeValue(v)
		if err != nil {
			return err
		}
		args = append(args, k, raw)
	}
	return b.rdb.Do(s.ctx, args...).Err()
}

// All returns every entry whose key matches the glob ("" = all). It walks the
// collection's keys, so it is for small collections and for one owner's entries.
func (s *StringCollection[K]) All(glob string) (map[K]any, error) {
	b := backendFor(s.ds)
	if err := b.open(s.ctx); err != nil {
		return nil, err
	}
	if glob == "" {
		glob = "*"
	}
	prefix := b.key.entries(s.kind, s.coll, s.scope)
	keys, err := b.scanKeys(s.ctx, escapeGlob(prefix)+glob)
	if err != nil {
		return nil, err
	}
	out := make(map[K]any, len(keys))
	for from := 0; from < len(keys); from += scanPage {
		page := keys[from:min(from+scanPage, len(keys))]
		vals, err := b.rdb.MGet(s.ctx, page...).Result()
		if err != nil {
			return nil, err
		}
		for i, v := range vals {
			raw, ok := v.(string)
			if !ok {
				continue // expired between SCAN and MGET
			}
			key, err := parseKey[K](strings.TrimPrefix(page[i], prefix))
			if err != nil {
				return nil, err
			}
			if out[key], err = decodeOne[any](raw, nil); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// Del deletes keys and returns how many existed.
func (s *StringCollection[K]) Del(keys ...K) (int64, error) {
	if len(keys) == 0 {
		return 0, nil
	}
	del := make([]string, len(keys))
	for i, key := range keys {
		_, k, err := s.at(key)
		if err != nil {
			return 0, err
		}
		del[i] = k
	}
	return backendFor(s.ds).rdb.Del(s.ctx, del...).Result()
}

// HttpExec implements HttpCollection.
func (s *StringCollection[K]) HttpExec(ctx context.Context, r *HttpReq) (any, error) {
	h := StringCollection[string]{entries[string](s.request(ctx, r))}
	switch r.Cmd {
	case "STRGET":
		return h.Get(r.Key())
	case "STRSET":
		v, err := r.member("v")
		if err != nil {
			return nil, err
		}
		exp, err := r.Int("expiration", 0)
		if err != nil {
			return nil, err
		}
		if exp < 0 || exp > math.MaxInt64/int64(time.Second) {
			return nil, invalid("?expiration= is out of range")
		}
		return okBody, h.Set(r.Key(), v, time.Duration(exp)*time.Second)
	case "STRSETALL":
		items, err := parseObject(r.Body)
		if err != nil {
			return nil, err
		}
		return okBody, h.SetAll(items)
	case "STRGETALL":
		return h.All(r.Query.Get("match"))
	case "STRDEL":
		n, err := h.Del(r.Keys...)
		return map[string]any{"ok": true, "deleted": n}, err
	}
	return nil, errWrongCommand(r.Cmd)
}
