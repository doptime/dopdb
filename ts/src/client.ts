// client.ts — the browser half. No WASM. Builds a typed `db` proxy from the one
// schema and a typed API caller from the server's api type. All it does under
// the hood is fetch.
//
//   import { db as schema } from "./shared/schema";          // the single source
//   import { clientDb } from "@kequnyang/dopdb/client";
//   const db = clientDb(schema, { baseUrl: "https://api.example.com",
//                                 getToken: () => localStorage.token });
//   const u = await db.User.hget("u1");        // u: User | null   (typed)
//   await db.Order.hset(oid, { total: 12 });   // owner is @-bound server-side
//
//   import type { api } from "../server/api";  // type-only: handlers never ship
//   import { apiClient } from "@kequnyang/dopdb/client";
//   const call = apiClient<typeof api>({ baseUrl });
//   const out = await call("greet", { name: "Ada" });   // typed in & out

import { reviveShape, reviveDates, type Collection, type Entries, type Infer, type InferInput } from "./schema.js";
import { sanitizeFilter, type Filter } from "./sanitize.js";
import { errorFromResponse } from "./errors.js";
import { type Endpoint, type ApiMap } from "./api.js";

export type TokenGetter = () => string | null | undefined | Promise<string | null | undefined>;

export interface ClientOptions {
  /** Server origin; "" means same origin. Trailing slashes are trimmed. */
  baseUrl?: string;
  /** Bearer token provider (static or dynamic, sync or async). */
  getToken?: TokenGetter;
  /** Extra headers merged into every request. */
  headers?: Record<string, string>;
  /** Route prefix the server is mounted at (default "/api"). Set this to match a
   * server mounted at a different path, e.g. a Next.js route at app/db/[...slug]. */
  apiBase?: string;
}

export interface FindOpt {
  limit?: number;
  skip?: number;
  sort?: Record<string, 1 | -1>;
  projection?: Record<string, 0 | 1>;
}

export type WatchOp = "insert" | "update" | "replace" | "delete";

/** A change event delivered to a `watch` handler. For deletes `doc` is null. In an
 * owner-scoped collection you receive changes to your own documents only. */
export interface WatchEvent<T> {
  type: WatchOp;
  /** The document key. This is the canonical field on both engines. */
  key: string;
  /** Alias of `key`, the name v0.1 used. */
  id?: string;
  doc: T | null;
}

export type WatchHandler<T> = (event: WatchEvent<T>) => void;
export type Unsubscribe = () => void;

export interface WatchOptions {
  /** Abort the subscription externally (in addition to the returned unsub). */
  signal?: AbortSignal;
  /** Auto-reconnect on disconnect (default true). There is no replay: changes made while
   * disconnected are missed, so re-read what you show in onReconnect. Permanent failures
   * (400/401/403/404) stop the loop regardless. */
  reconnect?: boolean;
  /** Called each time the stream is live again after a gap. */
  onReconnect?: () => void;
  /** Reconnect backoff. Defaults: base 500ms, max 30s, with jitter. */
  backoff?: { baseMs?: number; maxMs?: number };
}

function sleep(ms: number, signal?: AbortSignal): Promise<void> {
  return new Promise((resolve) => {
    const t = setTimeout(resolve, ms);
    signal?.addEventListener("abort", () => {
      clearTimeout(t);
      resolve();
    }, { once: true });
  });
}

function norm(o: ClientOptions): Required<Omit<ClientOptions, "getToken">> & { getToken: TokenGetter } {
  return {
    baseUrl: (o.baseUrl ?? "").replace(/\/+$/, ""),
    getToken: o.getToken ?? (() => null),
    headers: o.headers ?? {},
    apiBase: (o.apiBase ?? "/api").replace(/\/+$/, ""),
  };
}

async function authHeaders(o: ReturnType<typeof norm>, json: boolean): Promise<Record<string, string>> {
  const h: Record<string, string> = { ...o.headers };
  if (json) h["Content-Type"] = "application/json";
  const t = await o.getToken();
  if (t) h["Authorization"] = t.startsWith("Bearer ") ? t : `Bearer ${t}`;
  return h;
}

async function parse(res: Response): Promise<unknown> {
  const ct = res.headers.get("content-type") || "";
  const body = ct.includes("application/json") ? await res.json() : await res.text();
  if (!res.ok) throw errorFromResponse(res.status, body);
  return body;
}

// Data commands live at /api/<cmd>/<coll>. The datasource is selected with the
// ?ds=<name> query parameter (never a path segment). The closed command
// vocabulary keeps this unambiguous against the function-API route /api/<name>.
function cmdPath(apiBase: string, cmd: string, coll: string): string {
  return `${apiBase}/${cmd}/${encodeURIComponent(coll)}`;
}

/** The typed surface of one Hash collection. Method names are Redis's; `get`/`set` are
 * aliases. */
export interface HashApi<C> {
  hget(key: string): Promise<Infer<C> | null>;
  /** Upsert, and return the key it was stored under — which only the server knows when
   * the key is "@uuid", "@nanoid" or "@uid". */
  hset(key: string, value: InferInput<C>): Promise<string>;
  hsetnx(key: string, value: InferInput<C>): Promise<boolean>;
  /** Delete records and return how many existed. All or none: in an owner-scoped
   * collection, one key that is not yours refuses the whole call. */
  hdel(...keys: string[]): Promise<number>;
  /** Alias of hdel. */
  del(...keys: string[]): Promise<number>;
  hexists(key: string): Promise<boolean>;
  hgetall(): Promise<Record<string, Infer<C>>>;
  hkeys(): Promise<string[]>;
  hvals(): Promise<Infer<C>[]>;
  hlen(): Promise<number>;
  /** Atomically add a whole number to a numeric field (dot path) and return the result. */
  hincrby(key: string, field: string, n: number): Promise<number>;
  /** Atomically add a floating-point amount to a numeric field. */
  hincrbyfloat(key: string, field: string, n: number): Promise<number>;
  /** Set many key→value pairs, all or none (up to 500). */
  hmset(entries: Record<string, InferInput<C>>): Promise<void>;
  /** Get many keys at once; result is aligned to the input order (null = miss). */
  hmget(keys: string[]): Promise<(Infer<C> | null)[]>;
  /** Random field keys (Redis HRANDFIELD). */
  hrandfield(count?: number): Promise<string[]>;
  /** Paginate keys+values by cursor (Redis HSCAN). The cursor is the server's
   * own opaque string; "0" starts a scan and is returned when it is complete. */
  hscan(cursor?: string, match?: string, count?: number): Promise<{ cursor: string; keys: string[]; values: Infer<C>[] }>;
  /** Paginate keys only (Redis HSCAN NOVALUES). Opaque string cursor; "0" = done. */
  hscannovalues(cursor?: string, match?: string, count?: number): Promise<{ cursor: string; keys: string[] }>;
  /** Count documents matching a filter (owner-scoped on the server). */
  count(filter?: Filter): Promise<number>;
  find(filter?: Filter, opt?: FindOpt): Promise<Infer<C>[]>;
  findone(filter?: Filter): Promise<Infer<C> | null>;
  /** Run a SELECT against this collection. The FROM clause must name it.
   * Read-only, Hash-only, and compiled to the same engine `find` uses — see
   * docs/05-sql.md for the supported grammar. */
  sql(statement: string): Promise<Infer<C>[]>;
  /** Run a SELECT COUNT(*) and return the number of matching rows. */
  sqlCount(statement: string): Promise<number>;
  /** Subscribe to live changes (server-side pub/sub channel). Owner-scoped on
   * the server. Returns an unsubscribe function. */
  watch(onEvent: WatchHandler<Infer<C>>, opts?: WatchOptions): Promise<Unsubscribe>;
  /** alias of hget */
  get(key: string): Promise<Infer<C> | null>;
  /** alias of hset */
  set(key: string, value: InferInput<C>): Promise<string>;
  /** Upsert a value, deriving the key from its `_id` field (doptime Save). */
  save(value: InferInput<C>): Promise<string>;
}

/** One value per key. */
export interface StringApi<E> {
  get(key: string): Promise<E | null>;
  /** ttl: expire after this many seconds. */
  set(key: string, value: E, opts?: { ttl?: number }): Promise<void>;
  /** Set many at once, atomically. */
  setAll(items: Record<string, E>): Promise<void>;
  /** Every entry whose key matches the glob. Walks the keys: for small collections. */
  all(match?: string): Promise<Record<string, E>>;
  /** Delete keys; returns how many existed. */
  del(...keys: string[]): Promise<number>;
}

/** One list per key. Pushes return the new length. */
export interface ListApi<E> {
  /** Insert at the head, in the order given: lpush(k, a, b) onto [c] is [a, b, c]. */
  lpush(key: string, ...items: E[]): Promise<number>;
  rpush(key: string, ...items: E[]): Promise<number>;
  lpop(key: string): Promise<E | null>;
  rpop(key: string): Promise<E | null>;
  lrange(key: string, start?: number, stop?: number): Promise<E[]>;
  llen(key: string): Promise<number>;
  lindex(key: string, index: number): Promise<E | null>;
  lset(key: string, index: number, item: E): Promise<void>;
  /** count > 0 from the head, < 0 from the tail, 0 all; returns how many went. */
  lrem(key: string, count: number, item: E): Promise<number>;
  ltrim(key: string, start: number, stop: number): Promise<void>;
  /** False when the pivot is not in the list. */
  linsertBefore(key: string, pivot: E, item: E): Promise<boolean>;
  linsertAfter(key: string, pivot: E, item: E): Promise<boolean>;
}

/** One set per key. */
export interface SetApi<E> {
  sadd(key: string, ...members: E[]): Promise<number>;
  srem(key: string, ...members: E[]): Promise<number>;
  smembers(key: string): Promise<E[]>;
  sismember(key: string, member: E): Promise<boolean>;
  scard(key: string): Promise<number>;
}

export interface ZMember { m: string; score: number }

/** One sorted set per key: members are strings, ordered by score. */
export interface ZSetApi {
  zadd(key: string, scores: Record<string, number>): Promise<number>;
  zrem(key: string, ...members: string[]): Promise<number>;
  zscore(key: string, member: string): Promise<number | null>;
  zcard(key: string): Promise<number>;
  zcount(key: string, min?: number, max?: number): Promise<number>;
  zincrby(key: string, member: string, by: number): Promise<number>;
  zrange(key: string, start?: number, stop?: number): Promise<ZMember[]>;
  zrevrange(key: string, start?: number, stop?: number): Promise<ZMember[]>;
  zrangebyscore(key: string, min?: number, max?: number): Promise<ZMember[]>;
  zrevrangebyscore(key: string, min?: number, max?: number): Promise<ZMember[]>;
  /** 0-based, lowest score first; null when absent. */
  zrank(key: string, member: string): Promise<number | null>;
  zrevrank(key: string, member: string): Promise<number | null>;
  zpopmin(key: string, count?: number): Promise<ZMember[]>;
  zpopmax(key: string, count?: number): Promise<ZMember[]>;
  zremrangebyrank(key: string, start: number, stop: number): Promise<number>;
  zremrangebyscore(key: string, min: number, max: number): Promise<number>;
}

/** The typed surface of a collection, by its kind. */
export type DbApi<C> =
  C extends Entries<"string", infer E> ? StringApi<E>
  : C extends Entries<"list", infer E> ? ListApi<E>
  : C extends Entries<"set", infer E> ? SetApi<E>
  : C extends Entries<"zset", any> ? ZSetApi
  : HashApi<C>;

export type Db<M extends Record<string, Collection<any>>> = { [K in keyof M]: DbApi<M[K]> };

interface Wire {
  url(cmd: string, qs?: string): string;
  q(params: Record<string, string | number>): string;
  getJSON(cmd: string, qs?: string): Promise<any>;
  postJSON(cmd: string, qs: string, body: unknown): Promise<any>;
}

/** How one collection is reached over HTTP. */
function wireOf(key: string, c: Collection<any>, o: ReturnType<typeof norm>): Wire {
  const coll = c.opts.name ?? key; // .named() renames the public API name + storage
  // Only when declared: without ?ds= the server uses the collection's own datasource.
  const dsq = c.opts.db ? `ds=${encodeURIComponent(c.opts.db)}` : "";
  const url = (cmd: string, qs = ""): string => {
    const full = [dsq, qs].filter(Boolean).join("&");
    return o.baseUrl + cmdPath(o.apiBase, cmd, coll) + (full ? `?${full}` : "");
  };
  return {
    url,
    q: (params) => new URLSearchParams(Object.entries(params).map(([k, v]) => [k, String(v)])).toString(),
    getJSON: async (cmd, qs = "") => parse(await fetch(url(cmd, qs), { method: "GET", headers: await authHeaders(o, false) })),
    postJSON: async (cmd, qs, body) => parse(await fetch(url(cmd, qs), {
      method: "POST", headers: await authHeaders(o, true), body: JSON.stringify(body ?? {}),
    })),
  };
}

/** Turn "not found" into null: absence is an answer, not a failure. */
async function orNull<T>(p: Promise<T>): Promise<T | null> {
  try { return await p; } catch (e: any) {
    if (e?.status === 404 && e?.code === "not_found" && !/not registered|needs a .* collection/.test(e.message)) return null;
    throw e;
  }
}

const inf = (n: number): string => (n === Infinity ? "+inf" : n === -Infinity ? "-inf" : String(n));

function makeEntriesApi(key: string, c: Collection<any>, o: ReturnType<typeof norm>): unknown {
  const { q, getJSON, postJSON } = wireOf(key, c, o);
  const rules = c.opts.item?.rules;
  const rev = (v: any): any => (rules ? reviveDates(rules, v) : v); // JSON has no dates
  const fs = (keys: string[]): string => keys.map((k) => `f=${encodeURIComponent(k)}`).join("&");
  const span = (min: number, max: number) => ({ min: inf(min), max: inf(max) });
  switch (c.opts.kind) {
    case "string": return {
      get: async (k) => rev(await orNull(getJSON("strget", q({ f: k })))),
      set: async (k, v, x) => { await postJSON("strset", q({ f: k, ...(x?.ttl ? { expiration: x.ttl } : {}) }), { v }); },
      setAll: async (items) => { await postJSON("strsetall", "", items); },
      all: async (match) => Object.fromEntries(Object.entries(await getJSON("strgetall", match ? q({ match }) : "")).map(([k, v]) => [k, rev(v)])),
      del: async (...keys) => (keys.length ? (await postJSON("strdel", fs(keys), {})).deleted : 0),
    } satisfies StringApi<any>;
    case "list": return {
      lpush: async (k, ...items) => (await postJSON("lpush", q({ f: k }), { items })).len,
      rpush: async (k, ...items) => (await postJSON("rpush", q({ f: k }), { items })).len,
      lpop: async (k) => rev(await orNull(postJSON("lpop", q({ f: k }), {}))),
      rpop: async (k) => rev(await orNull(postJSON("rpop", q({ f: k }), {}))),
      lrange: async (k, start = 0, stop = -1) => (await getJSON("lrange", q({ f: k, start, stop }))).map(rev),
      llen: async (k) => (await getJSON("llen", q({ f: k }))).len,
      lindex: async (k, index) => rev(await getJSON("lindex", q({ f: k, index }))),
      lset: async (k, index, item) => { await postJSON("lset", q({ f: k, index }), { item }); },
      lrem: async (k, count, item) => (await postJSON("lrem", q({ f: k, count }), { item })).removed,
      ltrim: async (k, start, stop) => { await postJSON("ltrim", q({ f: k, start, stop }), {}); },
      linsertBefore: async (k, pivot, item) => (await postJSON("linsertbefore", q({ f: k }), { pivot, item })).inserted,
      linsertAfter: async (k, pivot, item) => (await postJSON("linsertafter", q({ f: k }), { pivot, item })).inserted,
    } satisfies ListApi<any>;
    case "set": return {
      sadd: async (k, ...members) => (await postJSON("sadd", q({ f: k }), { members })).added,
      srem: async (k, ...members) => (await postJSON("srem", q({ f: k }), { members })).removed,
      smembers: async (k) => (await getJSON("smembers", q({ f: k }))).map(rev),
      sismember: async (k, member) => (await postJSON("sismember", q({ f: k }), { member })).member,
      scard: async (k) => (await getJSON("scard", q({ f: k }))).card,
    } satisfies SetApi<any>;
  }
  const rank = async (cmd: string, k: string, member: string): Promise<number | null> => {
    const { rank: n } = await getJSON(cmd, q({ f: k, member }));
    return n < 0 ? null : n;
  };
  return {
    zadd: (k, scores) => postJSON("zadd", q({ f: k }), scores),
    zrem: (k, ...members) => postJSON("zrem", q({ f: k }), { members }),
    zscore: (k, member) => orNull(getJSON("zscore", q({ f: k, member }))),
    zcard: async (k) => (await getJSON("zcard", q({ f: k }))).card,
    zcount: async (k, min = -Infinity, max = Infinity) => (await getJSON("zcount", q({ f: k, ...span(min, max) }))).count,
    zincrby: (k, member, n) => postJSON("zincrby", q({ f: k, member, n }), {}),
    zrange: (k, start = 0, stop = -1) => getJSON("zrange", q({ f: k, start, stop, withscores: 1 })),
    zrevrange: (k, start = 0, stop = -1) => getJSON("zrevrange", q({ f: k, start, stop, withscores: 1 })),
    zrangebyscore: (k, min = -Infinity, max = Infinity) => getJSON("zrangebyscore", q({ f: k, ...span(min, max), withscores: 1 })),
    zrevrangebyscore: (k, min = -Infinity, max = Infinity) => getJSON("zrevrangebyscore", q({ f: k, ...span(min, max), withscores: 1 })),
    zrank: (k, member) => rank("zrank", k, member),
    zrevrank: (k, member) => rank("zrevrank", k, member),
    zpopmin: (k, count = 1) => postJSON("zpopmin", q({ f: k, count }), {}),
    zpopmax: (k, count = 1) => postJSON("zpopmax", q({ f: k, count }), {}),
    zremrangebyrank: (k, start, stop) => postJSON("zremrangebyrank", q({ f: k, start, stop }), {}),
    zremrangebyscore: (k, min, max) => postJSON("zremrangebyscore", q({ f: k, ...span(min, max) }), {}),
  } satisfies ZSetApi;
}

function makeHashApi<C extends Collection<any>>(key: string, c: C, o: ReturnType<typeof norm>): HashApi<C> {
  const { url, q, getJSON, postJSON } = wireOf(key, c, o);
  // JSON has no dates; the schema says which strings are, so f.date() fields really are
  // the Date objects their type promises.
  const doc = (v: any): any => (v && typeof v === "object" ? reviveShape(c.shape, v) : v);
  const fs = (keys: string[]): string => keys.map((k) => `f=${encodeURIComponent(k)}`).join("&");

  const hget: HashApi<C>["hget"] = async (k) => doc(await orNull(getJSON("hget", q({ f: k }))));
  const hset: HashApi<C>["hset"] = async (k, value) => (await postJSON("hset", q({ f: k }), value))?.key ?? k;
  const hdel = async (...keys: string[]): Promise<number> => (keys.length ? (await postJSON("hdel", fs(keys), {}))?.deleted ?? 0 : 0);
  const page = async (cmd: string, cursor = "0", match?: string, count?: number): Promise<any> =>
    getJSON(cmd, q({ cursor, ...(match ? { match } : {}), ...(count ? { count } : {}) }));

  return {
    hget,
    hset,
    get: hget,
    set: hset,
    hsetnx: async (k, value) => !!(await postJSON("hsetnx", q({ f: k }), value))?.inserted,
    hdel,
    del: async (...keys) => (keys.length ? (await postJSON("del", fs(keys), {}))?.deleted ?? 0 : 0),
    save: async (value) => {
      const k = (value as Record<string, unknown>)._id;
      if (k === undefined || k === null) throw new Error("save: value has no _id");
      return hset(String(k), value);
    },
    hexists: async (k) => !!(await getJSON("hexists", q({ f: k })))?.exists,
    hgetall: async () => Object.fromEntries(Object.entries(await getJSON("hgetall")).map(([k, v]) => [k, doc(v)])) as any,
    hkeys: () => getJSON("hkeys"),
    hvals: async () => (await getJSON("hvals")).map(doc),
    hlen: async () => (await getJSON("hlen"))?.len ?? 0,
    hincrby: async (k, field, n) => (await postJSON("hincrby", q({ f: k, field, n }), {}))?.value,
    hincrbyfloat: async (k, field, n) => (await postJSON("hincrbyfloat", q({ f: k, field, n }), {}))?.value,
    hmset: async (entries) => { await postJSON("hmset", "", entries); },
    hmget: async (keys) => (keys.length ? (await getJSON("hmget", fs(keys))).map(doc) : []),
    hrandfield: (count) => getJSON("hrandfield", count ? q({ count }) : ""),
    hscan: async (cursor, match, count) => {
      const r = await page("hscan", cursor, match, count);
      return { ...r, values: r.values.map(doc) };
    },
    hscannovalues: (cursor, match, count) => page("hscannovalues", cursor, match, count),
    count: async (filter = {}) => {
      sanitizeFilter(filter);
      return (await postJSON("count", "", filter))?.count ?? 0;
    },
    find: async (filter = {}, opt = {}) => {
      sanitizeFilter(filter); // fail fast before the round-trip
      const params: Record<string, string | number> = {};
      if (opt.limit != null) params.limit = opt.limit;
      if (opt.skip != null) params.skip = opt.skip;
      if (opt.sort) params.s = JSON.stringify(opt.sort);
      if (opt.projection) params.p = JSON.stringify(opt.projection);
      return (await postJSON("find", q(params), filter)).map(doc);
    },
    sql: async (statement) => (await postJSON("sql", "", { sql: statement })).map(doc),
    sqlCount: async (statement) => (await postJSON("sql", "", { sql: statement })).count ?? 0,
    findone: async (filter = {}) => {
      sanitizeFilter(filter);
      return doc(await orNull(postJSON("findone", "", filter)));
    },
    watch: async (onEvent, opts) => {
      const ctrl = new AbortController();
      if (opts?.signal?.aborted) return () => {};
      opts?.signal?.addEventListener("abort", () => ctrl.abort(), { once: true });
      const reconnect = opts?.reconnect !== false;
      const baseMs = opts?.backoff?.baseMs ?? 500;
      const maxMs = opts?.backoff?.maxMs ?? 30000;

      let lastId: string | null = null;
      let firstResolve: (() => void) | null = null;
      let firstReject: ((e: unknown) => void) | null = null;
      const first = new Promise<void>((res, rej) => {
        firstResolve = res;
        firstReject = rej;
      });
      const settleOpen = () => {
        firstResolve?.();
        firstResolve = null;
        firstReject = null;
      };
      const failOpen = (e: unknown) => {
        firstReject?.(e);
        firstResolve = null;
        firstReject = null;
      };

      const handleFrame = (frame: string): void => {
        let event = "message";
        let data = "";
        for (const line of frame.split("\n")) {
          if (line.startsWith("id:")) lastId = line.slice(3).trim();
          else if (line.startsWith("event:")) event = line.slice(6).trim();
          else if (line.startsWith("data:")) data += line.slice(5).trim();
        }
        if (event === "error") {
          lastId = null; // resume token rejected by the server → reconnect fresh
          return;
        }
        if (!data) return;
        let ev: WatchEvent<Infer<C>>;
        try { ev = JSON.parse(data); } catch { return; /* malformed frame */ }
        // A handler that throws is a bug in the application: report it as one, instead of
        // swallowing it here, but do not let it end the stream.
        try { onEvent({ ...ev, doc: doc(ev.doc) }); } catch (e) { queueMicrotask(() => { throw e; }); }
      };

      let attempt = 0, wasLive = false;
      void (async () => {
        while (!ctrl.signal.aborted) {
          let connected = false;
          try {
            const headers = await authHeaders(o, false);
            if (lastId) headers["Last-Event-ID"] = lastId;
            const res = await fetch(url("watch"), { method: "GET", headers, signal: ctrl.signal });
            if ([400, 401, 403, 404].includes(res.status)) {
              const ct = res.headers.get("content-type") || "";
              failOpen(errorFromResponse(res.status, ct.includes("json") ? await res.json() : await res.text()));
              return; // permanent
            }
            if (!res.ok || !res.body) throw new Error(`watch failed: ${res.status}`);
            connected = true;
            attempt = 0;
            settleOpen();
            if (wasLive) opts?.onReconnect?.();
            wasLive = true;
            const reader = res.body.getReader();
            const dec = new TextDecoder();
            let buf = "";
            for (;;) {
              const { done, value } = await reader.read();
              if (done) break;
              buf += dec.decode(value, { stream: true });
              let i: number;
              while ((i = buf.indexOf("\n\n")) >= 0) {
                handleFrame(buf.slice(0, i));
                buf = buf.slice(i + 2);
              }
            }
          } catch {
            /* network error or aborted */
          }
          if (ctrl.signal.aborted || !reconnect) break;
          attempt = connected ? 1 : attempt + 1;
          const delay = Math.min(maxMs, baseMs * 2 ** Math.min(attempt, 6)) + Math.random() * 200;
          await sleep(delay, ctrl.signal);
        }
        // if we never connected and aren't retrying, unblock the awaiter
        settleOpen();
      })();

      await first;
      return () => ctrl.abort();
    },
  };
}

/** Build a typed db client from the one schema map. The map keys are the
 * collection names; nothing is generated or redefined. */
export function clientDb<M extends Record<string, Collection<any>>>(schema: M, options: ClientOptions = {}): Db<M> {
  const o = norm(options);
  const out = {} as Db<M>;
  for (const key of Object.keys(schema) as (keyof M & string)[]) {
    const c = schema[key];
    (out as any)[key] = (c.opts.kind ?? "hash") === "hash" ? makeHashApi(key, c, o) : makeEntriesApi(key, c, o);
  }
  return out;
}

// ----------------------------------------------------------------------------
// Typed API caller (tRPC-style) — uses the server's `api` type, no codegen
// ----------------------------------------------------------------------------

type In<E> = E extends Endpoint<infer I, any> ? I : never;
type Out<E> = E extends Endpoint<any, infer O> ? O : never;

export type ApiClient<A extends ApiMap> = <K extends keyof A & string>(name: K, input: In<A[K]>) => Promise<Out<A[K]>>;

/** Build a typed caller for a server's api object: `apiClient<typeof api>({...})`.
 * Import the api type with `import type` so handler code is never bundled. */
export function apiClient<A extends ApiMap>(options: ClientOptions = {}): ApiClient<A> {
  const o = norm(options);
  return async (name, input) => {
    const res = await fetch(o.baseUrl + `${o.apiBase}/${encodeURIComponent(name)}`, {
      method: "POST",
      headers: await authHeaders(o, true),
      body: JSON.stringify(input ?? {}),
    });
    return (await parse(res)) as any;
  };
}
