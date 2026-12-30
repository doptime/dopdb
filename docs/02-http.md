# 02 · HTTP

## URLs

```
/api/<cmd>/<coll>?f=<key>&ds=<datasource>      a data command
/api/<name>                                    a functional endpoint
```

Reads are GET; those that take a filter also accept POST. **Writes are POST only** (405 otherwise), because links, prefetchers and proxies issue GETs. Bodies are JSON, at most 1 MiB (413).

`?f=` repeats for commands that take several keys. `?ds=` defaults to the collection's own datasource; an unknown one is 400.

## What is checked, in order

1. The command exists — 400
2. The method fits — 405
3. The caller may use this command here — 403
4. The collection exists — 404
5. It is of the command's kind — 404
6. The datasource exists — 400
7. A scoped collection has an identified caller — 401
8. The keys are there and their `@`-tags resolve — 400, 401

Permission comes before existence, so answers do not reveal which collections there are.

## Commands

Every document in an answer carries `_id`.

### Hash

| Command | Parameters | Answer |
|---|---|---|
| `hget` | `f` | the document, or 404 |
| `hmget` | `f`, repeated | an array aligned with the keys; `null` when absent |
| `hgetall` | | `{ id: document }` |
| `hkeys` · `hvals` | | an array |
| `hlen` · `hexists` | `f` for `hexists` | `{ len }` · `{ exists }` |
| `hset` | `f`; body: the document | `{ ok, key }` |
| `hsetnx` | `f`; body: the document | `{ inserted, key }` |
| `hmset` | body: `{ id: document }` | `{ ok }` |
| `hdel` · `del` | `f`, repeated | `{ ok, deleted }` |
| `hincrby` · `hincrbyfloat` | `f`, `field` (a dot path), `n` | `{ ok, value }` |
| `find` | body: the filter (or `q`); `s`, `p`, `limit`, `skip` | an array |
| `findone` | the same | the first match, or 404 |
| `count` | body: the filter | `{ count }` |
| `sql` | body: the statement (or `q`) | an array, or `{ count }` |
| `hscan` · `hscannovalues` | `cursor`, `match`, `count` | `{ cursor, keys, values }` |
| `hrandfield` | `count` | an array of ids |
| `watch` | | an event stream |

`s` is a sort (`{"age":-1}`) and `p` a projection (`{"name":1}`). `limit` is 100 unless given, and at most 1000.

### String, List, Set, ZSet

All take `f`, except `strsetall` and `strgetall`.

| Command | Parameters | Answer |
|---|---|---|
| `strget` | | the value, or 404 |
| `strset` | body `{ "v": value }`; `expiration` in seconds | `{ ok }` |
| `strsetall` · `strgetall` | body `{ key: value }` · `match` | `{ ok }` · `{ key: value }` |
| `strdel` | `f`, repeated | `{ ok, deleted }` |
| `lpush` · `rpush` | body `{ "items": [...] }` | `{ ok, len }` |
| `lpop` · `rpop` | | the item, or 404 |
| `lrange` · `lindex` · `llen` | `start`, `stop` · `index` · | an array · the item or `null` · `{ len }` |
| `lset` · `lrem` · `ltrim` | `index`, `{ "item" }` · `count`, `{ "item" }` · `start`, `stop` | `{ ok }` · `{ ok, removed }` · `{ ok }` |
| `linsertbefore` · `linsertafter` | body `{ "pivot", "item" }` | `{ ok, inserted }` |
| `sadd` · `srem` | body `{ "members": [...] }` | `{ ok, added }` · `{ ok, removed }` |
| `smembers` · `sismember` · `scard` | · `member`, or body `{ "member" }` · | an array · `{ member }` · `{ card }` |
| `zadd` · `zrem` | body `{ member: score }` · `{ "members" }` | a number |
| `zscore` · `zincrby` | `member` · `member`, `n` | a number; `zscore` is 404 when absent |
| `zrank` · `zrevrank` | `member` | `{ rank }`; `-1` when absent |
| `zcard` · `zcount` | · `min`, `max` | `{ card }` · `{ count }` |
| `zrange` · `zrevrange` | `start`, `stop`, `withscores=1` | `[member]`, or `[{ m, score }]` |
| `zrangebyscore` · `zrevrangebyscore` | `min`, `max`, `withscores=1` | the same |
| `zpopmin` · `zpopmax` | `count` | `[{ m, score }]` |
| `zremrangebyrank` · `zremrangebyscore` | `start`, `stop` · `min`, `max` | a number |

## `@`-tags

In a key, `@name` at the start or after a character that is not a letter or digit is replaced on the server:

- `@uuid`, `@nanoid`, `@nanoid12` generate. The answer to `hset` says what the key became.
- any other name is a claim of the verified token: `?f=@uid` is "my own document". A missing claim is 401.

`ana@example.com` is an ordinary key.

In a document, fields bound to an `@`-name are filled by the server: claims, and `@key`, `@field`, `@remoteAddr`, `@host`, `@method`, `@path`, `@rawQuery`. Whatever a client sends under an `@`-name is dropped.

## Owner scope

```go
dopdb.SetOwnerScope("notes", "owner", "uid")   // document field, token claim
```
```ts
collection({ owner: f.string().bind("@uid"), … }).named("notes").ownerScope("owner")
lists(f.string()).named("inbox").scopedBy("@uid")
```

**Documents.** The server sets the owner field on every write. Somebody else's document reads as absent and refuses writes with 403. A document without an owner belongs to nobody. `hsetnx` on any existing id answers `inserted: false`, without saying whose it is. Collection-wide reads see the caller's documents, and cost what the caller owns.

**Entries.** Each caller has a private key space, so the same name is a different key for each.

A token without the claim is 401. Claims and owners are compared as strings, so a numeric `uid` fits a string field.

## Permissions

A collection is closed until it says which commands it takes:

```go
Notes.HttpOn(dopdb.ReadOnly | dopdb.HSet)   // HttpOn() without arguments opens everything: for debugging
```

`ReadOnly`, `Writes` and `All` are groups. `dopdb.SetHttpPerm` changes the set at run time. A `Permissions` map, which can be stored as JSON, adds grants on top; functional endpoints need one, as `API::<name>`.

## Watch

`GET /api/watch/<coll>` answers `text/event-stream`:

```
data: {"type":"insert","key":"n1","id":"n1","doc":{…}}
```

`key` and `id` are the same. `type` is `insert`, `replace`, `update` or `delete`; a delete has no `doc`. The headers are sent once the subscription is live, so changes made after them are seen. A comment every 25 seconds keeps proxies from closing the stream.

- **No replay.** Changes during a gap are missed: read again after reconnecting.
- Only writes made through dopdb are seen.
- A scoped watcher receives its own changes, deletes included.
- A consumer that falls 256 events behind is disconnected.

## Tokens

`Authorization: Bearer <jwt>`, HS256 or RS256 depending on whether the configured secret is a key or a PEM public key. `none`, a mismatched algorithm and expired tokens are refused with one message.

## Errors

`{ "error": "...", "code": "..." }`, and `fields` for validation in TypeScript.

| | code | |
|---|---|---|
| 400 | `validation` | the request is wrong; nothing changed |
| 401 | `unauthorized` | no valid token, or it lacks a needed claim |
| 403 | `forbidden` | not permitted, or somebody else's document |
| 404 | `not_found` | |
| 405 | `method_not_allowed` | |
| 409 | `conflict` | a unique value is taken, or the field cannot be incremented |
| 413 | `payload_too_large` | |
| 500 | `error` | the details are in the server's log |
