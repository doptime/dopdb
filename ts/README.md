# dopdb

**One schema, two equivalent engines (Go + TypeScript), one wire protocol.** Declare a collection once and get native types, runtime validation, a typed browser client (`fetch`), and a Node + KVRocks server — **no codegen, no writing it twice.**

This package is the **TypeScript engine**: a complete, standalone implementation (not a client SDK for a Go backend). It runs the server on Node and provides a typed browser client; it speaks the same URL wire protocol, command vocabulary, `@`-binding, isolation, and permission model as the Go engine, so the two are interchangeable.

```bash
npm install @kequnyang/dopdb
# server only: also install the peer
npm install ioredis
```

> Node 20 or later (ESM). `ioredis` is an optional peer dependency: only `@kequnyang/dopdb/server` needs it. The package itself has no dependencies.

> **From 0.2**: the key layout changed and data has to be copied. See [UPGRADE-0.3](https://github.com/doptime/dopdb/blob/main/docs/UPGRADE-0.3.md).

## Entry points

| Import | For | Pulls in |
|---|---|---|
| `@kequnyang/dopdb` | the shared schema (`collection`, `f`, permission constants) | no node builtins, no redis client — browser-safe |
| `@kequnyang/dopdb/client` | the browser `fetch` client | no node builtins, no redis client |
| `@kequnyang/dopdb/server` | the Node + KVRocks server (`serve`, `createNextHandler`, `serverDb`, `defineApi`) | `ioredis` |

## One schema, everywhere

```ts
// schema.ts — imported by client, server, and Next.js alike
import { collection, f, HGet, HGetAll, HSet, HDel } from "@kequnyang/dopdb";

export const schema = {
  notes: collection({
    _id:   f.string(),
    owner: f.string().bind("@uid"),          // owner comes from the JWT uid; the client can't change it
    text:  f.string().required(),
  })
    .named("notes")
    .ownerScope("owner")                      // row-level isolation
    .httpOn(HGet | HGetAll | HSet | HDel),    // expose + authorize (no args = All, debug only)
};
```

## Browser client — no fetch code, no API layer

```ts
import { clientDb } from "@kequnyang/dopdb/client";
import { schema } from "./schema";

const db = clientDb(schema, {
  baseUrl: "https://api.example.com",
  getToken: () => localStorage.token,
});

const id = await db.notes.hset("@uuid", { text: "buy milk" }); // the server makes the id
const mine = await db.notes.hgetall();                          // only my own notes
await db.notes.hdel(id);
```

`db.notes.*` is fully typed from the schema. There is no controller/service/DAO and no hand-written endpoint — the client safely operates on the database, and the framework enforces auth, isolation, and routing.

## Server

### In Next.js (App Router) — zero config

```ts
// app/api/[...slug]/route.ts
import { createNextHandler } from "@kequnyang/dopdb/server";
import { schema } from "@/schema";

export const { GET, POST, OPTIONS } = createNextHandler({
  schema,
  kvrocks: { uri: process.env.KVROCKS_URI!, namespace: "appdb" },
  jwtSecret: process.env.JWT_SECRET!,         // HS256 secret or RS256 PEM public key
});
export const runtime = "nodejs";              // the redis client is not Edge-compatible
```

This takes over `/api/hget/notes`, `/api/find/...`, `/api/<fn>`, watch (SSE), etc. The prefix follows the folder you place it in (rename to `app/db/[...slug]` for `/db/*`, no code change).

### Standalone Node

```ts
import { serve } from "@kequnyang/dopdb/server";
const srv = await serve({ schema, kvrocks: { uri, namespace: "appdb" }, jwtSecret, port: 8080 });

// trusted, in-process reads/writes (no scope/JWT):
const db = srv.db;   // the trusted, typed server-side db
await db.notes.hset("n1", { owner: "u1", text: "hi" });
```

## What you get

- **Zero glue code**: no endpoints, no fetch wrappers — the frontend calls database methods.
- **One set of types front-and-back**: change a field and both sides move together (a compile error, not a runtime surprise).
- **Multi-tenancy by default**: `@`-binding + `.ownerScope()` mean each user only ever sees their own rows, and the client can't widen it.
- **Permissions in one line**: `.httpOn(flags)` exposes + authorizes a collection (off by default); `Perm` constants are exported (as `BigInt`) and bit-compatible with the Go engine.
- **Redis data structures, natively**, with typed methods for each kind:

  ```ts
  import { strings, lists, sets, zsets, f } from "@kequnyang/dopdb";
  const schema = {
    inbox: lists(f.string()).named("inbox").scopedBy("@uid").httpOn(), // a private list per user
    board: zsets().named("board").httpOn(),
  };
  await db.inbox.lpush("todo", "write", "test");
  await db.board.zincrby("weekly", "ann", 5);
  ```
- **Queries**: `find({ age: { $gte: 18 } }, { sort: { name: 1 }, limit: 20 })`, or `sql("SELECT …")`.
- **Live updates**: `watch` streams changes over SSE.

### Know before you design

- **A filter on content is a scan**: of the caller's documents under an owner scope, of the whole collection otherwise. Filters on `_id` go straight to the document.
- **`unique` is the only index.** It is enforced atomically (409).
- **Documents do not expire one by one.** Entries of `strings()` do.
- **`watch` does not replay.** Re-read in `onReconnect`.

The full guide: [docs/04-typescript.md](https://github.com/doptime/dopdb/blob/main/docs/04-typescript.md).

## Security model

A collection answers nothing until `.httpOn()` says which commands it takes. Fields bound to a claim are filled from the verified token (HS256 or RS256), whatever the client sends. Filters go through an allowlist, and `$regex` runs in linear time. Ids are strings: JavaScript rounds large integers.

## License

MIT. See [`LICENSE`](./LICENSE). Source and issues: https://github.com/doptime/dopdb
