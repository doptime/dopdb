package dopdb

import (
	"context"
	"errors"
	"math"
	"strconv"

	"github.com/redis/go-redis/v9"
)

// ----------------------------------------------------------------------------
// ZSetCollection — the Redis Sorted-Set type. Members are plain strings; order is
// score, then member. Every method is one atomic server command.
// ----------------------------------------------------------------------------

// ZSetMember is one (member, score) pair.
type ZSetMember struct {
	M     string  `json:"m"`
	Score float64 `json:"score"`
}

// ZSetCollection is the handle to a Redis-ZSet collection.
type ZSetCollection[K comparable] struct{ entries[K] }

// NewZSet constructs a ZSet collection. WithCollection names it.
func NewZSet[K comparable](opts ...Option) *ZSetCollection[K] {
	return &ZSetCollection[K]{newEntries[K]("NewZSet", KindZSet, opts)}
}

// HttpOn exposes this collection over HTTP and declares its command set.
func (z *ZSetCollection[K]) HttpOn(perms ...Perm) *ZSetCollection[K] {
	setHTTPPerm(z.coll, permsFrom(perms))
	RegisterHttp(z)
	return z
}

// Ctx returns the same collection bound to ctx.
func (z *ZSetCollection[K]) Ctx(ctx context.Context) *ZSetCollection[K] {
	c := *z
	c.ctx = ctx
	return &c
}

// As returns one owner's sorted sets; see StringCollection.As.
func (z *ZSetCollection[K]) As(owner any) *ZSetCollection[K] { return &ZSetCollection[K]{z.as(owner)} }

func scoreArg(f float64) string {
	switch {
	case math.IsInf(f, -1):
		return "-inf"
	case math.IsInf(f, 1):
		return "+inf"
	}
	return strconv.FormatFloat(f, 'g', -1, 64)
}

func zmembers(ms []redis.Z, err error) ([]ZSetMember, error) {
	if err != nil && !isRedisNil(err) {
		return nil, err
	}
	out := make([]ZSetMember, len(ms))
	for i, m := range ms {
		s, _ := m.Member.(string)
		out[i] = ZSetMember{M: s, Score: m.Score}
	}
	return out, nil
}

// ZAdd sets scores and returns how many members were new.
func (z *ZSetCollection[K]) ZAdd(key K, scores map[string]float64) (int64, error) {
	r, k, err := z.at(key)
	if err != nil || len(scores) == 0 {
		return 0, err
	}
	zs := make([]redis.Z, 0, len(scores))
	for m, s := range scores {
		if math.IsNaN(s) {
			return 0, invalid("the score of %q is not a number", m)
		}
		zs = append(zs, redis.Z{Member: m, Score: s})
	}
	return r.ZAdd(z.ctx, k, zs...).Result()
}

// ZRem removes members and returns how many were there.
func (z *ZSetCollection[K]) ZRem(key K, members ...string) (int64, error) {
	r, k, err := z.at(key)
	if err != nil || len(members) == 0 {
		return 0, err
	}
	args := make([]any, len(members))
	for i, m := range members {
		args[i] = m
	}
	return r.ZRem(z.ctx, k, args...).Result()
}

// ZScore returns a member's score, or ErrNoDoc.
func (z *ZSetCollection[K]) ZScore(key K, member string) (float64, error) {
	r, k, err := z.at(key)
	if err != nil {
		return 0, err
	}
	s, err := r.ZScore(z.ctx, k, member).Result()
	if isRedisNil(err) {
		return 0, ErrNoDoc
	}
	return s, err
}

// ZCard returns the number of members.
func (z *ZSetCollection[K]) ZCard(key K) (int64, error) {
	r, k, err := z.at(key)
	if err != nil {
		return 0, err
	}
	return r.ZCard(z.ctx, k).Result()
}

// ZCount counts members with min <= score <= max; use math.Inf for no bound.
func (z *ZSetCollection[K]) ZCount(key K, min, max float64) (int64, error) {
	r, k, err := z.at(key)
	if err != nil {
		return 0, err
	}
	return r.ZCount(z.ctx, k, scoreArg(min), scoreArg(max)).Result()
}

// ZIncrBy adds to a member's score (absent = 0) and returns the new score.
func (z *ZSetCollection[K]) ZIncrBy(key K, member string, by float64) (float64, error) {
	r, k, err := z.at(key)
	if err != nil {
		return 0, err
	}
	return r.ZIncrBy(z.ctx, k, by, member).Result()
}

// ZRange returns members by rank, lowest score first; stop is inclusive.
func (z *ZSetCollection[K]) ZRange(key K, start, stop int64) ([]ZSetMember, error) {
	r, k, err := z.at(key)
	if err != nil {
		return nil, err
	}
	return zmembers(r.ZRangeWithScores(z.ctx, k, start, stop).Result())
}

// ZRevRange is ZRange, highest score first.
func (z *ZSetCollection[K]) ZRevRange(key K, start, stop int64) ([]ZSetMember, error) {
	r, k, err := z.at(key)
	if err != nil {
		return nil, err
	}
	return zmembers(r.ZRevRangeWithScores(z.ctx, k, start, stop).Result())
}

// ZRangeByScore returns members with min <= score <= max, lowest first.
func (z *ZSetCollection[K]) ZRangeByScore(key K, min, max float64) ([]ZSetMember, error) {
	r, k, err := z.at(key)
	if err != nil {
		return nil, err
	}
	return zmembers(r.ZRangeByScoreWithScores(z.ctx, k, &redis.ZRangeBy{Min: scoreArg(min), Max: scoreArg(max)}).Result())
}

// ZRevRangeByScore is ZRangeByScore, highest first.
func (z *ZSetCollection[K]) ZRevRangeByScore(key K, min, max float64) ([]ZSetMember, error) {
	r, k, err := z.at(key)
	if err != nil {
		return nil, err
	}
	return zmembers(r.ZRevRangeByScoreWithScores(z.ctx, k, &redis.ZRangeBy{Min: scoreArg(min), Max: scoreArg(max)}).Result())
}

// ZRank returns the 0-based rank, lowest score first, or ErrNoDoc.
func (z *ZSetCollection[K]) ZRank(key K, member string) (int64, error) {
	return z.rank(key, member, false)
}

// ZRevRank is ZRank, highest score first.
func (z *ZSetCollection[K]) ZRevRank(key K, member string) (int64, error) {
	return z.rank(key, member, true)
}

func (z *ZSetCollection[K]) rank(key K, member string, rev bool) (int64, error) {
	r, k, err := z.at(key)
	if err != nil {
		return 0, err
	}
	cmd := r.ZRank(z.ctx, k, member)
	if rev {
		cmd = r.ZRevRank(z.ctx, k, member)
	}
	n, err := cmd.Result()
	if isRedisNil(err) {
		return 0, ErrNoDoc
	}
	return n, err
}

// ZPopMin removes and returns up to count members with the lowest scores.
func (z *ZSetCollection[K]) ZPopMin(key K, count int64) ([]ZSetMember, error) {
	r, k, err := z.at(key)
	if err != nil {
		return nil, err
	}
	return zmembers(r.ZPopMin(z.ctx, k, max(count, 1)).Result())
}

// ZPopMax removes and returns up to count members with the highest scores.
func (z *ZSetCollection[K]) ZPopMax(key K, count int64) ([]ZSetMember, error) {
	r, k, err := z.at(key)
	if err != nil {
		return nil, err
	}
	return zmembers(r.ZPopMax(z.ctx, k, max(count, 1)).Result())
}

// ZRemRangeByRank removes members by rank and returns how many.
func (z *ZSetCollection[K]) ZRemRangeByRank(key K, start, stop int64) (int64, error) {
	r, k, err := z.at(key)
	if err != nil {
		return 0, err
	}
	return r.ZRemRangeByRank(z.ctx, k, start, stop).Result()
}

// ZRemRangeByScore removes members by score and returns how many.
func (z *ZSetCollection[K]) ZRemRangeByScore(key K, min, max float64) (int64, error) {
	r, k, err := z.at(key)
	if err != nil {
		return 0, err
	}
	return r.ZRemRangeByScore(z.ctx, k, scoreArg(min), scoreArg(max)).Result()
}

// HttpExec implements HttpCollection.
func (z *ZSetCollection[K]) HttpExec(ctx context.Context, r *HttpReq) (any, error) {
	h := ZSetCollection[string]{entries[string](z.request(ctx, r))}
	key, member := r.Key(), r.Query.Get("member")
	ranged := func(ms []ZSetMember, err error) (any, error) {
		if ws := r.Query.Get("withscores"); err != nil || ws == "1" || ws == "true" {
			return ms, err
		}
		names := make([]string, len(ms))
		for i, m := range ms {
			names[i] = m.M
		}
		return names, nil
	}
	switch r.Cmd {
	case "ZSCORE", "ZINCRBY", "ZRANK", "ZREVRANK":
		if !r.Query.Has("member") {
			return nil, invalid("%s requires ?member=", r.Cmd)
		}
	}
	switch r.Cmd {
	case "ZADD":
		body, err := parseObject(r.Body)
		if err != nil {
			return nil, err
		}
		scores := make(map[string]float64, len(body))
		for m, v := range body {
			f, isNum := asFloat(v)
			if !isNum {
				return nil, invalid(`ZADD body needs {"member":score,...}; the score of %q is not a number`, m)
			}
			scores[m] = f
		}
		return h.ZAdd(key, scores)
	case "ZREM":
		list, err := r.list("members")
		if err != nil {
			return nil, err
		}
		ms := make([]string, len(list))
		for i, v := range list {
			s, isStr := v.(string)
			if !isStr {
				return nil, invalid("ZREM members must be strings")
			}
			ms[i] = s
		}
		return h.ZRem(key, ms...)
	case "ZSCORE":
		return h.ZScore(key, member)
	case "ZCARD":
		n, err := h.ZCard(key)
		return map[string]any{"card": n}, err
	case "ZINCRBY":
		by, err := r.Float("n", math.NaN())
		if err != nil {
			return nil, err
		}
		if math.IsNaN(by) || math.IsInf(by, 0) {
			return nil, invalid("ZINCRBY requires ?n=<number>")
		}
		return h.ZIncrBy(key, member, by)
	case "ZRANK", "ZREVRANK":
		n, err := h.rank(key, member, r.Cmd == "ZREVRANK")
		if errors.Is(err, ErrNoDoc) {
			n, err = -1, nil
		}
		return map[string]any{"rank": n}, err
	case "ZPOPMIN", "ZPOPMAX":
		n, err := r.Int("count", 1)
		if err != nil {
			return nil, err
		}
		if r.Cmd == "ZPOPMAX" {
			return h.ZPopMax(key, n)
		}
		return h.ZPopMin(key, n)
	case "ZRANGE", "ZREVRANGE", "ZREMRANGEBYRANK":
		start, stop, err := r.span()
		if err != nil {
			return nil, err
		}
		switch r.Cmd {
		case "ZRANGE":
			return ranged(h.ZRange(key, start, stop))
		case "ZREVRANGE":
			return ranged(h.ZRevRange(key, start, stop))
		}
		return h.ZRemRangeByRank(key, start, stop)
	case "ZCOUNT", "ZRANGEBYSCORE", "ZREVRANGEBYSCORE", "ZREMRANGEBYSCORE":
		lo, err := r.Float("min", math.Inf(-1))
		if err != nil {
			return nil, err
		}
		hi, err := r.Float("max", math.Inf(1))
		if err != nil {
			return nil, err
		}
		switch r.Cmd {
		case "ZCOUNT":
			n, err := h.ZCount(key, lo, hi)
			return map[string]any{"count": n}, err
		case "ZRANGEBYSCORE":
			return ranged(h.ZRangeByScore(key, lo, hi))
		case "ZREVRANGEBYSCORE":
			return ranged(h.ZRevRangeByScore(key, lo, hi))
		}
		return h.ZRemRangeByScore(key, lo, hi)
	}
	return nil, errWrongCommand(r.Cmd)
}
