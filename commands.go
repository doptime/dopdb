package dopdb

import "strings"

// ----------------------------------------------------------------------------
// The command vocabulary — one table.
//
// Which commands exist, which kind of collection serves them, which are writes and
// which need a key used to be spelled out in five separate maps here and five more in
// TypeScript, and "added it everywhere but one" was a recurring bug. Everything else
// is derived from this. spec/commands.json is the same table as data; both engines'
// tests compare themselves with it.
// ----------------------------------------------------------------------------

// KeyRule says how many ?f= keys a command takes.
type KeyRule byte

const (
	NoKey KeyRule = iota
	OneKey
	ManyKeys // one or more
)

// Command describes one verb of the closed vocabulary.
type Command struct {
	Name  string // upper case, as in the URL (which is case-insensitive)
	Bit   Perm
	Kind  Kind
	Write bool // mutates: POST only
	Key   KeyRule
}

var commands = []Command{
	{"HGET", HGet, KindHash, false, OneKey},
	{"HSET", HSet, KindHash, true, OneKey},
	{"HSETNX", HSetNX, KindHash, true, OneKey},
	{"HDEL", HDel, KindHash, true, ManyKeys},
	{"DEL", Del, KindHash, true, ManyKeys},
	{"HEXISTS", HExists, KindHash, false, OneKey},
	{"HGETALL", HGetAll, KindHash, false, NoKey},
	{"HKEYS", HKeys, KindHash, false, NoKey},
	{"HVALS", HVals, KindHash, false, NoKey},
	{"HLEN", HLen, KindHash, false, NoKey},
	{"HINCRBY", HIncrBy, KindHash, true, OneKey},
	{"HINCRBYFLOAT", HIncrByFloat, KindHash, true, OneKey},
	{"HMSET", HMSet, KindHash, true, NoKey},
	{"HMGET", HMGet, KindHash, false, ManyKeys},
	{"COUNT", Count, KindHash, false, NoKey},
	{"FIND", Find, KindHash, false, NoKey},
	{"FINDONE", FindOne, KindHash, false, NoKey},
	{"WATCH", Watch, KindHash, false, NoKey},
	{"HSCAN", HScan, KindHash, false, NoKey},
	{"HSCANNOVALUES", HScanNoValues, KindHash, false, NoKey},
	{"HRANDFIELD", HRandField, KindHash, false, NoKey},
	{"STRGET", StrGet, KindString, false, OneKey},
	{"STRSET", StrSet, KindString, true, OneKey},
	{"STRSETALL", StrSetAll, KindString, true, NoKey},
	{"STRGETALL", StrGetAll, KindString, false, NoKey},
	{"STRDEL", StrDel, KindString, true, ManyKeys},
	{"SADD", SAdd, KindSet, true, OneKey},
	{"SREM", SRem, KindSet, true, OneKey},
	{"SMEMBERS", SMembers, KindSet, false, OneKey},
	{"SISMEMBER", SIsMember, KindSet, false, OneKey},
	{"SCARD", SCard, KindSet, false, OneKey},
	{"LPUSH", LPush, KindList, true, OneKey},
	{"RPUSH", RPush, KindList, true, OneKey},
	{"LPOP", LPop, KindList, true, OneKey},
	{"RPOP", RPop, KindList, true, OneKey},
	{"LRANGE", LRange, KindList, false, OneKey},
	{"LLEN", LLen, KindList, false, OneKey},
	{"LINDEX", LIndex, KindList, false, OneKey},
	{"LSET", LSet, KindList, true, OneKey},
	{"LREM", LRem, KindList, true, OneKey},
	{"LTRIM", LTrim, KindList, true, OneKey},
	{"LINSERTBEFORE", LInsertBefore, KindList, true, OneKey},
	{"LINSERTAFTER", LInsertAfter, KindList, true, OneKey},
	{"ZADD", ZAdd, KindZSet, true, OneKey},
	{"ZREM", ZRem, KindZSet, true, OneKey},
	{"ZSCORE", ZScore, KindZSet, false, OneKey},
	{"ZCARD", ZCard, KindZSet, false, OneKey},
	{"ZCOUNT", ZCount, KindZSet, false, OneKey},
	{"ZINCRBY", ZIncrBy, KindZSet, true, OneKey},
	{"ZRANGE", ZRange, KindZSet, false, OneKey},
	{"ZREVRANGE", ZRevRange, KindZSet, false, OneKey},
	{"ZRANGEBYSCORE", ZRangeByScore, KindZSet, false, OneKey},
	{"ZREVRANGEBYSCORE", ZRevRangeByScore, KindZSet, false, OneKey},
	{"ZRANK", ZRank, KindZSet, false, OneKey},
	{"ZREVRANK", ZRevRank, KindZSet, false, OneKey},
	{"ZPOPMIN", ZPopMin, KindZSet, true, OneKey},
	{"ZPOPMAX", ZPopMax, KindZSet, true, OneKey},
	{"ZREMRANGEBYRANK", ZRemRangeByRank, KindZSet, true, OneKey},
	{"ZREMRANGEBYSCORE", ZRemRangeByScore, KindZSet, true, OneKey},
	{"SQL", SQL, KindHash, false, NoKey},
}

var commandByName = func() map[string]Command {
	m := make(map[string]Command, len(commands))
	for _, c := range commands {
		m[c.Name] = c
	}
	return m
}()

// LookupCommand resolves a verb, case-insensitively.
func LookupCommand(name string) (Command, bool) {
	c, ok := commandByName[strings.ToUpper(name)]
	return c, ok
}
