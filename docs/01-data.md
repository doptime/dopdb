# 01 · Data

## Keys

```
<ns>:h:<coll>                    HASH    documents: field = id, value = CBOR
<ns>:{s,l,t,z}:<coll>:<key>      STRING, LIST, SET, ZSET: one entry
<ns>:{s,l,t,z}:<coll>@<owner>:<key>      … of an owner-scoped collection
<ns>:u:<coll>:<field>            HASH    unique index: value → id
<ns>:o:<coll>:<owner>            SET     owner index: the ids one owner holds
<ns>:e:<coll>                    channel for watch
<ns>:m                           HASH    layout version, index declarations
```

The type comes first and names cannot contain a separator, so every key reads exactly one way.

- **Namespace**: no `:`, whitespace or glob characters.
- **Collection name**: up to 200 bytes; none of `: @ / \ * ? [ ] { } % # & + " ' `` ` ``, whitespace or control characters.
- **Document ids and entry keys**: any non-empty string.
- **Owners** are percent-encoded outside `A-Z a-z 0-9 . _ ~ -`.

A namespace without a version stamp that already holds keys is refused with `ErrLayout`: it is v0.2 data (see [`UPGRADE-0.3.md`](./UPGRADE-0.3.md)) or somebody else's.

## Values

Canonical CBOR, identical in both engines. Field names come from the `json` tags. An integral number is stored as an integer however it was written; a time is stored in UTC. Set members and unique values are compared by their bytes, which is why this has to be exact.

## Hash collections

```go
type User struct {
    Name  string    `json:"name"`
    Email string    `json:"email" index:"unique"`
    Age   int       `json:"age"`
    At    time.Time `json:"at"`
}
var Users = dopdb.New[string, *User](dopdb.WithCollection("users"))
```

| Method | |
|---|---|
| `HSet(k, v)` · `Save(v)` | store; `Save` takes the key from the `json:"_id"` field, else `ID` |
| `HSetNX(k, v) (bool, error)` | store if absent; one caller wins |
| `HMSet(map)` | store many; each batch of 500 is all or nothing |
| `HGet(k)` | `ErrNoDoc` when absent |
| `HMGet(k...)` | aligned with the keys |
| `HGetAll` `HKeys` `HVals` `HLen` `HExists` `HRandField(n)` | |
| `HDel(k...)` · `Del(k)` | |
| `HIncrBy(k, path, n)` · `HIncrByFloat` | atomic, on a dot path inside the document |
| `Find(filter, opt)` · `FindOne` · `Count` | see below |
| `Query(sql)` · `QueryCount(sql)` | see [`05-sql.md`](./05-sql.md) |
| `HScan(cursor, match, n)` · `HScanNoValues` | `"0"` starts, and `"0"` coming back means done |
| `Ctx(ctx)` | the same collection, with a deadline or cancellation |
| `RebuildIndexes(ctx)` | see below |

### Writes

Every write is read → decide → commit. The commit is one Lua script that checks that each document is still what was read, and then moves the document, its unique values, its owner index and its event together. A conflict is retried. Writers of different documents do not disturb each other.

An increment replaces only the bytes of that number. A missing document or field starts at zero. A field that holds something else, or whose declared type cannot hold the result, is refused with `ErrFieldType`.

### Unique fields

`index:"unique"` (TypeScript: `.unique()`) makes a second holder of a value `ErrDuplicate`, HTTP 409. Documents without the field, or with null, claim nothing.

The declaration is stored in the namespace, so every process maintains it, including one with older code. Adding one builds the index over existing documents on first use; duplicates found then are logged and left unindexed.

Removing the tag does **not** stop enforcement, because an older process may still rely on it. Call `RebuildIndexes` to make the current declaration the only one, or after changing documents without dopdb. The TypeScript equivalent is `backend.rebuildIndexes(name)` on a `KvBackend`.

Other `index` tags are accepted and do nothing.

## String, List, Set, ZSet collections

One native Redis value per key.

```go
cfg   := dopdb.NewString[string](dopdb.WithCollection("cfg"))
queue := dopdb.NewList[string, *Job](dopdb.WithCollection("queue"))
tags  := dopdb.NewSet[string](dopdb.WithCollection("tags"))
board := dopdb.NewZSet[string](dopdb.WithCollection("board"))

cfg.Set("theme", "dark", time.Hour)              // optional expiry
queue.LPush("mail", job1, job2)                  // [job1, job2, ...]: in the order given
tags.SAdd("post:1", "go", "redis")
board.ZAdd("weekly", map[string]float64{"ann": 12})
```

The method names are the Redis commands. `Get`, `LPop`, `LIndex` and `ZScore` return `ErrNoDoc` when there is nothing. ZSet members are strings; everything else holds any value.

**Owner-scoped entries.** After `SetOwnerScope("queue", "owner", "uid")`, each user has a private key space over HTTP. Server code enters one with `queue.As(uid)`; without it, it reads the unowned space.

`LPUSH` keeps the order you give (`a, b` onto `[c]` is `[a, b, c]`), unlike Redis.

## Queries

```go
Users.Find(dopdb.M{"age": dopdb.M{"$gte": 18}},
    dopdb.FindOpt{SortKeys: []dopdb.SortKey{{Field: "name", Asc: true}}, Limit: 20})
```

Operators: `$eq $ne $gt $gte $lt $lte $in $nin $and $or $nor $not $exists $type $all $elemMatch $size $regex $options $mod`. Any other is refused.

- **Comparisons stay within a type.** `{age: {$gt: 5}}` never matches a string. A date compares with a date, or with a string that spells one.
- A dot path reaches into objects and arrays. A condition on an array field holds if any element satisfies it.
- `$regex` is RE2 syntax, at most 512 characters, in linear time. `$options` takes `i`, `m`, `s`.
- Sorting across types is `null < number < string < bool < date < array < object`; ties are broken by id.

### What they cost

| Query | Reads |
|---|---|
| filter on `_id` (`"x"`, `$eq`, `$in`) | those documents |
| no filter, with a limit | the ids, and one page of documents |
| `Count` without a filter | one `HLEN` or `SCARD` |
| owner-scoped | the caller's documents |
| anything else | every document in the collection |

A limit bounds the answer and the memory, not the work. Only the fields a filter names are decoded. On 20 000 documents, v0.2 against v0.3 (2-core VM, Redis 7, `make bench`):

| | v0.2 | v0.3 |
|---|---|---|
| equality filter | 60 ms, 25.6 MB | 39 ms, 6.3 MB |
| `$regex` | 63 ms | 39 ms |
| sorted, top 10 | 88 ms | 77 ms |
| first page, no filter | 31 ms | 8.7 ms |
| by `_id` | a scan | 0.05 ms |

Most of what remains is the network. Keep collections you filter without a scope in the tens of thousands of documents, and address the rest by key.

## Filling in and validating

Both run before every write, trusted or over HTTP.

- **Go.** `mod:"..."` tags fill or change a field, and time fields named `CreatedAt` and `UpdatedAt` are maintained. `validate:"..."` tags are checked by the validator you install; dopdb does not bring one, and logs a warning when a type has tags and none is installed:

  ```go
  dopdb.SetValidator(func(v any) error { return validate.Struct(v) }) // go-playground/validator
  ```
- **TypeScript.** The schema is the validation: `.required()`, `.min()`, `.enum()`, `.trim()`, `.default("@uuid")`, `.createdAt()`, and so on.
- An `@`-bound field (`json:"@uid"`, `.bind("@uid")`) is filled from the verified request. A client cannot set it.

## Datasources

```go
ds := dopdb.NewDatasources()
ds.Add("default", client, "appdb")
ds.Add("analytics", client, "analytics")
dopdb.SetDatasources(ds)
```

`WithDB("analytics")` binds a collection to one. Over HTTP `?ds=` selects it, and otherwise the collection's own is used. An unknown name is an error.
