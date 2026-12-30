# dopdb for agents and people in a hurry

The whole surface on one page. Depth is in `docs/`.

## Rules

1. **Declare collections; do not write endpoints.** The browser calls `db.notes.hset(...)`. Write a functional endpoint only for logic that is not reading or writing data.
2. **A collection is closed until `HttpOn`/`.httpOn`.** Without arguments it opens *everything*: say so, and list the commands before shipping.
3. **Ownership is declared, not filtered by hand.** Use `SetOwnerScope` / `.ownerScope` / `.scopedBy`. Never accept an owner id from the client.
4. **Ids are strings.** `"@uuid"` lets the server make one; `"@uid"` is the caller's own.
5. **A filter on content is a scan** of what the caller may see. Look things up by key, or by `_id: {$in: [...]}`.
6. **Names**: a collection name has no `:`, `@`, `/`, whitespace or glob characters; a namespace has no `:`.
7. **When changing dopdb itself**: change `spec/` first, then *both* engines, then run the conformance tests. After editing `lua/commit.lua`, run `make scripts`.

## Go

```go
import "github.com/doptime/dopdb"

type Note struct {
    Owner string    `json:"owner"`
    Slug  string    `json:"slug" index:"unique"`      // 409 on a duplicate
    Text  string    `json:"text" validate:"required"` // needs dopdb.SetValidator
    At    time.Time `json:"at"`
}

var Notes = dopdb.New[string, *Note](dopdb.WithCollection("notes")).
    HttpOn(dopdb.ReadOnly | dopdb.HSet | dopdb.HDel)

var (
    Settings = dopdb.NewString[string](dopdb.WithCollection("settings")).HttpOn()
    Inbox    = dopdb.NewList[string, string](dopdb.WithCollection("inbox")).HttpOn()
    Tags     = dopdb.NewSet[string](dopdb.WithCollection("tags")).HttpOn(dopdb.ReadOnly)
    Board    = dopdb.NewZSet[string](dopdb.WithCollection("board")).HttpOn(dopdb.ReadOnly)
)

func main() {
    dopdb.SetOwnerScope("notes", "owner", "uid") // document field, token claim
    dopdb.SetOwnerScope("inbox", "owner", "uid") // a private key space per user
    cfg, err := config.Load("config.toml")
    if err != nil { log.Fatal(err) }
    log.Fatal(httpserve.Serve(cfg))
}
```

Server code is trusted: no scope, no permissions.

```go
err := Notes.HSet("n1", &Note{Owner: "u1", Text: "hi"})
n, err := Notes.HGet("n1")                                     // errors.Is(err, dopdb.ErrNoDoc)
created, err := Notes.HSetNX("n1", n)
err = Notes.HIncrBy("n1", "stats.views", 1)
list, err := Notes.Find(dopdb.M{"owner": "u1"}, dopdb.FindOpt{
    SortKeys: []dopdb.SortKey{{Field: "at"}}, Limit: 20})      // Asc: false is newest first
rows, err := Notes.Query("SELECT * FROM notes WHERE text LIKE '%milk%' LIMIT 20")
v, err := Notes.Ctx(ctx).HGetAll()                             // with a deadline

Settings.Set("ui", map[string]any{"theme": "dark"}, time.Hour)
Inbox.As("u1").LPush("todo", "write", "test")                  // one user's keys
Board.ZIncrBy("weekly", "ann", 5)
```

Errors: `ErrNoDoc` 404 · `ErrForbidden` 403 · `ErrDuplicate` 409 · `ErrFieldType` 409 · `ErrInvalid` 400 · `ErrLayout` (v0.2 data).

A functional endpoint, at `POST /api/invite`:

```go
type InviteReq struct {
    Uid   string `json:"@uid"`   // from the verified token
    Email string `json:"email"`
}
var Invite = api.Api(func(in *InviteReq) (map[string]any, error) { … })
// grant it: perms := httpserve.NewPermissions(); perms.Grant("API", "invite")
//           httpserve.Serve(cfg, httpserve.WithPermissions(perms))
```

## TypeScript

```ts
// schema.ts: imported by server and browser
import { collection, strings, lists, sets, zsets, f, ReadOnly, HSet, HDel } from "@kequnyang/dopdb";

export const schema = {
  notes: collection({
    owner: f.string().bind("@uid"),
    slug:  f.string().unique().optional(),
    text:  f.string().required(),
    at:    f.date().createdAt(),
  }).named("notes").ownerScope("owner").httpOn(ReadOnly | HSet | HDel),
  inbox: lists(f.string()).named("inbox").scopedBy("@uid").httpOn(),
  board: zsets().named("board").httpOn(ReadOnly),
};
```

Fields: `string number int bool date array(item) object({...}) any<T>()`, with `optional required min max pattern enum trim lowercase uppercase title default counter createdAt updatedAt unique bind`.

```ts
// Next.js: app/api/[...slug]/route.ts
export const { GET, POST, OPTIONS } = createNextHandler({ schema, kvrocks: { uri, namespace: "appdb" }, jwtSecret });
export const runtime = "nodejs";

// or Node
const srv = await serve({ schema, kvrocks: { uri, namespace: "appdb" }, jwtSecret, port: 8080 });
await srv.db.notes.hget("n1");                       // trusted and typed
await srv.db.inbox.as("u1").lrange("todo");
```

```ts
// browser
const db = clientDb(schema, { baseUrl, getToken });
const id = await db.notes.hset("@uuid", { text: "hi" });
await db.notes.find({ text: { $regex: "milk" } }, { sort: { at: -1 }, limit: 20 });
await db.inbox.lpush("todo", "write");
await db.notes.watch((e) => apply(e), { onReconnect: reload });
```

Hash methods: `hget hset hsetnx hdel hexists hgetall hkeys hvals hlen hincrby hincrbyfloat hmset hmget hrandfield hscan hscannovalues count find findone sql sqlCount watch save`. `strings()`: `get set setAll all del`. The other kinds use the Redis names.

Errors: `ValidationError UnauthorizedError ForbiddenError NotFoundError ConflictError`.

## HTTP

`/api/<cmd>/<coll>?f=<key>`; reads GET, writes POST; `Authorization: Bearer <jwt>`. Every command, parameter and answer is in [`docs/02-http.md`](./docs/02-http.md).

| 400 | 401 | 403 | 404 | 405 | 409 | 413 |
|---|---|---|---|---|---|---|
| wrong request | who are you | not permitted, or not yours | not there | writes are POST | duplicate, or not a number | over 1 MiB |

## Filters

`$eq $ne $gt $gte $lt $lte $in $nin $and $or $nor $not $exists $type $all $elemMatch $size $regex $options $mod`

Comparisons stay within a type. A date compares with an ISO string. `$regex` is RE2. Anything else is 400.

## Keys, when looking by hand

```
<ns>:h:<coll>                         documents
<ns>:{s,l,t,z}:<coll>[@<owner>]:<key> entries
<ns>:u:<coll>:<field>                 unique index
<ns>:o:<coll>:<owner>                 owner index
<ns>:m                                layout version and index declarations
```

Do not write these by hand; if you must, run `RebuildIndexes` afterwards.

## What it does not do

Joins, multi-collection transactions, secondary indexes, per-document expiry, blocking pops, replay for `watch`, Redis Cluster.

## Working on dopdb

```bash
export DOPDB_TEST_KVROCKS_URI=redis://127.0.0.1:6666
go vet ./... && go test ./...                 # needs `npm install` in ts/ for conformance
(cd ts && npm run typecheck && npm test)
```

The map of files is in [`docs/00-overview.md`](./docs/00-overview.md).
