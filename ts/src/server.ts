// server.ts — the TypeScript server. Two surfaces, as in Go:
//
//   - serverDb(schema, backend)  trusted, typed access for handlers and server code.
//   - serve(cfg)                 HTTP, enforcing the JWT, @-binding, owner scope and
//                                permissions; also behind createNextHandler.
//
// Storage is kvrocks.ts (documents) and entries.ts (String/List/Set/ZSet), the command
// vocabulary is commands.ts, and the wire behaviour is compared with the Go engine
// request by request in ../../httpserve/conformance*_test.go.

import { createHmac, timingSafeEqual, createVerify, createPublicKey } from "node:crypto";
import { createServer, type IncomingMessage, type ServerResponse, type Server } from "node:http";

import { KvBackend, type KvConn, type Query, type Scope } from "./kvrocks.js";
import { toJSON } from "./codec.js";
import { COMMAND, type Command } from "./commands.js";
import { entryOps, ListOps, serverEntries, SetOps, StringOps, ZSetOps } from "./entries.js";
import { nameProblem } from "./layout.js";
import { regexFor, sortKeysFromMap } from "./query.js";
import { parseSql, checkTable } from "./sql.js";
import { numberProblem, prepareWrite, specOf, type Collection, type CollectionSpec, type Entries } from "./schema.js";
import { sanitizeFilter, type Filter } from "./sanitize.js";
import { loadConfig, portFromAddr } from "./config.js";
import { identity, resolveKey } from "./tags.js";
import { runEndpoint, type ApiMap, type ApiContext } from "./api.js";
import {
  DopdbError, ForbiddenError, MethodNotAllowedError, NotFoundError, PayloadTooLargeError, UnauthorizedError, ValidationError,
} from "./errors.js";
import type { DbApi, HashApi, WatchEvent } from "./client.js";
import { Permissions } from "./permission.js";

export { Permissions } from "./permission.js";
export { KvBackend, LayoutError, type KvConn } from "./kvrocks.js";
export { defineApi } from "./api.js";
export {
  loadConfig,
  defaultSource,
  source,
  portFromAddr,
  type Config,
  type HttpConfig,
  type KvrocksSource,
} from "./config.js";

type Doc = Record<string, unknown>;
type Claims = Record<string, unknown>;

// ----------------------------------------------------------------------------
// JWT (HS256) — no dependency
// ----------------------------------------------------------------------------

function b64url(s: string): Buffer {
  return Buffer.from(s.replace(/-/g, "+").replace(/_/g, "/"), "base64");
}

/** Exported for tests only: the JWT verifier is a security boundary and needs
 * direct unit coverage, not just end-to-end coverage through a live server. */
export function _verifyJWTForTests(token: string, secret: string): Record<string, unknown> {
  return verifyJWT(token, secret);
}

/** Which algorithm this deployment accepts, decided ONCE from the configured
 * secret and cached. */
const keyKindCache = new Map<string, { rsa: ReturnType<typeof createPublicKey> | null }>();

function classifySecret(secret: string): { rsa: ReturnType<typeof createPublicKey> | null } {
  const hit = keyKindCache.get(secret);
  if (hit) return hit;
  let kind: { rsa: ReturnType<typeof createPublicKey> | null } = { rsa: null };
  try {
    const k = createPublicKey(secret);
    kind = { rsa: k };
  } catch {
    kind = { rsa: null };
  }
  keyKindCache.set(secret, kind);
  return kind;
}

/** Verify a compact JWS.
 *
 * THE ALGORITHM IS PINNED BY THE CONFIGURED SECRET, not by the token header.
 * Reading `alg` from the token is the classic confusion attack: an RS256
 * deployment's key is a PUBLIC key — published in JWKS, often shipped to the
 * frontend — so an attacker who takes that PEM text and uses it as an HMAC
 * secret can mint {"alg":"HS256"} tokens carrying any claims, including the
 * `uid` that owner-scoping trusts. A header-driven verifier accepts them, which
 * is a complete authentication and row-isolation bypass from public material.
 * The header only gets to AGREE with the configured key kind.
 *
 * Every parse failure in here becomes a 401. Letting a JSON.parse throw would
 * surface a malformed token as a 500 — a client error reported as a server
 * fault, and a divergence from the Go engine. */
function verifyJWT(token: string, secret: string): Claims {
  const parts = token.split(".");
  if (parts.length !== 3) throw new UnauthorizedError("malformed token");
  const [h, p, sig] = parts;

  let header: { alg?: string };
  let signature: Buffer;
  try {
    header = JSON.parse(b64url(h).toString("utf8")) as { alg?: string };
    signature = b64url(sig);
  } catch {
    throw new UnauthorizedError("malformed token");
  }
  const signed = `${h}.${p}`;

  const alg = (header.alg ?? "").toLowerCase();
  if (alg === "none" || alg === "") throw new UnauthorizedError("unsupported JWT alg");

  const kind = classifySecret(secret);
  if (kind.rsa) {
    if (header.alg !== "RS256") throw new UnauthorizedError("token alg does not match the configured key");
    const ok = createVerify("RSA-SHA256").update(signed).verify(kind.rsa, signature);
    if (!ok) throw new UnauthorizedError("bad signature");
  } else {
    if (header.alg !== "HS256") throw new UnauthorizedError("token alg does not match the configured key");
    const expected = createHmac("sha256", secret).update(signed).digest();
    if (expected.length !== signature.length || !timingSafeEqual(expected, signature)) {
      throw new UnauthorizedError("bad signature");
    }
  }

  let claims: Claims;
  try {
    claims = JSON.parse(b64url(p).toString("utf8")) as Claims;
  } catch {
    throw new UnauthorizedError("malformed token");
  }
  if (!claims || typeof claims !== "object" || Array.isArray(claims)) {
    throw new UnauthorizedError("malformed token");
  }

  // exp accepts number or numeric string (Go does too). Present-but-unreadable
  // is a malformed token, not an unlimited one; exp<=now is expired. Both used
  // to fail open on one engine or the other.
  const rawExp = claims["exp"];
  if (rawExp !== undefined) {
    const exp = typeof rawExp === "number" ? rawExp : typeof rawExp === "string" ? Number(rawExp) : NaN;
    if (!Number.isFinite(exp)) throw new UnauthorizedError("malformed token");
    if (Date.now() / 1000 >= exp) throw new UnauthorizedError("token expired");
  }
  return claims;
}

// ----------------------------------------------------------------------------
// One request's arguments. Anything that does not parse is an error, never a default:
// ?index=abc must not mean index 0.
// ----------------------------------------------------------------------------

const DEFAULT_LIMIT = 100; // find and sql without a limit
const MAX_LIMIT = 1000; // the most they, hscan and hrandfield return
const MAX_BODY = 1 << 20; // request-body ceiling (413 above it)

const bad = (m: string): ValidationError => new ValidationError([], m);
const isObj = (v: unknown): v is Doc => v !== null && typeof v === "object" && !Array.isArray(v);
const clamp = (n: number, lo: number, hi: number): number => Math.min(Math.max(n, lo), hi);

class Args {
  constructor(
    readonly cmd: string,
    readonly keys: string[],
    private readonly query: URLSearchParams,
    readonly body: string,
  ) {}
  get key(): string { return this.keys[0]; }
  str(name: string): string { return this.query.get(name) ?? ""; }
  has(name: string): boolean { return this.query.has(name); }
  int(name: string, def: number): number {
    const s = this.str(name);
    if (s === "") return def;
    const n = /^[+-]?\d+$/.test(s) ? Number(s) : NaN;
    if (!Number.isSafeInteger(n)) throw bad(`?${name}= must be an integer, got ${JSON.stringify(s)}`);
    return n;
  }
  float(name: string, def: number): number {
    const s = this.str(name);
    if (s === "") return def;
    const m = /^([+-]?)inf(inity)?$/i.exec(s);
    if (m) return m[1] === "-" ? -Infinity : Infinity;
    const n = /^[+-]?(\d+\.?\d*|\.\d+)(e[+-]?\d+)?$/i.test(s) ? Number(s) : NaN;
    if (Number.isNaN(n)) throw bad(`?${name}= must be a number, got ${JSON.stringify(s)}`);
    return n;
  }
  span(): [number, number] { return [this.int("start", 0), this.int("stop", -1)]; }
  scores(): [number, number] { return [this.float("min", -Infinity), this.float("max", Infinity)]; }
  /** The body as an object. null, a list or nothing is an error, never {}: "nothing" must
   * not overwrite a stored document. */
  object(src = this.body): Doc {
    let v: unknown;
    try { v = JSON.parse(src); } catch { throw bad("invalid JSON body"); }
    if (!isObj(v)) throw bad("the body must be a JSON object");
    return v;
  }
  /** One required, non-null member of the body. */
  member(name: string): unknown {
    const o = this.object();
    const v = Object.hasOwn(o, name) ? o[name] : null;
    if (v === null) throw bad(`${this.cmd} body needs {"${name}":<value>}`);
    return v;
  }
  list(name: string): unknown[] {
    const v = this.member(name);
    if (!Array.isArray(v)) throw bad(`${this.cmd} body needs {"${name}":[...]}`);
    return v;
  }
  filter(): Filter {
    const src = this.str("q") || this.body;
    return src.trim() === "" ? {} : safeFilter(this.object(src));
  }
  /** ?s= or ?p=: an object of field -> number or boolean. */
  shape(name: string): Doc | undefined {
    const src = this.str(name);
    if (src === "") return undefined;
    let o: Doc;
    try { o = this.object(src); } catch { throw bad(`invalid ?${name}=: expected a JSON object`); }
    for (const [k, v] of Object.entries(o)) {
      if (k === "" || k.includes("$")) throw bad(`invalid ?${name}= field "${k}"`);
      if (typeof v !== "number" && typeof v !== "boolean") throw bad(`invalid ?${name}= value for "${k}" (expected a number or a boolean)`);
    }
    return o;
  }
  statement(): string {
    if (this.str("q")) return this.str("q");
    try {
      const w: unknown = JSON.parse(this.body);
      if (isObj(w) && typeof w.sql === "string" && w.sql) return w.sql;
    } catch { /* the bare statement */ }
    return this.body;
  }
}

/** Sanitize a filter, including its patterns. */
const safeFilter = (f: Filter | undefined): Filter => sanitizeFilter(f, (p) =>
  regexFor(p, "") ? null : `$regex ${JSON.stringify(p)} is not a valid pattern (RE2 syntax: no lookaround, no backreferences)`);

/** Parse a SELECT against one collection into the query `find` runs. */
function parseSelect(sql: string, name: string): { count: boolean; filter: Filter; q: Query } {
  const p = parseSql(sql);
  checkTable(p, name); // a statement must not reach a collection the caller was not granted
  return { count: p.count, filter: safeFilter(p.filter), q: { sort: p.sortKeys, skip: p.offset, limit: p.limit, projection: p.projection } };
}

const paged = (q: Query): Query => ({ ...q, limit: q.limit && q.limit > 0 ? Math.min(q.limit, MAX_LIMIT) : DEFAULT_LIMIT });
const stripId = (d: Doc): Doc => { const { _id, ...rest } = d; void _id; return rest; };

// ----------------------------------------------------------------------------
// Command execution, one function per kind. By now the caller is authenticated, permitted
// and scoped, the kind matches and the keys are there (resolve, below).
// ----------------------------------------------------------------------------

interface Target { coll: Collection<any>; name: string; b: KvBackend; scope: Scope; ctx: Doc }

async function execHash(t: Target, a: Args): Promise<unknown> {
  const { b, name, scope } = t;
  // @-keys come only from the verified context, and the id only from the key.
  const prepare = (key: string, v: unknown): Doc => {
    if (!isObj(v)) throw bad(`the value of "${key}" must be an object`);
    const clean = Object.fromEntries(Object.entries(v).filter(([k]) => !k.startsWith("@") && k !== "_id"));
    return stripId(prepareWrite(t.coll, clean, { ctx: { ...t.ctx, field: key } }));
  };
  switch (a.cmd) {
    case "HGET": {
      const d = await b.get(name, a.key, scope);
      if (!d) throw new NotFoundError("dopdb: document not found");
      return d;
    }
    case "HSET":
      await b.put(name, { [a.key]: prepare(a.key, a.object()) }, scope);
      return { ok: true, key: a.key }; // with ?f=@uuid only the server knows the key
    case "HSETNX":
      return { inserted: await b.putIfAbsent(name, a.key, prepare(a.key, a.object())), key: a.key };
    case "HMSET": {
      const docs: Record<string, Doc> = {};
      const items = Object.entries(a.object());
      if (items.length === 0) throw bad("HMSET requires a body {id:{...}}");
      for (const [k, v] of items) {
        if (k === "") throw bad("HMSET: empty key");
        docs[k] = prepare(k, v);
      }
      await b.put(name, docs, scope);
      return { ok: true };
    }
    case "HMGET":
      return Promise.all((await b.getMany(name, a.keys)).map((raw, i) => b.view(a.keys[i], raw, scope)));
    case "HDEL": case "DEL": return { ok: true, deleted: await b.del(name, a.keys, scope) };
    case "HEXISTS": return { exists: (await b.get(name, a.key, scope)) !== null };
    case "HGETALL": return b.all(name, scope);
    case "HVALS": return b.find(name, {}, {}, scope);
    case "HKEYS": return b.ids(name, scope);
    case "HLEN": return { len: await b.count(name, scope) };
    case "HRANDFIELD": return b.sample(name, clamp(a.int("count", 1), 1, MAX_LIMIT), scope);
    case "HSCAN": case "HSCANNOVALUES": {
      const r = await b.scan(name, a.str("match"), a.str("cursor") || "0", clamp(a.int("count", 10), 1, MAX_LIMIT), scope);
      return a.cmd === "HSCAN" ? { cursor: r.cursor, keys: r.ids, values: r.docs } : { cursor: r.cursor, keys: r.ids };
    }
    case "HINCRBY": case "HINCRBYFLOAT": {
      if (!a.str("field") || !a.has("n")) throw bad(`${a.cmd} requires ?field= and ?n=`);
      const n = a.cmd === "HINCRBY" ? a.int("n", 0) : a.float("n", 0);
      if (!Number.isFinite(n)) throw bad("?n= must be a finite number");
      return { ok: true, value: await b.incr(name, a.key, a.str("field"), n, scope, (v) => numberProblem(t.coll.shape, a.str("field"), v)) };
    }
    case "FIND": {
      const sort = a.shape("s");
      return b.find(name, a.filter(), paged({
        sort: sort && sortKeysFromMap(sort), skip: a.int("skip", 0), limit: a.int("limit", 0), projection: a.shape("p"),
      }), scope);
    }
    case "FINDONE": {
      const [d] = await b.find(name, a.filter(), { limit: 1 }, scope);
      if (!d) throw new NotFoundError("dopdb: document not found");
      return d;
    }
    case "COUNT": return { count: await b.countFilter(name, a.filter(), scope) };
    case "SQL": {
      const s = parseSelect(a.statement(), name);
      return s.count ? { count: await b.countFilter(name, s.filter, scope) } : b.find(name, s.filter, paged(s.q), scope);
    }
  }
  throw bad(`${a.cmd} is not served by this collection`);
}

async function execEntries(t: Target, a: Args): Promise<unknown> {
  const ops = entryOps(t.b, t.coll, t.name, t.scope?.owner);
  const k = a.key;
  const found = <T>(v: T | null): T => { if (v === null) throw new NotFoundError("dopdb: document not found"); return v; };
  if (ops instanceof StringOps) switch (a.cmd) {
    case "STRGET": return found(await ops.get(k));
    case "STRSET": {
      const ttl = a.int("expiration", 0);
      if (ttl < 0 || ttl > 9223372036) throw bad("?expiration= is out of range");
      await ops.set(k, a.member("v"), { ttl });
      return { ok: true };
    }
    case "STRSETALL": await ops.setAll(a.object()); return { ok: true };
    case "STRGETALL": return ops.all(a.str("match"));
    case "STRDEL": return { ok: true, deleted: await ops.del(...a.keys) };
  }
  if (ops instanceof ListOps) switch (a.cmd) {
    case "LPUSH": return { ok: true, len: await ops.lpush(k, ...a.list("items")) };
    case "RPUSH": return { ok: true, len: await ops.rpush(k, ...a.list("items")) };
    case "LPOP": return found(await ops.lpop(k));
    case "RPOP": return found(await ops.rpop(k));
    case "LRANGE": return ops.lrange(k, ...a.span());
    case "LTRIM": await ops.ltrim(k, ...a.span()); return { ok: true };
    case "LLEN": return { len: await ops.llen(k) };
    case "LINDEX": return ops.lindex(k, a.int("index", 0));
    case "LSET": await ops.lset(k, a.int("index", 0), a.member("item")); return { ok: true };
    case "LREM": return { ok: true, removed: await ops.lrem(k, a.int("count", 0), a.member("item")) };
    case "LINSERTBEFORE": return { ok: true, inserted: await ops.linsertBefore(k, a.member("pivot"), a.member("item")) };
    case "LINSERTAFTER": return { ok: true, inserted: await ops.linsertAfter(k, a.member("pivot"), a.member("item")) };
  }
  if (ops instanceof SetOps) switch (a.cmd) {
    case "SADD": return { ok: true, added: await ops.sadd(k, ...a.list("members")) };
    case "SREM": return { ok: true, removed: await ops.srem(k, ...a.list("members")) };
    case "SMEMBERS": return ops.smembers(k);
    // ?member= can only spell a string; {"member": 7} in a POST body can ask about any value
    case "SISMEMBER": return { member: await ops.sismember(k, a.body.trim() ? a.member("member") : a.str("member")) };
    case "SCARD": return { card: await ops.scard(k) };
  }
  if (ops instanceof ZSetOps) {
    const m = a.str("member");
    if (/^(ZSCORE|ZINCRBY|ZRANK|ZREVRANK)$/.test(a.cmd) && !a.has("member")) throw bad(`${a.cmd} requires ?member=`);
    const ws = a.str("withscores"), scored = ws === "1" || ws === "true";
    const ranged = (r: { m: string; score: number }[]): unknown => (scored ? r : r.map((x) => x.m));
    switch (a.cmd) {
      case "ZADD": {
        const o = a.object();
        for (const [x, s] of Object.entries(o)) {
          if (typeof s !== "number") throw bad(`ZADD body needs {"member":score,...}; the score of "${x}" is not a number`);
        }
        return ops.zadd(k, o as Record<string, number>);
      }
      case "ZREM": {
        const ms = a.list("members");
        if (!ms.every((x) => typeof x === "string")) throw bad("ZREM members must be strings");
        return ops.zrem(k, ...(ms as string[]));
      }
      case "ZSCORE": return found(await ops.zscore(k, m));
      case "ZCARD": return { card: await ops.zcard(k) };
      case "ZINCRBY": {
        const n = a.float("n", NaN);
        if (!Number.isFinite(n)) throw bad("ZINCRBY requires ?n=<number>");
        return ops.zincrby(k, m, n);
      }
      case "ZRANK": return { rank: (await ops.zrank(k, m)) ?? -1 };
      case "ZREVRANK": return { rank: (await ops.zrevrank(k, m)) ?? -1 };
      case "ZPOPMIN": return ops.zpopmin(k, a.int("count", 1));
      case "ZPOPMAX": return ops.zpopmax(k, a.int("count", 1));
      case "ZRANGE": return ranged(await ops.zrange(k, ...a.span()));
      case "ZREVRANGE": return ranged(await ops.zrevrange(k, ...a.span()));
      case "ZREMRANGEBYRANK": return ops.zremrangebyrank(k, ...a.span());
      case "ZCOUNT": return { count: await ops.zcount(k, ...a.scores()) };
      case "ZRANGEBYSCORE": return ranged(await ops.zrangebyscore(k, ...a.scores()));
      case "ZREVRANGEBYSCORE": return ranged(await ops.zrevrangebyscore(k, ...a.scores()));
      case "ZREMRANGEBYSCORE": return ops.zremrangebyscore(k, ...a.scores());
    }
  }
  throw bad(`${a.cmd} is not served by this collection`);
}

// ----------------------------------------------------------------------------
// serverDb — trusted, typed access: no JWT, no scope, no limits.
// ----------------------------------------------------------------------------

/** Server code also gets as(owner) on entry collections: one user's private keys, as that
 * user sees them over HTTP. */
export type ServerApi<C> = C extends Entries<any, any> ? DbApi<C> & { as(owner: string | number): DbApi<C> } : DbApi<C>;
export type ServerDb<M extends Record<string, Collection<any>>> = { [K in keyof M]: ServerApi<M[K]> };

function hashApi(coll: Collection<any>, name: string, back: () => KvBackend): HashApi<any> {
  const w = (key: string, v: unknown): Doc => stripId(prepareWrite(coll, v as Doc, { trusted: true, ctx: { field: key } }));
  const hget = (key: string): Promise<any> => back().get(name, key, null);
  const hset = async (key: string, value: unknown): Promise<string> => {
    await back().put(name, { [key]: w(key, value) }, null);
    return key;
  };
  const hdel = (...keys: string[]): Promise<number> => back().del(name, keys, null);
  const page = (cursor = "0", match = "*", count = 10) => back().scan(name, match, cursor, Math.max(count, 1), null);
  return {
    hget, hset, get: hget, set: hset, hdel, del: hdel,
    hsetnx: (key, value) => back().putIfAbsent(name, key, w(key, value)),
    save: (value) => {
      const id = (value as Doc)._id;
      if (id === undefined || id === null) throw new Error("save: value has no _id");
      return hset(String(id), value);
    },
    hexists: async (key) => (await hget(key)) !== null,
    hgetall: () => back().all(name, null) as any,
    hkeys: () => back().ids(name, null),
    hvals: () => back().find(name, {}, {}, null) as any,
    hlen: () => back().count(name, null),
    hincrby: async (key, field, n) => {
      if (!Number.isSafeInteger(n)) throw bad("hincrby needs an integer; use hincrbyfloat");
      return Number(await back().incr(name, key, field, n, null, (v) => numberProblem(coll.shape, field, v)));
    },
    hincrbyfloat: async (key, field, n) => Number(await back().incr(name, key, field, n, null, (v) => numberProblem(coll.shape, field, v))),
    hmset: (entries) => back().put(name, Object.fromEntries(Object.entries(entries).map(([k, v]) => [k, w(k, v)])), null),
    hmget: async (keys) => (await back().getMany(name, keys)).map((raw, i) => back().view(keys[i], raw, null)) as any,
    hrandfield: (count = 1) => back().sample(name, Math.max(count, 1), null),
    hscan: async (...x) => { const r = await page(...x); return { cursor: r.cursor, keys: r.ids, values: r.docs as any }; },
    hscannovalues: async (...x) => { const r = await page(...x); return { cursor: r.cursor, keys: r.ids }; },
    count: async (filter) => back().countFilter(name, safeFilter(filter), null),
    find: async (filter, o = {}) => back().find(name, safeFilter(filter),
      { sort: o.sort && sortKeysFromMap(o.sort), skip: o.skip, limit: o.limit, projection: o.projection }, null) as any,
    findone: async (filter) => ((await back().find(name, safeFilter(filter), { limit: 1 }, null))[0] ?? null) as any,
    sql: async (statement) => {
      const s = parseSelect(statement, name);
      if (s.count) throw bad("sql() got SELECT COUNT(*); use sqlCount()");
      return back().find(name, s.filter, s.q, null) as any;
    },
    sqlCount: async (statement) => {
      const s = parseSelect(statement, name);
      if (!s.count) throw bad("sqlCount() needs SELECT COUNT(*); use sql()");
      return back().countFilter(name, s.filter, null);
    },
    watch: (onEvent) => back().watch(name, null, (ev) => onEvent(wireEvent(ev.op, ev.id, ev.doc))),
  };
}

const wireEvent = (type: WatchEvent<any>["type"], id: string, doc: Doc | null): WatchEvent<any> => ({ type, key: id, id, doc });

/** The datasource a schema's collections live in: one backend for all of them, or one
 * chosen by name (`.inDb(name)`; "default" otherwise). */
export type BackendSource = KvBackend | ((datasource: string) => KvBackend);

/** Trusted, typed access to a schema's collections, for API handlers and server code.
 * No owner scope and no JWT: full access. */
export function serverDb<M extends Record<string, Collection<any>>>(schema: M, source: BackendSource): ServerDb<M> {
  const pick = typeof source === "function" ? source : () => source;
  const out: Record<string, unknown> = {};
  for (const [key, coll] of Object.entries(schema)) {
    const name = nameOf(key, coll);
    const back = () => pick(coll.opts.db ?? "default");
    if ((coll.opts.kind ?? "hash") === "hash") {
      registerIndexes(back(), name, coll);
      out[key] = hashApi(coll, name, back);
    } else out[key] = serverEntries(back, coll, name);
  }
  return out as ServerDb<M>;
}

function nameOf(key: string, coll: Collection<any>): string {
  const name = coll.opts.name ?? key;
  const why = nameProblem(name);
  if (why) throw new Error(`dopdb: ${why}`);
  return name;
}

function registerIndexes(b: KvBackend, name: string, coll: Collection<any>): void {
  const unique = Object.entries(coll.shape as Record<string, { rules: { unique: boolean } }>).filter(([, x]) => x.rules.unique).map(([k]) => k);
  b.registerIndexes(name, { owner: coll.opts.ownerField, unique });
}

/** Declare every index the schema carries. serve() and serverDb() do this themselves.
 * `unique` is enforced; asc/desc/text are accepted and mean nothing on a key/value store. */
export async function ensureIndexes(schema: Record<string, Collection<any>>, backend: KvBackend): Promise<void> {
  for (const [key, coll] of Object.entries(schema)) {
    if ((coll.opts.kind ?? "hash") === "hash") registerIndexes(backend, nameOf(key, coll), coll);
  }
}

// ----------------------------------------------------------------------------
// HTTP: one transport-neutral core (resolve) behind two adapters, Node's http and the
// Web Request/Response that Next.js uses.
// ----------------------------------------------------------------------------

/** A datasource: either an already-open backend, or the connection details to
 * open one. `namespace` prefixes every key this datasource writes. */
export type KvSource = KvBackend | KvConn;

export interface ServeConfig<M extends Record<string, Collection<any>> = Record<string, Collection<any>>> {
  /** The single schema map. */
  schema: M;
  /** A single datasource (registered as "default"); or omit and use datasources. */
  kvrocks?: KvSource;
  /** Several named datasources; a request selects one with ?ds=<name>. */
  datasources?: { name: string; kvrocks: KvSource }[];
  /** Secret for verifying bearer tokens: an HS256 key, or an RS256 public key
   * (PEM/SPKI). Omit only in trusted dev. */
  jwtSecret?: string;
  /** Permission gate (Grant/Deny/Allowed), equivalent to the Go server. Default
   * is DENY-ALL — grant entries explicitly. */
  permissions?: Permissions;
  /** Optional override gate; if set it takes precedence over `permissions`. */
  permit?: (cmd: string, coll: string, claims: Claims) => boolean;
  /** Registered API endpoints (also auto-discovered from the registry). */
  api?: ApiMap;
  /** Route prefix for the standalone/Pages path parser (default "/api"). Under
   * App Router the catch-all segments are used directly, so this is ignored. */
  basePath?: string;
  /** If set, serve() starts an http server on this port. */
  port?: number;
  /** Allowed CORS origins (sets Access-Control-Allow-* and answers preflight).
   * Use ["*"] to allow any origin. */
  cors?: string[];
  dev?: boolean;
}

export interface DopdbServer<M extends Record<string, Collection<any>> = any> {
  /** The trusted db (the one your API handlers get), typed by the schema. */
  db: ServerDb<M>;
  /** Node request listener: `createServer(server.listener)` (also usable from a
   * Pages-router API route). */
  listener: (req: IncomingMessage, res: ServerResponse) => void;
  /** The http.Server, if `port` was given. */
  http?: Server;
  /** The resolved collection specs (schema-as-data). */
  specs: CollectionSpec[];
  close(): Promise<void>;
}

type RouteResult = { kind: "data"; cmd: string; coll: string } | { kind: "api"; name: string };

interface ReqInput {
  method: string;
  url: URL;
  header: (name: string) => string | undefined;
  remoteAddr: string;
  bodyText: string;
  /** Path segments after the mount point (Next.js catch-all); bypasses basePath. */
  segments?: string[];
}

/** Either a finished JSON answer, or a stream to open. */
type Outcome =
  | { kind: "json"; status: number; body: unknown }
  | { kind: "watch"; open: (sink: Sink) => Promise<() => void> };

interface Sink { event(json: string): void; end(): void }

interface Runtime {
  db: ServerDb<any>;
  specs: CollectionSpec[];
  cors?: string[];
  resolve(input: ReqInput): Promise<Outcome>;
  /** End every open stream; close() does it too. */
  endWatches(): void;
  close(): Promise<void>;
}

function routeSegments(segs: string[], decode = true): RouteResult {
  const s = segs.filter(Boolean).map((x) => {
    if (!decode) return x;
    try { return decodeURIComponent(x); } catch { throw bad("malformed path"); }
  });
  if (s.length === 1) return { kind: "api", name: s[0] };
  if (s.length === 2) return { kind: "data", cmd: s[0].toUpperCase(), coll: s[1] };
  throw bad(s.length ? "url has too many segments" : "url must be /api/<cmd>/<coll> (data) or /api/<name> (api)");
}

function routePath(pathname: string, basePath: string): RouteResult {
  const marker = basePath.endsWith("/") ? basePath : basePath + "/";
  const i = pathname.indexOf(marker);
  return routeSegments(i < 0 ? [] : pathname.slice(i + marker.length).split("/"));
}

/** Render any failure as {status, body}. */
function errorOutcome(e: unknown, what: string): { status: number; body: unknown } {
  if (e instanceof DopdbError) {
    const fields = e instanceof ValidationError && e.fields.length ? { fields: e.fields } : {};
    return { status: e.status, body: { error: e.message, code: e.code, ...fields } };
  }
  // The text of an unexpected error names hosts, keys and types. It belongs in the log.
  console.error(`dopdb: ${what}:`, e);
  return { status: 500, body: { error: "internal error", code: "error" } };
}

async function buildRuntime(cfg: ServeConfig): Promise<Runtime> {
  // Check the configuration before any connection is opened.
  const byName = new Map<string, Collection<any>>();
  for (const [key, c] of Object.entries(cfg.schema)) {
    const name = nameOf(key, c);
    if (byName.has(name)) throw new Error(`dopdb serve: two collections are named "${name}"`);
    byName.set(name, c);
    const of = c.opts.ownerField;
    if ((c.opts.kind ?? "hash") === "hash" && of && !c.shape[of]?.rules.bind) {
      throw new Error(
        `dopdb serve: collection "${name}" declares ownerField "${of}" but that field is not bound ` +
        `to a claim (declare it as f.string().bind("uid")). Owner scope would silently fail otherwise.`,
      );
    }
  }

  const dbs = new Map<string, KvBackend>();
  const owned: KvBackend[] = [];
  const open = (src: KvSource): KvBackend => {
    if (src instanceof KvBackend) return src;
    const b = KvBackend.connect(src);
    owned.push(b);
    return b;
  };
  const closeOwned = async (): Promise<void> => { for (const b of owned) await b.close(); };

  try {
    for (const d of cfg.datasources ?? []) dbs.set(d.name, open(d.kvrocks));
    if (cfg.kvrocks) dbs.set("default", open(cfg.kvrocks));
    if (!dbs.has("default")) {
      const first = [...dbs.values()][0];
      if (!first) throw new Error("dopdb serve: no datasources configured");
      dbs.set("default", first);
    }
    // A namespace still on the old layout must stop the server from starting, not surface
    // later as an empty database.
    for (const b of new Set(dbs.values())) {
      await b.open();
      await ensureIndexes(cfg.schema, b);
    }
    const sourceOf = (name: string): KvBackend => {
      const b = dbs.get(name);
      if (!b) throw new Error(`dopdb serve: no datasource named "${name}" is configured`);
      return b;
    };
    const db = serverDb(cfg.schema, sourceOf);
    const specs = Object.keys(cfg.schema).map((n) => specOf(n, cfg.schema[n]));
    const basePath = cfg.basePath ?? "/api";

    // A collection's .httpOn(...) bits are the primary grant; permit or the Permissions
    // map can add to them. Nothing declared means nothing allowed.
    const gate: (cmd: string, coll: string, claims: Claims) => boolean =
      cfg.permit ?? ((cmd, coll) => cfg.permissions?.allowed(cmd, coll) ?? false);

    const resolve = async (input: ReqInput): Promise<Outcome> => {
      const r = input.segments ? routeSegments(input.segments, false) : routePath(input.url.pathname, basePath);
      let claims: Claims = {};
      const auth = input.header("authorization")?.replace(/^Bearer\s+/i, "").trim();
      if (auth) {
        if (!cfg.jwtSecret) { console.error("dopdb: a token was sent but no JWT secret is configured"); throw new UnauthorizedError("invalid token"); }
        // one message for every reason: the details only help someone probing
        try { claims = verifyJWT(auth, cfg.jwtSecret); } catch { throw new UnauthorizedError("invalid token"); }
      }
      if (r.kind === "api") return { kind: "json", status: 200, body: await callApi(r.name, input, claims, gate) };
      const { t, a, cmd } = authorize(r, input, claims);
      if (cmd.name === "WATCH") {
        return {
          kind: "watch",
          open: (sink) => t.b.watch(t.name, t.scope, (ev) => sink.event(toJSON(wireEvent(ev.op, ev.id, ev.doc))), () => sink.end()),
        };
      }
      return { kind: "json", status: 200, body: await (cmd.kind === "hash" ? execHash(t, a) : execEntries(t, a)) };
    };

    /** Everything that stands between a request and a collection, in the order Go checks
     * it too: command, method, permission, collection, kind, datasource, caller, keys.
     * Permission comes before existence, so a caller with no grant cannot use the answers
     * to find out which collections there are. */
    const authorize = (r: { cmd: string; coll: string }, input: ReqInput, claims: Claims): { t: Target; a: Args; cmd: Command } => {
      const cmd = COMMAND.get(r.cmd);
      if (!cmd) throw bad(`unknown command: ${r.cmd}`);
      const method = input.method.toUpperCase();
      // A write reachable by GET is reachable by a link, and mail scanners, prefetchers and
      // shared proxies follow links.
      if (cmd.write && method !== "POST") throw new MethodNotAllowedError(`${cmd.name} is a write; use POST`);
      if (method !== "GET" && method !== "POST") throw new MethodNotAllowedError(`unsupported method ${method}`);
      const coll = byName.get(r.coll);
      if (((coll?.opts.httpPerm ?? 0n) & cmd.bit) === 0n && !gate(cmd.name.toLowerCase(), r.coll, claims)) {
        throw new ForbiddenError(`not permitted: ${cmd.name}::${r.coll}`);
      }
      if (!coll) throw new NotFoundError(`collection not registered: ${r.coll}`);
      const kind = coll.opts.kind ?? "hash";
      if (kind !== cmd.kind) throw new NotFoundError(`${cmd.name} needs a ${cmd.kind} collection; ${r.coll} is a ${kind} collection`);
      const ds = input.url.searchParams.get("ds") || coll.opts.db || "default";
      const b = dbs.get(ds);
      if (!b) throw bad(`unknown datasource: ${ds}`);
      const scope = scopeOf(coll, claims);
      if (scope === undefined) throw new UnauthorizedError(`authentication required for ${r.coll}`);
      const keys = cmd.key === "none" ? [] : input.url.searchParams.getAll("f").map((k) => resolveKey(k, claims));
      if (cmd.key !== "none" && !keys[0]) throw bad(`${cmd.name} requires ?f=`);
      // For @-binding: the claims, then the server's own values, which claims cannot replace.
      const ctx: Doc = {
        ...claims, key: r.coll, collection: r.coll, field: keys[0], remoteAddr: input.remoteAddr,
        host: input.header("host") ?? input.url.host, method, path: input.url.pathname, rawQuery: input.url.search.replace(/^\?/, ""),
      };
      return { cmd, t: { coll, name: r.coll, b, scope, ctx }, a: new Args(cmd.name, keys, input.url.searchParams, input.bodyText) };
    };

    return {
      db, specs, cors: cfg.cors, resolve,
      endWatches: () => { for (const b of dbs.values()) b.endWatches(); },
      close: closeOwned,
    };
  } catch (e) {
    await closeOwned();
    throw e;
  }
}

/** null: not scoped. undefined: scoped, but the claims identify nobody — deny. */
function scopeOf(coll: Collection<any>, claims: Claims): Scope | undefined {
  const field = coll.opts.ownerField;
  if (!field) return null;
  const claim = coll.shape[field]?.rules.bind ?? field;
  const owner = Object.hasOwn(claims, claim) ? identity(claims[claim]) : null;
  return owner === null ? undefined : { field, owner };
}

async function callApi(name: string, input: ReqInput, claims: Claims, gate: (cmd: string, coll: string, claims: Claims) => boolean): Promise<unknown> {
  if (!gate("API", name, claims)) throw new ForbiddenError(`not permitted: API::${name}`);
  let arg: unknown;
  if (input.bodyText.trim()) {
    try { arg = JSON.parse(input.bodyText); } catch { throw bad("invalid JSON body"); }
  }
  if (arg === undefined || isObj(arg)) {
    // the body wins over the query string, and neither can carry an @-key
    const all = [...input.url.searchParams, ...Object.entries((arg as Doc | undefined) ?? {})];
    arg = Object.fromEntries(all.filter(([k]) => !String(k).startsWith("@")));
  }
  const ctx: ApiContext = { claims };
  try {
    return (await runEndpoint(name, arg, ctx)) ?? null;
  } catch (e) {
    if (e instanceof DopdbError) throw e;
    // an endpoint's own error is the application speaking to its client
    throw new DopdbError((e as Error)?.message ?? "endpoint failed", 500, "error");
  }
}

// ---- Node adapter -----------------------------------------------------------

const SSE_HEADERS: Record<string, string> = {
  "Content-Type": "text/event-stream",
  "Cache-Control": "no-cache, no-transform",
  Connection: "keep-alive",
  "X-Accel-Buffering": "no", // disable proxy buffering (nginx)
};
const JSON_HEADERS: Record<string, string> = { "Content-Type": "application/json", "X-Content-Type-Options": "nosniff" };
const PING_MS = 25_000;
/** A stream whose reader is this far behind is ended; the client reconnects and re-reads. */
const MAX_LAG = 1 << 20;

function corsHeaders(cors: string[] | undefined, origin: string | undefined): Record<string, string> {
  const allow = !cors?.length ? "" : cors.includes("*") ? "*" : origin && cors.includes(origin) ? origin : "";
  if (!allow) return {};
  return {
    "Access-Control-Allow-Origin": allow,
    Vary: "Origin",
    "Access-Control-Allow-Headers": "Authorization, Content-Type, Last-Event-ID",
    "Access-Control-Allow-Methods": "GET, POST, OPTIONS",
  };
}

/** Read the body as bytes and decode once. (Decoding chunk by chunk broke every character
 * that straddled two of them: Chinese text arrived with U+FFFD in it.) */
function readBody(req: IncomingMessage): Promise<string> {
  return new Promise((resolve, reject) => {
    const chunks: Buffer[] = [];
    let size = 0;
    req.on("data", (c: Buffer) => {
      size += c.length;
      if (size <= MAX_BODY) chunks.push(c);
      else {
        // Keep reading a little so the client gets to see the 413, instead of a reset.
        chunks.length = 0;
        reject(new PayloadTooLargeError());
        if (size > 16 * MAX_BODY) req.destroy();
      }
    });
    req.on("end", () => resolve(Buffer.concat(chunks).toString("utf8")));
    req.on("error", reject);
  });
}

async function nodeHandle(rt: Runtime, req: IncomingMessage, res: ServerResponse): Promise<void> {
  const send = (status: number, body: unknown): void => {
    let text: string;
    try { text = toJSON(body); } catch (e) { console.error("dopdb: encoding a response:", e); status = 500; text = '{"error":"internal error","code":"error"}'; }
    res.statusCode = status;
    for (const [k, v] of Object.entries(JSON_HEADERS)) res.setHeader(k, v);
    if (status === 405) res.setHeader("Allow", "POST");
    if (status === 413) res.setHeader("Connection", "close");
    res.end(text);
  };
  const method = (req.method || "GET").toUpperCase();
  try {
    for (const [k, v] of Object.entries(corsHeaders(rt.cors, req.headers.origin))) res.setHeader(k, v);
    if (method === "OPTIONS") { res.writeHead(204); res.end(); return; }
    const out = await rt.resolve({
      method,
      url: new URL(req.url || "/", "http://localhost"),
      bodyText: method === "GET" || method === "HEAD" ? "" : await readBody(req),
      header: (n) => { const v = req.headers[n.toLowerCase()]; return Array.isArray(v) ? v[0] : v; },
      remoteAddr: req.socket?.remoteAddress ?? "",
    });
    if (out.kind === "json") return send(out.status, out.body);

    // Subscribe first, answer second: a client that has seen the headers sees every change
    // made after them.
    let done = false, stop = (): void => {};
    const ping = setInterval(() => { if (!done) res.write(": ping\n\n"); }, PING_MS);
    const finish = (): void => {
      if (done) return;
      done = true;
      clearInterval(ping);
      stop();
      if (res.headersSent) res.end();
    };
    res.on("close", finish);
    try {
      stop = await out.open({
        event: (json) => {
          if (done) return;
          res.write(`data: ${json}\n\n`);
          if (res.writableLength > MAX_LAG) finish();
        },
        end: finish,
      });
    } catch (e) { done = true; clearInterval(ping); throw e; }
    if (done) { stop(); return; }
    res.writeHead(200, SSE_HEADERS);
    res.write(": connected\n\n");
  } catch (e) {
    const o = errorOutcome(e, `${method} ${req.url?.split("?")[0]}`);
    if (!res.headersSent) send(o.status, o.body);
    else res.end();
  }
}

/** Start a standalone server (and/or obtain a Node request listener usable from
 * a Pages-router API route: `export default (req, res) => srv.listener(req, res)`). */
export async function serve<M extends Record<string, Collection<any>>>(cfg: ServeConfig<M>): Promise<DopdbServer<M>> {
  const rt = await buildRuntime(cfg);
  const listener = (req: IncomingMessage, res: ServerResponse): void => { void nodeHandle(rt, req, res); };
  let http: Server | undefined;
  if (cfg.port != null) {
    const srv = (http = createServer(listener));
    try {
      await new Promise<void>((resolve, reject) => { srv.once("error", reject).listen(cfg.port, resolve); });
    } catch (e) { await rt.close(); throw e; } // e.g. the port is taken: an error, not a hang
    if (cfg.dev) console.log(`dopdb listening on :${cfg.port}`);
  }
  return {
    db: rt.db as ServerDb<M>,
    listener,
    http,
    specs: rt.specs,
    async close() {
      // Refuse new connections and let requests finish — but a watch never finishes by
      // itself, so one open browser tab used to keep close() waiting for ever.
      if (http) {
        const closed = new Promise<void>((r) => http!.close(() => r()));
        rt.endWatches();
        const nudge = setInterval(() => { rt.endWatches(); http!.closeIdleConnections(); }, 50);
        await closed;
        clearInterval(nudge);
      } else rt.endWatches();
      await rt.close();
    },
  };
}

// ---- Web adapter (Next.js App-Router Route Handler) -------------------------

export type NextRouteHandler = (
  req: Request,
  ctx?: { params?: Record<string, string | string[]> | Promise<Record<string, string | string[]>> },
) => Promise<Response>;

/**
 * Build a Next.js App-Router Route Handler set. Drop it into a catch-all route to
 * take over that path with no extra config:
 *
 *   // app/api/[...slug]/route.ts
 *   import { createNextHandler, Permissions } from "@kequnyang/dopdb/server";
 *   import { schema } from "@/dopdb-schema";
 *   const perms = new Permissions().grant("HGET", "users").grant("HSET", "users");
 *   export const { GET, POST, OPTIONS } =
 *     createNextHandler({ schema, kvrocks: { uri: process.env.KVROCKS_URI!, namespace: "appdb" },
 *                         jwtSecret: process.env.JWT_SECRET!, permissions: perms });
 *   export const runtime = "nodejs"; // the redis client is not Edge-compatible
 *
 * The route prefix is just the folder you mount in (the catch-all segments are
 * used directly), so renaming `api` to anything else needs no code change — set
 * the matching `apiBase` on the client.
 *
 * The KVRocks connection is opened lazily on the first request and reused.
 */
export function createNextHandler(cfg: ServeConfig): {
  GET: NextRouteHandler;
  POST: NextRouteHandler;
  OPTIONS: NextRouteHandler;
} {
  let rtPromise: Promise<Runtime> | null = null;
  // a failed start is retried by the next request, not remembered for ever
  const getRuntime = () => (rtPromise ??= buildRuntime(cfg).catch((e) => { rtPromise = null; throw e; }));
  const handler: NextRouteHandler = async (req, ctx) => {
    // Answer CORS preflight without opening a KVRocks connection.
    if (req.method.toUpperCase() === "OPTIONS") {
      return new Response(null, { status: 204, headers: corsHeaders(cfg.cors, req.headers.get("origin") ?? undefined) });
    }
    return webHandle(getRuntime, cfg.cors, req, ctx);
  };
  return { GET: handler, POST: handler, OPTIONS: handler };
}

async function webHandle(
  runtime: () => Promise<Runtime>,
  corsOrigins: string[] | undefined,
  req: Request,
  ctx?: { params?: Record<string, string | string[]> | Promise<Record<string, string | string[]>> },
): Promise<Response> {
  const cors = corsHeaders(corsOrigins, req.headers.get("origin") ?? undefined);
  const method = req.method.toUpperCase();
  const url = new URL(req.url);
  const answer = (status: number, body: unknown): Response => new Response(toJSON(body), { status, headers: { ...JSON_HEADERS, ...cors } });
  try {
    const rt = await runtime();
    // Next.js catch-all params (e.g. { slug: ["hget","users"] }) are the segments after
    // the mount point, already decoded.
    const params = await ctx?.params;
    const segments = params && Object.values(params).flat();
    const out = await rt.resolve({
      method, url, segments: segments?.length ? segments : undefined,
      bodyText: method === "GET" || method === "HEAD" ? "" : await readWebBody(req),
      header: (n) => req.headers.get(n) ?? undefined,
      remoteAddr: req.headers.get("x-forwarded-for")?.split(",")[0]?.trim() ?? "",
    });
    if (out.kind === "json") return answer(out.status, out.body);

    const enc = new TextEncoder();
    let stop = (): void => {}, done = false;
    let ping: ReturnType<typeof setInterval> | undefined;
    let ctl!: ReadableStreamDefaultController<Uint8Array>;
    const finish = (): void => {
      if (done) return;
      done = true;
      clearInterval(ping);
      stop();
      try { ctl.close(); } catch { /* already closed */ }
    };
    const write = (s: string): void => {
      if (done) return;
      const b = enc.encode(s);
      ctl.enqueue(b);
      if ((ctl.desiredSize ?? 0) < -MAX_LAG) finish();
    };
    const stream = new ReadableStream<Uint8Array>(
      { start: (c) => { ctl = c; }, cancel: finish },
      { highWaterMark: 1 << 16, size: (b) => b?.byteLength ?? 0 },
    );
    stop = await out.open({ event: (json) => write(`data: ${json}\n\n`), end: finish });
    if (done) stop();
    req.signal?.addEventListener("abort", finish);
    ping = setInterval(() => write(": ping\n\n"), PING_MS);
    write(": connected\n\n");
    return new Response(stream, { status: 200, headers: { ...SSE_HEADERS, ...cors } });
  } catch (e) {
    const o = errorOutcome(e, `${method} ${url.pathname}`);
    return answer(o.status, o.body);
  }
}

/** Count the bytes as they arrive: a chunked request carries no Content-Length. */
async function readWebBody(req: Request): Promise<string> {
  if (Number(req.headers.get("content-length") ?? "0") > MAX_BODY) throw new PayloadTooLargeError();
  if (!req.body) return "";
  const reader = req.body.getReader();
  const chunks: Uint8Array[] = [];
  for (let size = 0; ; ) {
    const { done, value } = await reader.read();
    if (done) return Buffer.concat(chunks).toString("utf8");
    size += value.byteLength;
    if (size > MAX_BODY) {
      await reader.cancel().catch(() => {});
      throw new PayloadTooLargeError();
    }
    chunks.push(value);
  }
}

export interface ServeFromConfigOptions {
  /** The single schema map. */
  schema: Record<string, Collection<any>>;
  /** Registered API endpoints (also auto-discovered from the registry). */
  api?: ApiMap;
  /** Permission gate (default DENY-ALL). */
  permissions?: Permissions;
  /** Optional override gate; takes precedence over `permissions`. */
  permit?: (cmd: string, coll: string, claims: Claims) => boolean;
  /** Route prefix for the path parser (default "/api"). */
  basePath?: string;
  dev?: boolean;
}

/** Start a standalone Node server from a config file (TOML/JSON). Secrets and the
 * URIs and passwords are resolved from environment variables per the config,
 * never from the file. All [[kvrocks]] sources are loaded as datasources
 * (?ds= selects one). */
export async function serveFromConfig(path: string, opts: ServeFromConfigOptions): Promise<DopdbServer> {
  const cfg = loadConfig(path);
  return serve({
    schema: opts.schema,
    api: opts.api,
    permit: opts.permit,
    permissions: opts.permissions,
    basePath: opts.basePath,
    datasources: cfg.kvrocks.map((k) => ({ name: k.name, kvrocks: { uri: k.uri, namespace: k.namespace, password: k.password } })),
    jwtSecret: cfg.http.jwtSecret,
    cors: cfg.http.corsOrigins,
    port: portFromAddr(cfg.http.addr),
    dev: opts.dev,
  });
}

/** Build a Next.js App-Router Route Handler set from a config file. Same drop-in
 * as createNextHandler, but datasources/secret/CORS come from the config. */
export function nextHandlerFromConfig(path: string, opts: ServeFromConfigOptions): {
  GET: NextRouteHandler;
  POST: NextRouteHandler;
  OPTIONS: NextRouteHandler;
} {
  const cfg = loadConfig(path);
  return createNextHandler({
    schema: opts.schema,
    api: opts.api,
    permit: opts.permit,
    permissions: opts.permissions,
    basePath: opts.basePath,
    datasources: cfg.kvrocks.map((k) => ({ name: k.name, kvrocks: { uri: k.uri, namespace: k.namespace, password: k.password } })),
    jwtSecret: cfg.http.jwtSecret,
    cors: cfg.http.corsOrigins,
  });
}
