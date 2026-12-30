# 04 · TypeScript

`ts/` is a complete engine, not a client for the Go one. It needs Node 20 or later.

| Entry | For | Imports |
|---|---|---|
| `@kequnyang/dopdb` | the schema: `collection`, `strings`, `lists`, `sets`, `zsets`, `f`, `Infer`, the permission bits | nothing from Node: safe in a browser |
| `@kequnyang/dopdb/client` | `clientDb`, `apiClient` | the same |
| `@kequnyang/dopdb/server` | `serve`, `createNextHandler`, `serverDb`, `defineApi`, `KvBackend` | Node and `ioredis` |

The package has no dependencies. `ioredis` is a peer dependency of the server entry.

## The schema

```ts
import { collection, strings, lists, sets, zsets, f, ReadOnly, HSet, HDel } from "@kequnyang/dopdb";

export const schema = {
  users: collection({
    owner:   f.string().bind("@uid"),
    name:    f.string().trim().min(1),
    email:   f.string().lowercase().unique(),
    age:     f.int().optional(),
    tags:    f.array(f.string()).optional(),
    address: f.object({ city: f.string(), zip: f.string().optional() }).optional(),
    joined:  f.date().createdAt(),
  }).named("users").ownerScope("owner").httpOn(ReadOnly | HSet | HDel),

  settings: strings(f.object({ theme: f.string() })).named("settings").scopedBy("@uid").httpOn(),
  inbox:    lists(f.string()).named("inbox").scopedBy("@uid").httpOn(),
  tags:     sets(f.string()).named("tags").httpOn(ReadOnly),
  board:    zsets().named("board").httpOn(ReadOnly),
};
```

- `.named()` is the public and the storage name. `.inDb("analytics")` picks another datasource.
- `.ownerScope(field)` needs that field to be `.bind()`-ed: the server refuses to start otherwise.
- `.httpOn()` without arguments opens every command. The bits are `BigInt`s with the values of the Go ones.
- `f.any<T>()` holds any JSON and is not validated.

## Next.js

```ts
// app/api/[...slug]/route.ts
import { createNextHandler } from "@kequnyang/dopdb/server";
import { schema } from "@/dopdb-schema";

export const { GET, POST, OPTIONS } = createNextHandler({
  schema,
  kvrocks: { uri: process.env.KVROCKS_URI!, namespace: "appdb" },
  jwtSecret: process.env.JWT_SECRET!,     // an HS256 key, or an RS256 public key in PEM
});
export const runtime = "nodejs";          // the Redis client does not run on the Edge
```

The prefix is wherever the file is: in `app/db/[...slug]` it is `/db`, and the client gets `apiBase: "/db"`. The connection opens with the first request. For the Pages Router, use `srv.listener` below. A complete example is in `ts/examples/next-minimal`.

## Node

```ts
import { serve } from "@kequnyang/dopdb/server";

const srv = await serve({ schema, kvrocks: { uri, namespace: "appdb" }, jwtSecret, port: 8080 });

await srv.db.users.hset("u1", { owner: "u1", name: "Ada", email: "ada@x.io" }); // trusted, typed
await srv.db.inbox.as("u1").lpush("todo", "write");                             // one user's keys
await srv.close();                                                              // ends open watches too
```

Several datasources: `datasources: [{ name: "default", kvrocks }, { name: "analytics", kvrocks }]`. From a file: `serveFromConfig("config.toml", { schema })`. Without HTTP: `serverDb(schema, new KvBackend(redis, "appdb"))`.

Server code is not limited to 100 rows: `find` returns every match unless you pass a `limit`.

## The browser

```ts
import { clientDb } from "@kequnyang/dopdb/client";

const db = clientDb(schema, { baseUrl: "https://api.example.com", getToken: () => localStorage.token });

const id = await db.users.hset("@uuid", { name: "Ada", email: "ada@x.io" }); // the key it got
const u  = await db.users.hget(id);                    // typed, or null; u.joined is a Date
const adults = await db.users.find({ age: { $gte: 18 } }, { sort: { name: 1 }, limit: 20 });

await db.inbox.lpush("todo", "write", "test");         // [write, test, ...]
await db.settings.set("ui", { theme: "dark" }, { ttl: 3600 });

const stop = await db.users.watch(
  (e) => console.log(e.type, e.key, e.doc),
  { onReconnect: () => reload() },                     // events in the gap are gone: read again
);
```

Errors are classes: `ValidationError` (with `fields`), `UnauthorizedError`, `ForbiddenError`, `NotFoundError`, `ConflictError`.

Whole numbers beyond 2⁵³ do not fit a JavaScript number. The server sends them exactly, and `JSON.parse` in the browser rounds them: keep such ids as strings.

## Functional endpoints

```ts
import { defineApi } from "@kequnyang/dopdb/server";

export const greet = defineApi(function greet(input: { name: string }, ctx) {
  return { msg: `hi ${input.name}`, caller: ctx.claims.uid ?? null };
});

// in the browser, sharing only the types:
const call = apiClient<{ greet: typeof greet }>({ baseUrl, getToken });
const { msg } = await call("greet", { name: "Ada" });
```

`POST /api/greet` needs a grant: `permissions: new Permissions().grant("API", "greet")`, or a `permit` function.

## Regular expressions

`$regex` runs on a built-in linear-time engine with RE2 syntax, the same as Go's. JavaScript's own engine backtracks, and one hostile pattern can stop the process. Lookaround and backreferences are 400.

## Build and test

```bash
make ts            # install and build
make ts-typecheck
make ts-test       # what needs a server is skipped without DOPDB_TEST_KVROCKS_URI
```
