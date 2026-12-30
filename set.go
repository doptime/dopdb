package dopdb

import (
	"context"
	"slices"
)

// ----------------------------------------------------------------------------
// SetCollection — the Redis Set type. Members are any JSON value, stored in canonical
// CBOR, which is what makes deduplication mean "equal" (codec.go normalize).
// ----------------------------------------------------------------------------

// SetCollection is the handle to a Redis-Set collection.
type SetCollection[K comparable] struct{ entries[K] }

// NewSet constructs a Set collection. WithCollection names it.
func NewSet[K comparable](opts ...Option) *SetCollection[K] {
	return &SetCollection[K]{newEntries[K]("NewSet", KindSet, opts)}
}

// HttpOn exposes this collection over HTTP and declares its command set.
func (s *SetCollection[K]) HttpOn(perms ...Perm) *SetCollection[K] {
	setHTTPPerm(s.coll, permsFrom(perms))
	RegisterHttp(s)
	return s
}

// Ctx returns the same collection bound to ctx.
func (s *SetCollection[K]) Ctx(ctx context.Context) *SetCollection[K] {
	c := *s
	c.ctx = ctx
	return &c
}

// As returns one owner's sets; see StringCollection.As.
func (s *SetCollection[K]) As(owner any) *SetCollection[K] { return &SetCollection[K]{s.as(owner)} }

// SAdd adds members and returns how many were new.
func (s *SetCollection[K]) SAdd(key K, members ...any) (int64, error) {
	r, k, err := s.at(key)
	if err != nil || len(members) == 0 {
		return 0, err
	}
	args, err := encodeAll(members)
	if err != nil {
		return 0, err
	}
	return r.SAdd(s.ctx, k, args...).Result()
}

// SRem removes members and returns how many were there.
func (s *SetCollection[K]) SRem(key K, members ...any) (int64, error) {
	r, k, err := s.at(key)
	if err != nil || len(members) == 0 {
		return 0, err
	}
	args, err := encodeAll(members)
	if err != nil {
		return 0, err
	}
	return r.SRem(s.ctx, k, args...).Result()
}

// SMembers returns the members in a stable order (by encoded bytes; Redis promises
// none). An absent set is empty.
func (s *SetCollection[K]) SMembers(key K) ([]any, error) {
	r, k, err := s.at(key)
	if err != nil {
		return nil, err
	}
	raws, err := r.SMembers(s.ctx, k).Result()
	slices.Sort(raws)
	return decodeAll[any](raws, err)
}

// SIsMember reports membership.
func (s *SetCollection[K]) SIsMember(key K, member any) (bool, error) {
	r, k, err := s.at(key)
	if err != nil {
		return false, err
	}
	raw, err := encodeValue(member)
	if err != nil {
		return false, err
	}
	return r.SIsMember(s.ctx, k, raw).Result()
}

// SCard returns the number of members.
func (s *SetCollection[K]) SCard(key K) (int64, error) {
	r, k, err := s.at(key)
	if err != nil {
		return 0, err
	}
	return r.SCard(s.ctx, k).Result()
}

// HttpExec implements HttpCollection.
func (s *SetCollection[K]) HttpExec(ctx context.Context, r *HttpReq) (any, error) {
	h := SetCollection[string]{entries[string](s.request(ctx, r))}
	key := r.Key()
	switch r.Cmd {
	case "SADD", "SREM":
		ms, err := r.list("members")
		if err != nil {
			return nil, err
		}
		if r.Cmd == "SADD" {
			n, err := h.SAdd(key, ms...)
			return map[string]any{"ok": true, "added": n}, err
		}
		n, err := h.SRem(key, ms...)
		return map[string]any{"ok": true, "removed": n}, err
	case "SMEMBERS":
		return h.SMembers(key)
	case "SISMEMBER":
		// ?member= can only spell a string; {"member": 7} in a POST body can ask
		// about any value SADD accepts.
		var m any = r.Query.Get("member")
		if len(r.Body) > 0 {
			var err error
			if m, err = r.member("member"); err != nil {
				return nil, err
			}
		}
		is, err := h.SIsMember(key, m)
		return map[string]any{"member": is}, err
	case "SCARD":
		n, err := h.SCard(key)
		return map[string]any{"card": n}, err
	}
	return nil, errWrongCommand(r.Cmd)
}
