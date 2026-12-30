# Upgrading from v0.2 to v0.3

v0.3 changes the key layout, so **v0.2 data must be copied before v0.3 will serve it**. It refuses an old namespace instead of showing it as empty. Both engines have to move together: v0.2 and v0.3 cannot share a namespace.

## 1. Move the data

The old namespace is only read. Going back is pointing the configuration at the old name.

```bash
export DOPTIME_KVROCKS_URI=redis://localhost:6666      # DOPTIME_KVROCKS_PASSWORD if you use one

# reads and checks everything, writes nothing
go run ./cmd/dopdb-migrate -from appdb -to appdb3

# stop everything that writes to appdb, then
go run ./cmd/dopdb-migrate -from appdb -to appdb3 -apply
```

Then set `namespace = "appdb3"` and start v0.3. What is written to `appdb` after the copy stays there.

The tool refuses to start copying while there is a problem it cannot decide for you:

- **A collection name v0.3 does not allow** (`:`, `@`, `/`, whitespace, globs …): add `-rename old=new`, and rename it in your code.
- **A value that is not CBOR**: something other than dopdb wrote it. Fix or delete it.

It also notes entries of an owner-scoped collection that had no owner. They are kept, but only server code can reach them.

Unique and owner indexes are rebuilt from the documents the first time each collection is used. Existing duplicates of a `unique` field are logged and left unindexed.

## 2. Behaviour that changed

| v0.2 | v0.3 |
|---|---|
| In a scoped String/List/Set/ZSet collection, the first user of a key name owned it; others got 403 | Each user has a private key space. The same name is a different key |
| `HDEL`/`DEL`/`HMSET` stopped half way at a document they could not write | All or nothing, up to 500 documents per batch |
| A document without an owner went to the first scoped caller who wrote to it | It belongs to nobody; scoped callers cannot see or change it |
| Malformed JSON was stored as an empty document (Go) | 400, nothing changes |
| Unknown `?ds=` used the default datasource | 400 |
| Reserved entry names (`__owner`, …) were refused | Ordinary names. `ErrReservedKey` is never returned |
| `{"age": {"$lt": "x"}}` matched numbers | Comparisons only match values of the same type |
| Unusable filter operands (`$mod: [0.5, 0]`, a broken `$regex`) matched nothing or panicked | 400 |
| `$regex` in TypeScript was JavaScript's | RE2 syntax in both engines: no lookaround or backreferences |
| `HINCRBY` accepted `1.5` | Whole numbers only; use `HINCRBYFLOAT` |
| Incrementing could put a number into a field declared as a string | 409 |
| FIND results from Go had no `_id` | Every document carries `_id` |
| 500 responses carried the internal message | `internal error`; the details are in the log |
| A command on a collection of another kind: 404 in Go, 200 in TypeScript | 404 in both |

## 3. Go API

- `HttpAccessor` and the `Http*` methods (`HttpLPush`, `HttpStrGet`, …) are gone. Entry collections have typed methods: `queue.LPush(key, job)`, `cfg.Get(key)`, `board.ZAdd(key, scores)`. For one user's keys, use `queue.As(uid)`.
- `OwnerScope(coll, claims)` returns `(Scope, bool)` instead of a filter.
- `New` panics on a collection name v0.3 does not allow.
- API endpoint names drop `Req`, `Input`, … only as whole words. An input type `Login` was `/api/log` and is now `/api/login`; `InvoiceReq` was `/api/voice` and is now `/api/invoice`. Pin a name with `api.WithName`.
- `httpserve.ServeWithHandle` returns an error when the port is taken.

## 4. TypeScript API

- Declare entry collections by kind: `strings()`, `lists()`, `sets()`, `zsets()` instead of `collection({...})`. Scope them with `.scopedBy("@uid")`.
- `.ttl()` is gone. It never did anything.
- `cbor-x` is no longer a dependency; the package has none.
- `client.hset` resolves to the key it wrote, and `f.date()` fields arrive as `Date`.
- `f.date()` refuses strings that are not dates.
- New fields: `f.int()`, `f.array(...)`, `f.object({...})`, `f.any<T>()`.
