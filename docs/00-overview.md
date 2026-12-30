# 00 · Overview

One schema drives two complete engines, Go and TypeScript. Neither depends on the other. They agree on the URLs, the response bodies, the key names and the stored bytes, so either can take over the other's data while both are running.

## A request, end to end

```
GET /api/hget/notes?f=n1         Authorization: Bearer <jwt>
 │
 ├─ parse       path, query, token, body (≤ 1 MiB)
 ├─ authorize   command known → method → permission → collection → kind → datasource → caller → keys
 ├─ execute     the collection parses its own arguments and does the work, inside the caller's Scope
 │     reads    HGET / HMGET / owner index, decoding only the fields a filter names
 │     writes   read → decide → lua/commit.lua, a compare-and-set per document
 └─ answer      JSON, or { "error", "code" }
```

## The files

| Concern | Go | TypeScript | Agreed in |
|---|---|---|---|
| Command table: permission bit, kind, read/write, keys | `commands.go` | `commands.ts` | `spec/commands.json` |
| Names → Redis keys | `layout.go` | `layout.ts` | `spec/vectors/layout.json` |
| Values → bytes | `codec.go`, `lazy.go` | `codec.ts` | `spec/vectors/codec.json` |
| Filters, sorting, projection | `query.go`, `sanitize.go` | `query.ts`, `sanitize.ts`, `regex.ts` | `spec/vectors/query.json` |
| SQL | `sql.go` | `sql.ts` | `spec/vectors/sql.json` |
| `@`-tags and identities | `httpserve/context.go` | `tags.ts` | `spec/vectors/tags.json` |
| The write path | `kvrocks.go` | `kvrocks.ts` | `lua/commit.lua`, one script for both |
| Index declarations | `index.go` | `kvrocks.ts` | |
| Owner scope | `scope.go` | `kvrocks.ts`, `server.ts` | |
| Change events | `events.go` | `kvrocks.ts` | |
| Hash collections | `dopdb.go` | `server.ts` (`serverDb`) | |
| String, List, Set, ZSet | `string.go` `list.go` `set.go` `zset.go` | `entries.ts` | |
| HTTP | `http_accessor.go`, `httpserve/` | `server.ts` | live conformance tests |
| Functional API | `api/` | `api.ts` | |
| Browser client | — | `client.ts` | |

`ts/src/scripts.ts` is generated from `lua/commit.lua` by `make scripts`. A test fails when it is stale.

## Two faces

- **Trusted**: server code. Go collection methods, or `serverDb(schema, backend)` / `srv.db`. No scope, no permissions, no token.
- **Controlled**: HTTP. Every request has passed the checks above, and runs in a scope it can neither widen nor omit.

## Decisions, in one line each

The reasons are in [`06-design.zh.md`](./06-design.zh.md).

- Two engines and one specification as data, rather than one core in Rust behind cgo and WASM.
- Bound to the Redis protocol directly; there is no storage abstraction.
- One write path for every document write.
- The owner is part of an entry's key, and an index beside a document.
- Index declarations live in the database, not only in the code.
- A caller's mistake is a 400 that changes nothing; an internal failure is a 500 that says nothing.
