// commands.ts — the command vocabulary, one table; the twin of Go's commands.go.
//
// Which commands exist, which kind of collection serves them, which are writes and
// which need a key: everything else in this package (the permission bits, the
// dispatcher's checks) is derived from here. spec/commands.json is the same table as
// data, and test/spec.test.ts compares the two.
//
// Bit values are persisted (Go's Permissions.SaveJSON, hard-coded masks), so new
// commands are appended, never inserted.

export type Kind = "hash" | "string" | "list" | "set" | "zset";
/** How many ?f= keys a command takes. */
export type KeyRule = "none" | "one" | "many";

export interface Command {
  readonly name: string;
  readonly bit: bigint;
  readonly kind: Kind;
  readonly write: boolean;
  readonly key: KeyRule;
}

export const HGet = 1n << 0n;
export const HSet = 1n << 1n;
export const HSetNX = 1n << 2n;
export const HDel = 1n << 3n;
export const Del = 1n << 4n;
export const HExists = 1n << 5n;
export const HGetAll = 1n << 6n;
export const HKeys = 1n << 7n;
export const HVals = 1n << 8n;
export const HLen = 1n << 9n;
export const HIncrBy = 1n << 10n;
export const HIncrByFloat = 1n << 11n;
export const HMSet = 1n << 12n;
export const HMGet = 1n << 13n;
export const Count = 1n << 14n;
export const Find = 1n << 15n;
export const FindOne = 1n << 16n;
export const Watch = 1n << 17n;
export const HScan = 1n << 18n;
export const HScanNoValues = 1n << 19n;
export const HRandField = 1n << 20n;
export const StrGet = 1n << 21n;
export const StrSet = 1n << 22n;
export const StrSetAll = 1n << 23n;
export const StrGetAll = 1n << 24n;
export const StrDel = 1n << 25n;
export const SAdd = 1n << 26n;
export const SRem = 1n << 27n;
export const SMembers = 1n << 28n;
export const SIsMember = 1n << 29n;
export const SCard = 1n << 30n;
export const LPush = 1n << 31n;
export const RPush = 1n << 32n;
export const LPop = 1n << 33n;
export const RPop = 1n << 34n;
export const LRange = 1n << 35n;
export const LLen = 1n << 36n;
export const LIndex = 1n << 37n;
export const LSet = 1n << 38n;
export const LRem = 1n << 39n;
export const LTrim = 1n << 40n;
export const LInsertBefore = 1n << 41n;
export const LInsertAfter = 1n << 42n;
export const ZAdd = 1n << 43n;
export const ZRem = 1n << 44n;
export const ZScore = 1n << 45n;
export const ZCard = 1n << 46n;
export const ZCount = 1n << 47n;
export const ZIncrBy = 1n << 48n;
export const ZRange = 1n << 49n;
export const ZRevRange = 1n << 50n;
export const ZRangeByScore = 1n << 51n;
export const ZRevRangeByScore = 1n << 52n;
export const ZRank = 1n << 53n;
export const ZRevRank = 1n << 54n;
export const ZPopMin = 1n << 55n;
export const ZPopMax = 1n << 56n;
export const ZRemRangeByRank = 1n << 57n;
export const ZRemRangeByScore = 1n << 58n;
export const SQL = 1n << 59n;

const c = (name: string, bit: bigint, kind: Kind, write: boolean, key: KeyRule): Command => ({ name, bit, kind, write, key });

export const COMMANDS: readonly Command[] = [
  c("HGET", HGet, "hash", false, "one"),
  c("HSET", HSet, "hash", true, "one"),
  c("HSETNX", HSetNX, "hash", true, "one"),
  c("HDEL", HDel, "hash", true, "many"),
  c("DEL", Del, "hash", true, "many"),
  c("HEXISTS", HExists, "hash", false, "one"),
  c("HGETALL", HGetAll, "hash", false, "none"),
  c("HKEYS", HKeys, "hash", false, "none"),
  c("HVALS", HVals, "hash", false, "none"),
  c("HLEN", HLen, "hash", false, "none"),
  c("HINCRBY", HIncrBy, "hash", true, "one"),
  c("HINCRBYFLOAT", HIncrByFloat, "hash", true, "one"),
  c("HMSET", HMSet, "hash", true, "none"),
  c("HMGET", HMGet, "hash", false, "many"),
  c("COUNT", Count, "hash", false, "none"),
  c("FIND", Find, "hash", false, "none"),
  c("FINDONE", FindOne, "hash", false, "none"),
  c("WATCH", Watch, "hash", false, "none"),
  c("HSCAN", HScan, "hash", false, "none"),
  c("HSCANNOVALUES", HScanNoValues, "hash", false, "none"),
  c("HRANDFIELD", HRandField, "hash", false, "none"),
  c("STRGET", StrGet, "string", false, "one"),
  c("STRSET", StrSet, "string", true, "one"),
  c("STRSETALL", StrSetAll, "string", true, "none"),
  c("STRGETALL", StrGetAll, "string", false, "none"),
  c("STRDEL", StrDel, "string", true, "many"),
  c("SADD", SAdd, "set", true, "one"),
  c("SREM", SRem, "set", true, "one"),
  c("SMEMBERS", SMembers, "set", false, "one"),
  c("SISMEMBER", SIsMember, "set", false, "one"),
  c("SCARD", SCard, "set", false, "one"),
  c("LPUSH", LPush, "list", true, "one"),
  c("RPUSH", RPush, "list", true, "one"),
  c("LPOP", LPop, "list", true, "one"),
  c("RPOP", RPop, "list", true, "one"),
  c("LRANGE", LRange, "list", false, "one"),
  c("LLEN", LLen, "list", false, "one"),
  c("LINDEX", LIndex, "list", false, "one"),
  c("LSET", LSet, "list", true, "one"),
  c("LREM", LRem, "list", true, "one"),
  c("LTRIM", LTrim, "list", true, "one"),
  c("LINSERTBEFORE", LInsertBefore, "list", true, "one"),
  c("LINSERTAFTER", LInsertAfter, "list", true, "one"),
  c("ZADD", ZAdd, "zset", true, "one"),
  c("ZREM", ZRem, "zset", true, "one"),
  c("ZSCORE", ZScore, "zset", false, "one"),
  c("ZCARD", ZCard, "zset", false, "one"),
  c("ZCOUNT", ZCount, "zset", false, "one"),
  c("ZINCRBY", ZIncrBy, "zset", true, "one"),
  c("ZRANGE", ZRange, "zset", false, "one"),
  c("ZREVRANGE", ZRevRange, "zset", false, "one"),
  c("ZRANGEBYSCORE", ZRangeByScore, "zset", false, "one"),
  c("ZREVRANGEBYSCORE", ZRevRangeByScore, "zset", false, "one"),
  c("ZRANK", ZRank, "zset", false, "one"),
  c("ZREVRANK", ZRevRank, "zset", false, "one"),
  c("ZPOPMIN", ZPopMin, "zset", true, "one"),
  c("ZPOPMAX", ZPopMax, "zset", true, "one"),
  c("ZREMRANGEBYRANK", ZRemRangeByRank, "zset", true, "one"),
  c("ZREMRANGEBYSCORE", ZRemRangeByScore, "zset", true, "one"),
  c("SQL", SQL, "hash", false, "none"),
];

export const COMMAND: ReadonlyMap<string, Command> = new Map(COMMANDS.map((x) => [x.name, x]));

const group = (write: boolean): bigint => COMMANDS.reduce((m, x) => (x.write === write ? m | x.bit : m), 0n);
/** Every non-mutating command. */
export const ReadOnly: bigint = group(false);
/** Every mutating command. */
export const Writes: bigint = group(true);
/** Everything — the httpOn() debug default. */
export const All: bigint = ReadOnly | Writes;
/** doptime-compatible alias for All. */
export const HashAll: bigint = All;
/** HTTP command name (upper-case) -> permission bit. */
export const CMD_BIT: Record<string, bigint> = Object.fromEntries(COMMANDS.map((x) => [x.name, x.bit]));
