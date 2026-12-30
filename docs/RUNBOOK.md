# Runbook

## Requirements

- Go 1.22+ for the Go engine; Node 20+ for the TypeScript one.
- KVRocks, or any single-node Redis-protocol server with Lua scripting.

## The server

1. **No eviction.** Documents, owner indexes and unique values are ordinary keys. Set `maxmemory-policy noeviction`: an evicted owner index hides data, and an evicted unique index lets duplicates in.
2. **One node.** A commit touches several keys of a collection, which a cluster may place on different nodes. Use one server per datasource.
3. **Durability** is the server's. Keep its data directory on persistent storage.

## Start

```bash
export DOPTIME_JWT_SECRET="…"                    # an HS256 key, or an RS256 public key in PEM
export DOPTIME_KVROCKS_URI="redis://host:6666"
export DOPTIME_KVROCKS_PASSWORD="…"              # if used
./your-server                                    # config.Load → httpserve.Serve
```

See [`03-config.md`](./03-config.md) for the file.

```bash
curl -XPOST "localhost:8080/api/hset/users?f=u1" -H "Authorization: Bearer $T" -d '{"name":"Ada"}'
curl "localhost:8080/api/hget/users?f=u1" -H "Authorization: Bearer $T"
curl -XPOST "localhost:8080/api/find/users?limit=20" -H "Authorization: Bearer $T" -d '{"age":{"$gte":18}}'
curl -N "localhost:8080/api/watch/users" -H "Authorization: Bearer $T"
```

## What a message means

| Message | Do |
|---|---|
| `namespace is not on key layout v2` | It holds v0.2 data: [`UPGRADE-0.3.md`](./UPGRADE-0.3.md). Or something else's keys: choose another namespace |
| `owner-scoped by "a" in this namespace but "b" in this process` | Two versions of the code disagree. Deploy one, then `RebuildIndexes` |
| `the value of unique field … is already held by another document` | Existing duplicates, found when the index was built. Change one of them; it is indexed by that write |
| `has validate tags, but no validator is installed` | Call `dopdb.SetValidator` |
| 500 `internal error` | The cause is in the server's log, with the request path |

## After changing data behind dopdb's back

`collection.RebuildIndexes(ctx)`, or `backend.rebuildIndexes(name)` in TypeScript. Reads and writes go on meanwhile, but uniqueness is not guaranteed until it returns.

## Looking inside

```bash
redis-cli -p 6666 hgetall appdb:m              # layout version, index declarations
redis-cli -p 6666 hlen appdb:h:users           # documents
redis-cli -p 6666 scard appdb:o:users:u1       # how many u1 owns
redis-cli -p 6666 --scan --pattern 'appdb:l:inbox@u1:*'
```

Values are CBOR; [cbor.me](https://cbor.me) reads them.

## Sizing

- A filter without an owner scope reads the whole collection. Keep those in the tens of thousands of documents.
- `hgetall` has no limit: page with `hscan` when a collection can grow.
- `strgetall` walks the keys of the namespace; use it on small collections.

## Upgrading and going back

[`UPGRADE-0.3.md`](./UPGRADE-0.3.md). The older move from MongoDB is recorded in `MIGRATION-KVROCKS.md`.
