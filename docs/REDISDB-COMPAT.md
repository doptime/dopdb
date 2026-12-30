# Redis commands and dopdb methods

For readers coming from `redisdb` or from Redis itself.

| Collection | Redis type | Key |
|---|---|---|
| `New[K, V]` · `collection()` | one HASH per collection, a CBOR document per field | `<ns>:h:<coll>` |
| `NewString[K]` · `strings()` | STRING | `<ns>:s:<coll>:<key>` |
| `NewList[K, E]` · `lists()` | LIST | `<ns>:l:<coll>:<key>` |
| `NewSet[K]` · `sets()` | SET | `<ns>:t:<coll>:<key>` |
| `NewZSet[K]` · `zsets()` | ZSET | `<ns>:z:<coll>:<key>` |

An owner-scoped entry collection has `<coll>@<owner>` in place of `<coll>`.

## Where a method is not the command of the same name

| Method | Difference |
|---|---|
| `HSET` `HSETNX` `HMSET` `HDEL` | one Lua commit that also keeps the unique values, the owner index and the events |
| `HINCRBY` `HINCRBYFLOAT` | on a field **inside** the document, by dot path |
| `HGETALL` `HKEYS` `HLEN` under an owner scope | from the owner index: only the caller's |
| `HRANDFIELD` under an owner scope | `SRANDMEMBER` of the owner index |
| `LPUSH k a b` | leaves `a, b, …`, the order given; Redis leaves `b, a, …` |
| `LSET` out of range, `LINSERT` without the pivot | an error; `inserted: false` |
| `SMEMBERS` | sorted by stored bytes, so the answer is stable |
| `ZRANK` of an absent member | `-1` over HTTP, `null` in the TypeScript client |
| `STRGETALL` | `SCAN` and `MGET`, with an optional glob |

Everything else is the Redis command. `HSCAN` cursors are the server's own: a page may be short or empty before the cursor comes back as `"0"`.

## Not there

- **Blocking pops** (`BLPOP`, `BRPOP`, `BRPOPLPUSH`). Use `watch`.
- **Expiry of a single document.** Entries of a String collection expire with `Set(k, v, ttl)`.
- **Redis Cluster.**
