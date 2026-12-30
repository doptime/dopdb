# dopdb

**Declare a collection once. The browser reads and writes it directly, typed, authorized and isolated per user, with no API layer in between.**

dopdb is a data layer over [Apache Kvrocks](https://kvrocks.apache.org/) (or any single-node Redis-protocol server). It has two interchangeable engines, Go and TypeScript, that speak one HTTP protocol and store the same bytes.

```ts
// schema.ts: shared by the server and the browser
import { collection, f, HGet, HGetAll, HSet, HDel } from "@kequnyang/dopdb";

export const schema = {
  notes: collection({
    owner: f.string().bind("@uid"),        // filled in from the verified token
    text:  f.string().required(),
  }).named("notes")
    .ownerScope("owner")                   // everyone sees their own rows, and only those
    .httpOn(HGet | HGetAll | HSet | HDel), // what a client may call; nothing without this
};
```

```ts
// in the browser: no endpoint, no fetch code
const db = clientDb(schema, { baseUrl, getToken });
const id = await db.notes.hset("@uuid", { text: "buy milk" }); // the server makes the id
const mine = await db.notes.hgetall();                          // typed, and only mine
```

The same collection on a Go server:

```go
type Note struct {
    Owner string `json:"owner"`
    Text  string `json:"text"`
}

var Notes = dopdb.New[string, *Note](dopdb.WithCollection("notes")).
    HttpOn(dopdb.HGet | dopdb.HGetAll | dopdb.HSet | dopdb.HDel)

func init() { dopdb.SetOwnerScope("notes", "owner", "uid") }
```

Mix them freely: a Go server with a TypeScript browser client, or both servers on one database.

## What you get

- **Native data structures.** Hash, String, List, Set and ZSet collections map to the Redis types, so `LPUSH` or `ZINCRBY` is one atomic command.
- **Atomic documents.** A document, its unique values, its owner index and its change event are committed together or not at all.
- **Queries.** `find({ age: { $gte: 18 } })` or `SELECT name FROM users WHERE age >= 18`.
- **Live updates.** `watch` streams changes to the browser over SSE.
- **Unique indexes**, answered with 409, built over existing data when you add one.
- **No runtime dependencies** in the npm package; `ioredis` is a peer dependency of the server entry only.

## Before you choose it

- **A filter on content is a scan.** A key/value store has no secondary index. An owner-scoped query reads what that owner has; an unscoped one reads the whole collection. Filters on `_id` go straight to the document.
- **Documents do not expire one by one.** A Hash collection is one Redis key. Entries of a String collection can expire.
- **`watch` does not replay.** After a gap, read again (`onReconnect`).
- **One node.** Redis Cluster is not supported.
- The browser talks to your data. The permission bitmask, the owner scope and the schema are the security boundary, so set them deliberately.

## Start

```bash
go get github.com/doptime/dopdb          # Go 1.22+
npm install @kequnyang/dopdb ioredis     # Node 20+
```

| Read | For |
|---|---|
| [`AGENTS.md`](./AGENTS.md) | the whole API on one page, for people and coding agents |
| [`docs/01-data.md`](./docs/01-data.md) | collections, storage, queries and their cost |
| [`docs/02-http.md`](./docs/02-http.md) | the wire protocol and the security model |
| [`docs/03-config.md`](./docs/03-config.md) · [`04-typescript.md`](./docs/04-typescript.md) · [`05-sql.md`](./docs/05-sql.md) | configuration · Next.js, Node and browser · SQL |
| [`docs/06-design.zh.md`](./docs/06-design.zh.md) | why it is built this way (Chinese) |
| [`docs/UPGRADE-0.3.md`](./docs/UPGRADE-0.3.md) | **moving from v0.2: the data has to be copied** |
| [`docs/RUNBOOK.md`](./docs/RUNBOOK.md) · [`TESTING.md`](./docs/TESTING.md) | operating it · running the tests |

## Publishing the npm package

`ts/` is published as `@kequnyang/dopdb` by [`publish-npm.yml`](./.github/workflows/publish-npm.yml), using the `NPM_TOKEN` secret of the GitHub environment of the same name.

1. Bump `version` in `ts/package.json`.
2. Publish a GitHub Release, or run the workflow by hand and pick a dist-tag. `dry_run` only packs.
