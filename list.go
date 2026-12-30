package dopdb

import (
	"context"
	"errors"
	"slices"
	"strings"
)

// ----------------------------------------------------------------------------
// ListCollection — the Redis List type. Every method is one atomic server command.
//
// One deliberate difference from raw Redis: LPush(k, a, b) onto [c] gives [a, b, c],
// the order it was written in, where LPUSH gives [b, a, c].
// ----------------------------------------------------------------------------

// ListCollection is the handle to a Redis-List collection of E.
type ListCollection[K comparable, E any] struct{ entries[K] }

// NewList constructs a List collection. WithCollection names it.
func NewList[K comparable, E any](opts ...Option) *ListCollection[K, E] {
	return &ListCollection[K, E]{newEntries[K]("NewList", KindList, opts)}
}

// HttpOn exposes this collection over HTTP and declares its command set.
func (l *ListCollection[K, E]) HttpOn(perms ...Perm) *ListCollection[K, E] {
	setHTTPPerm(l.coll, permsFrom(perms))
	RegisterHttp(l)
	return l
}

// Ctx returns the same collection bound to ctx.
func (l *ListCollection[K, E]) Ctx(ctx context.Context) *ListCollection[K, E] {
	c := *l
	c.ctx = ctx
	return &c
}

// As returns one owner's lists; see StringCollection.As.
func (l *ListCollection[K, E]) As(owner any) *ListCollection[K, E] {
	return &ListCollection[K, E]{l.as(owner)}
}

// LPush inserts items at the head, in the order given, and returns the new length.
func (l *ListCollection[K, E]) LPush(key K, items ...E) (int64, error) {
	rev := slices.Clone(items)
	slices.Reverse(rev)
	return l.push(key, rev, true)
}

// RPush appends items and returns the new length.
func (l *ListCollection[K, E]) RPush(key K, items ...E) (int64, error) {
	return l.push(key, items, false)
}

func (l *ListCollection[K, E]) push(key K, items []E, head bool) (int64, error) {
	r, k, err := l.at(key)
	if err != nil {
		return 0, err
	}
	if len(items) == 0 {
		return r.LLen(l.ctx, k).Result()
	}
	args, err := encodeAll(items)
	if err != nil {
		return 0, err
	}
	if head {
		return r.LPush(l.ctx, k, args...).Result()
	}
	return r.RPush(l.ctx, k, args...).Result()
}

// LPop removes and returns the first element, or ErrNoDoc.
func (l *ListCollection[K, E]) LPop(key K) (v E, err error) {
	r, k, err := l.at(key)
	if err != nil {
		return v, err
	}
	return decodeOne[E](r.LPop(l.ctx, k).Result())
}

// RPop removes and returns the last element, or ErrNoDoc.
func (l *ListCollection[K, E]) RPop(key K) (v E, err error) {
	r, k, err := l.at(key)
	if err != nil {
		return v, err
	}
	return decodeOne[E](r.RPop(l.ctx, k).Result())
}

// LRange returns elements start..stop inclusive; negative indexes count from the end.
func (l *ListCollection[K, E]) LRange(key K, start, stop int64) ([]E, error) {
	r, k, err := l.at(key)
	if err != nil {
		return nil, err
	}
	return decodeAll[E](r.LRange(l.ctx, k, start, stop).Result())
}

// LLen returns the length; an absent list has length 0.
func (l *ListCollection[K, E]) LLen(key K) (int64, error) {
	r, k, err := l.at(key)
	if err != nil {
		return 0, err
	}
	return r.LLen(l.ctx, k).Result()
}

// LIndex returns the element at index, or ErrNoDoc.
func (l *ListCollection[K, E]) LIndex(key K, index int64) (v E, err error) {
	r, k, err := l.at(key)
	if err != nil {
		return v, err
	}
	return decodeOne[E](r.LIndex(l.ctx, k, index).Result())
}

// LSet replaces the element at index. ErrNoDoc when there is none.
func (l *ListCollection[K, E]) LSet(key K, index int64, item E) error {
	r, k, err := l.at(key)
	if err != nil {
		return err
	}
	raw, err := encodeValue(item)
	if err != nil {
		return err
	}
	if err = r.LSet(l.ctx, k, index, raw).Err(); err != nil {
		msg := strings.ToLower(err.Error())
		if strings.Contains(msg, "out of range") || strings.Contains(msg, "no such key") {
			return ErrNoDoc
		}
	}
	return err
}

// LRem removes elements equal to item: count > 0 from the head, < 0 from the tail,
// 0 all of them. It returns how many went.
func (l *ListCollection[K, E]) LRem(key K, count int64, item E) (int64, error) {
	r, k, err := l.at(key)
	if err != nil {
		return 0, err
	}
	raw, err := encodeValue(item)
	if err != nil {
		return 0, err
	}
	return r.LRem(l.ctx, k, count, raw).Result()
}

// LTrim keeps only elements start..stop.
func (l *ListCollection[K, E]) LTrim(key K, start, stop int64) error {
	r, k, err := l.at(key)
	if err != nil {
		return err
	}
	return r.LTrim(l.ctx, k, start, stop).Err()
}

// LInsertBefore inserts item before the first element equal to pivot. It reports
// whether the pivot was found.
func (l *ListCollection[K, E]) LInsertBefore(key K, pivot, item E) (bool, error) {
	return l.insert(key, "BEFORE", pivot, item)
}

// LInsertAfter is LInsertBefore, after the pivot.
func (l *ListCollection[K, E]) LInsertAfter(key K, pivot, item E) (bool, error) {
	return l.insert(key, "AFTER", pivot, item)
}

func (l *ListCollection[K, E]) insert(key K, where string, pivot, item E) (bool, error) {
	r, k, err := l.at(key)
	if err != nil {
		return false, err
	}
	p, err := encodeValue(pivot)
	if err != nil {
		return false, err
	}
	raw, err := encodeValue(item)
	if err != nil {
		return false, err
	}
	n, err := r.LInsert(l.ctx, k, where, p, raw).Result()
	return n > 0, err
}

// HttpExec implements HttpCollection.
func (l *ListCollection[K, E]) HttpExec(ctx context.Context, r *HttpReq) (any, error) {
	h := ListCollection[string, any]{entries[string](l.request(ctx, r))}
	key := r.Key()
	switch r.Cmd {
	case "LPUSH", "RPUSH":
		items, err := r.list("items")
		if err != nil {
			return nil, err
		}
		push := h.RPush
		if r.Cmd == "LPUSH" {
			push = h.LPush
		}
		n, err := push(key, items...)
		return map[string]any{"ok": true, "len": n}, err
	case "LPOP":
		return h.LPop(key)
	case "RPOP":
		return h.RPop(key)
	case "LRANGE", "LTRIM":
		start, stop, err := r.span()
		if err != nil {
			return nil, err
		}
		if r.Cmd == "LTRIM" {
			return okBody, h.LTrim(key, start, stop)
		}
		return h.LRange(key, start, stop)
	case "LLEN":
		n, err := h.LLen(key)
		return map[string]any{"len": n}, err
	case "LINDEX":
		i, err := r.Int("index", 0)
		if err != nil {
			return nil, err
		}
		v, err := h.LIndex(key, i)
		if errors.Is(err, ErrNoDoc) {
			return nil, nil // out of range is null, as in Redis
		}
		return v, err
	case "LSET":
		i, err := r.Int("index", 0)
		if err != nil {
			return nil, err
		}
		item, err := r.member("item")
		if err != nil {
			return nil, err
		}
		return okBody, h.LSet(key, i, item)
	case "LREM":
		n, err := r.Int("count", 0)
		if err != nil {
			return nil, err
		}
		item, err := r.member("item")
		if err != nil {
			return nil, err
		}
		removed, err := h.LRem(key, n, item)
		return map[string]any{"ok": true, "removed": removed}, err
	case "LINSERTBEFORE", "LINSERTAFTER":
		pivot, err := r.member("pivot")
		if err != nil {
			return nil, err
		}
		item, err := r.member("item")
		if err != nil {
			return nil, err
		}
		insert := h.LInsertBefore
		if r.Cmd == "LINSERTAFTER" {
			insert = h.LInsertAfter
		}
		found, err := insert(key, pivot, item)
		return map[string]any{"ok": true, "inserted": found}, err
	}
	return nil, errWrongCommand(r.Cmd)
}
