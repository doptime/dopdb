// kvrocks.ts — the storage backend, the twin of Go's kvrocks.go, index.go and events.go.
//
// ONE WRITE PATH. Every change to a Hash document is mutate(): read what is stored,
// decide what it becomes, commit the decision only if nothing moved in between. The
// commit is the Lua script both engines share (scripts.ts), so the document, its unique
// claims, the owner index and the change event cannot disagree.
//
// Server-only: imported by server.ts, never by client.ts or index.ts.

import { createHash } from "node:crypto";
import { Redis } from "ioredis";
import type { Redis as RedisClient } from "ioredis";

import { decodeDoc, encodeValue, Picker, spliceValue, uniqueSlot } from "./codec.js";
import { ConflictError, ForbiddenError, ValidationError } from "./errors.js";
import { escapeGlob, Layout, LAYOUT_VERSION, namespaceProblem } from "./layout.js";
import {
  applyProjection, compareText, filterFields, Keeper, lookupPath, idsIn, matchFilter, setPathStrict,
  type Doc, type Row, type SortKey,
} from "./query.js";
import type { Filter } from "./sanitize.js";
import { commit as COMMIT } from "./scripts.js";
import { identity } from "./tags.js";

/** How many elements one scan round trip asks for, and how many documents one HMGET or
 * one commit carries. */
const PAGE = 500;

export interface KvConn {
  /** redis:// or rediss:// URL. */
  uri: string;
  /** Key namespace: the KVRocks stand-in for a database name. No ':'. */
  namespace: string;
  /** Optional auth token. On KVRocks it also selects the server-side namespace when
   * namespace tokens are configured. */
  password?: string;
}

/** Restricts an operation to one owner's data; null is unrestricted. */
export type Scope = { field: string; owner: string } | null;

/** What a collection keeps indexed, as recorded in <ns>:m. */
export interface IndexDecl { owner?: string; unique?: string[] }

export interface ChangeEvent { op: "insert" | "replace" | "update" | "delete"; id: string; owner: string; doc: Doc | null }

export interface Query { sort?: readonly SortKey[]; skip?: number; limit?: number; projection?: Record<string, unknown> }

type Verdict = { act: "s"; doc: Buffer; update?: boolean } | { act: "d" } | null;
interface Op { id: string; mode: "*" | "0" | "="; expect: Buffer; act: "s" | "d" | "n"; doc: Buffer; ev: string; skip?: string[] }

const EMPTY = Buffer.alloc(0);
const SHA = createHash("sha1").update(COMMIT).digest("hex");

class StaleError extends Error { constructor(readonly op: number) { super("dopdb: document changed concurrently"); } }
class DuplicateError extends ConflictError {
  constructor(readonly op: number, coll: string, readonly field: string) { super(`dopdb: duplicate key: ${coll}.${field}`); }
}

/** The namespace holds data written by an older dopdb. */
export class LayoutError extends Error {}

const covers = (d: IndexDecl, x: IndexDecl): boolean =>
  (!x.owner || x.owner === d.owner) && (x.unique ?? []).every((f) => d.unique?.includes(f));

/** One KVRocks namespace dopdb talks to directly. */
export class KvBackend {
  readonly redis: RedisClient;
  readonly ns: string;
  readonly key: Layout;
  private readonly owned: boolean;

  constructor(redis: RedisClient, namespace: string, owned = false) {
    const why = namespaceProblem(namespace);
    if (why) throw new Error(`dopdb: ${why}`);
    this.redis = redis;
    this.ns = namespace;
    this.key = new Layout(namespace);
    this.owned = owned;
  }

  static connect(conn: KvConn): KvBackend {
    const why = namespaceProblem(conn.namespace); // before a socket is opened
    if (why) throw new Error(`dopdb: ${why}`);
    const client = new Redis(conn.uri, conn.password ? { password: conn.password } : {});
    // ioredis reconnects by itself; without a listener every hiccup is an unhandled event
    client.on("error", (e: Error) => console.error(`dopdb: kvrocks connection: ${e.message}`));
    return new KvBackend(client, conn.namespace, true);
  }

  async close(): Promise<void> {
    this.endWatches();
    this.sub?.disconnect();
    if (this.owned) await this.redis.quit().catch(() => this.redis.disconnect());
  }

  // ---- layout and index declarations ----

  private opening: Promise<void> | null = null;

  /** Check the namespace once. A fresh one is stamped with the layout version; one that
   * holds unstamped keys is refused, because v0.2 data read through layout v2 would look
   * like an empty database. */
  open(): Promise<void> {
    return (this.opening ??= this.checkLayout().catch((e) => { this.opening = null; throw e; }));
  }
  private async checkLayout(): Promise<void> {
    const v = await this.redis.hget(this.key.meta(), "layout");
    if (v === LAYOUT_VERSION) return;
    if (v !== null) throw new LayoutError(`dopdb: namespace "${this.ns}" is on layout "${v}"; upgrade dopdb`);
    if (this.ns) {
      let cursor = "0";
      do {
        const [next, keys] = await this.redis.scan(cursor, "MATCH", escapeGlob(this.key.prefix) + "*", "COUNT", PAGE);
        if (keys.length) {
          throw new LayoutError(`dopdb: namespace is not on key layout v2: "${this.ns}" already holds keys (e.g. "${keys[0]}"). ` +
            `For dopdb v0.2 data run \`go run github.com/doptime/dopdb/cmd/dopdb-migrate -from ${this.ns} -to <new namespace>\`; ` +
            `if they are not dopdb's, run \`HSET ${this.key.meta()} layout ${LAYOUT_VERSION}\` once`);
        }
        cursor = next;
      } while (cursor !== "0");
    }
    await this.redis.hset(this.key.meta(), "layout", LAYOUT_VERSION);
  }

  /** What this process declares, per collection (registerIndexes). */
  private readonly local = new Map<string, IndexDecl>();
  private readonly decls = new Map<string, Promise<IndexDecl>>();

  /** Declare a collection's owner field and unique fields. They are built over existing
   * documents on the collection's first use. */
  registerIndexes(coll: string, d: IndexDecl): void {
    const had = this.local.get(coll);
    const unique = [...new Set([...(had?.unique ?? []), ...(d.unique ?? [])])].sort();
    this.local.set(coll, { owner: d.owner ?? had?.owner, unique });
    this.decls.delete(coll);
  }

  /** The declaration to maintain: what the namespace already records, plus our own. An
   * index is only as good as its least careful writer, so a process that forgot to
   * declare one still keeps it. */
  indexes(coll: string): Promise<IndexDecl> {
    let p = this.decls.get(coll);
    if (!p) {
      p = this.resolveIndexes(coll);
      this.decls.set(coll, p);
      p.catch(() => this.decls.delete(coll));
    }
    return p;
  }
  private async resolveIndexes(coll: string): Promise<IndexDecl> {
    await this.open();
    const local = this.local.get(coll) ?? {};
    const raw = await this.redis.hget(this.key.meta(), "c:" + coll);
    const stored = (raw ? JSON.parse(raw) : {}) as IndexDecl;
    if (stored.owner && local.owner && stored.owner !== local.owner) {
      throw new Error(`dopdb: collection "${coll}" is owner-scoped by "${stored.owner}" in this namespace but "${local.owner}" in this process; ` +
        "run rebuildIndexes to change it");
    }
    const want: IndexDecl = {
      owner: stored.owner ?? local.owner,
      unique: [...new Set([...(stored.unique ?? []), ...(local.unique ?? [])])].sort(),
    };
    if (!covers(stored, want)) await this.declare(coll, want);
    return want;
  }
  /** Build, then record: a build that dies half way is simply done again. */
  private async declare(coll: string, d: IndexDecl): Promise<void> {
    await this.buildIndexes(coll, d);
    // the same bytes Go writes: fixed order, empty members left out
    const out: IndexDecl = {};
    if (d.owner) out.owner = d.owner;
    if (d.unique?.length) out.unique = d.unique;
    await this.redis.hset(this.key.meta(), "c:" + coll, JSON.stringify(out));
  }
  private async buildIndexes(coll: string, d: IndexDecl): Promise<void> {
    if (!d.owner && !d.unique?.length) return;
    await this.pages(coll, async (page) => {
      const lost = new Map<string, string[]>(); // id -> unique fields held by an earlier document
      while (page.length) {
        try {
          await this.commit(coll, d, page.map((r) => ({ id: r.id, mode: "=", expect: r.raw, act: "n", doc: r.raw, ev: "", skip: lost.get(r.id) })));
          return;
        } catch (e) {
          if (e instanceof StaleError) {
            const now = await this.redis.hgetBuffer(this.key.docs(coll), page[e.op].id);
            if (now) page[e.op].raw = now;
            else page.splice(e.op, 1);
          } else if (e instanceof DuplicateError) {
            const id = page[e.op].id;
            console.warn(`dopdb: ${coll}[${id}]: the value of unique field "${e.field}" is already held by another document; ` +
              "left unindexed until one of them changes");
            lost.set(id, [...(lost.get(id) ?? []), e.field]);
          } else throw e;
        }
      }
    });
  }
  /** Drop the owner and unique indexes of a collection and build exactly what this
   * process declares: to stop enforcing a removed `.unique()`, to change the owner field,
   * or after writing documents behind dopdb's back. */
  async rebuildIndexes(coll: string): Promise<void> {
    await this.open();
    const d = this.local.get(coll) ?? {};
    this.decls.set(coll, Promise.resolve(d));
    for (const p of [this.key.uniq(coll, ""), this.key.owned(coll, "")]) {
      const keys = await this.scanKeys(escapeGlob(p) + "*");
      for (let i = 0; i < keys.length; i += PAGE) await this.redis.del(...keys.slice(i, i + PAGE));
    }
    await this.declare(coll, d);
  }

  // ---- the write path ----

  /** Apply operations atomically: all or none. Answers whether each id existed. */
  private async commit(coll: string, d: IndexDecl, ops: Op[]): Promise<boolean[]> {
    const keys = [this.key.docs(coll)], fields = [""];
    const at = new Map<string, number>();
    const keyIdx = (key: string, field: string): number => {
      let i = at.get(key);
      if (i === undefined) { fields.push(field); i = keys.push(key); at.set(key, i); }
      return i;
    };
    const unique = d.unique ?? [];
    const picker = new Picker(d.owner ? [...unique, d.owner] : unique);
    const args: (string | number | Buffer)[] = [this.key.events(coll), ops.length];
    for (const o of ops) {
      const was = o.expect.length ? picker.pick(o.expect) : {}, now = o.doc.length ? picker.pick(o.doc) : {};
      const oldOwner = d.owner ? identity(was[d.owner]) ?? "" : "", owner = d.owner ? identity(now[d.owner]) ?? "" : "";
      const claim: (number | Buffer)[] = [], free: (number | Buffer)[] = [];
      for (const f of unique) {
        const slot = uniqueSlot(now[f]), prev = uniqueSlot(was[f]);
        if (slot && !o.skip?.includes(f)) claim.push(keyIdx(this.key.uniq(coll, f), f), slot);
        if (prev && !(slot && slot.equals(prev))) free.push(keyIdx(this.key.uniq(coll, f), f), prev);
      }
      args.push(o.id, o.mode, o.expect, o.act, o.doc, o.ev, o.act === "d" ? oldOwner : owner,
        claim.length / 2, ...claim, free.length / 2, ...free,
        owner ? keyIdx(this.key.owned(coll, owner), "") : 0,
        oldOwner && oldOwner !== owner ? keyIdx(this.key.owned(coll, oldOwner), "") : 0);
    }
    let res: [string, string | number, number?];
    try {
      res = (await this.redis.evalsha(SHA, keys.length, ...keys, ...args)) as typeof res;
    } catch (e) {
      if (!String((e as Error)?.message).startsWith("NOSCRIPT")) throw e;
      res = (await this.redis.eval(COMMIT, keys.length, ...keys, ...args)) as typeof res;
    }
    if (res[0] === "stale") throw new StaleError(Number(res[1]) - 1);
    if (res[0] === "dup") throw new DuplicateError(Number(res[1]) - 1, coll, fields[Number(res[2]) - 1] ?? "");
    const existed = ops.map((_, i) => String(res[1])[i] === "1");
    if (Number(res[2]) === 1) await this.publishAll(coll, d, ops, existed);
    return existed;
  }

  /** The fallback for a server that refuses PUBLISH inside a script. */
  private async publishAll(coll: string, d: IndexDecl, ops: Op[], existed: boolean[]): Promise<void> {
    const pipe = this.redis.pipeline();
    ops.forEach((o, i) => {
      if (o.act === "n" || (o.act === "d" && !existed[i])) return;
      const op = o.act === "d" ? "d" : o.ev === "u" ? "u" : existed[i] ? "r" : "i";
      const src = o.act === "d" ? o.expect : o.doc;
      const owner = d.owner && src.length ? identity(decodeDoc(src)[d.owner]) ?? "" : "";
      const head = `${op}${Buffer.byteLength(o.id)}:${o.id}${Buffer.byteLength(owner)}:${owner}`;
      pipe.publish(this.key.events(coll), Buffer.concat([Buffer.from(head), o.doc]));
    });
    await pipe.exec().catch(() => {}); // a lost event must not fail the write
  }

  private readonly lanes = new Map<string, Promise<unknown>>();

  /** The write path. `decide` sees what is stored under ids[i] and says what it becomes;
   * it runs again if the document changed before the commit, so it must have no side
   * effects. All-or-nothing up to PAGE documents, and per PAGE beyond. */
  private async mutate(coll: string, ids: string[], blind: boolean, decide: (i: number, old: Buffer | null) => Verdict): Promise<boolean[]> {
    const d = await this.indexes(coll);
    const out: boolean[] = [];
    for (let from = 0; from < ids.length; from += PAGE) {
      const page = ids.slice(from, from + PAGE);
      const run = () => this.mutatePage(coll, d, page, blind && !d.owner && !d.unique?.length, (i, old) => decide(from + i, old));
      // Writers of one document in this process queue here instead of failing each
      // other's compare-and-set; only other processes are left to retry against.
      out.push(...(page.length === 1 && !blind ? await this.inLane(`${coll}\0${page[0]}`, run) : await run()));
    }
    return out;
  }
  private inLane<T>(lane: string, fn: () => Promise<T>): Promise<T> {
    const run = (this.lanes.get(lane) ?? Promise.resolve()).then(fn, fn);
    const tail = run.then(() => {}, () => {}).then(() => { if (this.lanes.get(lane) === tail) this.lanes.delete(lane); });
    this.lanes.set(lane, tail);
    return run;
  }
  private async mutatePage(coll: string, d: IndexDecl, ids: string[], blind: boolean, decide: (i: number, old: Buffer | null) => Verdict): Promise<boolean[]> {
    for (let attempt = 0; attempt < 200; attempt++) {
      const olds = blind ? ids.map(() => null) : await this.getMany(coll, ids);
      const existed = olds.map((o) => o !== null);
      const ops: Op[] = [], opAt: number[] = [];
      ids.forEach((id, i) => {
        const v = decide(i, olds[i]);
        if (!v || (v.act === "d" && !blind && !existed[i])) return;
        ops.push({
          id, mode: blind ? "*" : existed[i] ? "=" : "0", expect: olds[i] ?? EMPTY,
          act: v.act, doc: v.act === "s" ? v.doc : EMPTY, ev: v.act === "s" && v.update ? "u" : "",
        });
        opAt.push(i);
      });
      if (ops.length === 0) return existed;
      try {
        const flags = await this.commit(coll, d, ops);
        opAt.forEach((i, k) => { existed[i] = flags[k]; });
        return existed;
      } catch (e) {
        if (!(e instanceof StaleError)) throw e;
        await new Promise((r) => setTimeout(r, Math.random() * Math.min((attempt + 1) * 0.2, 20)));
      }
    }
    throw new Error(`dopdb: write contention on ${coll}:${ids[0]}`);
  }

  owns(s: Scope, raw: Buffer | null): boolean {
    if (!s) return true;
    return raw !== null && identity(new Picker([s.field]).pick(raw)[s.field]) === s.owner;
  }

  /** Store documents. Under a scope each id must be free or the caller's own; one that is
   * not refuses the whole batch. */
  async put(coll: string, docs: Record<string, Doc>, s: Scope): Promise<void> {
    const ids = Object.keys(docs);
    const raws = ids.map((id) => encodeValue(docs[id]));
    for (const raw of raws) if (!this.owns(s, raw)) throw new Error(`dopdb: collection "${coll}" is scoped by "${s!.field}", but the document does not carry the caller's id there`);
    await this.mutate(coll, ids, !s, (i, old) => {
      if (old && !this.owns(s, old)) throw new ForbiddenError();
      return { act: "s", doc: raws[i] };
    });
  }
  /** Store a document only when the id is free, whoever holds it. */
  async putIfAbsent(coll: string, id: string, doc: Doc): Promise<boolean> {
    const raw = encodeValue(doc);
    const [existed] = await this.mutate(coll, [id], false, (_i, old) => (old ? null : { act: "s", doc: raw }));
    return !existed;
  }
  /** Delete documents; answers how many existed. Under a scope every id must be the
   * caller's, or nothing is deleted. */
  async del(coll: string, ids: string[], s: Scope): Promise<number> {
    const existed = await this.mutate(coll, [...new Set(ids)], !s, (_i, old) => {
      if (s && !this.owns(s, old)) throw new ForbiddenError();
      return { act: "d" };
    });
    return existed.filter(Boolean).length;
  }
  /** Add to a number inside a document and answer the new value. Absent or null counts
   * from zero; anything else that is not a number is refused. An absent document is
   * created — except under a scope, where that would make a row nobody owns.
   *
   * `check` says why the schema does not let this field hold the result, if it does not:
   * a number stored in a string field makes the whole collection unreadable to Go. */
  async incr(coll: string, id: string, path: string, by: number, s: Scope, check: (v: number | bigint) => string | null): Promise<number | bigint> {
    if (!path || path === "_id" || path.startsWith("$")) throw new ValidationError([], `dopdb: cannot increment field "${path}"`);
    let result: number | bigint = 0;
    const next = (old: unknown): number | bigint => {
      if (old !== undefined && old !== null && typeof old !== "number" && typeof old !== "bigint") {
        const kind = Array.isArray(old) ? "array" : old instanceof Date ? "date" : typeof old;
        throw new ConflictError(`dopdb: field is not numeric: ${path} holds ${kind}`);
      }
      let v: number | bigint;
      if (Number.isInteger(by) && (typeof old === "bigint" || !Number.isSafeInteger(Number(old ?? 0) + by)) && (typeof old === "bigint" || Number.isInteger(old ?? 0))) {
        v = BigInt(old ?? 0) + BigInt(by);
        if (v > 9223372036854775807n || v < -9223372036854775808n) throw new ConflictError(`dopdb: ${path} would overflow a 64-bit integer`);
      } else v = Number(old ?? 0) + by;
      if (typeof v === "number" && !Number.isFinite(v)) throw new ConflictError(`dopdb: ${path} would not be a finite number`);
      const why = check(v);
      if (why) throw new ConflictError(`dopdb: field is not numeric: ${path} ${why}`);
      return (result = v);
    };
    await this.mutate(coll, [id], false, (_i, old) => {
      if (s && !this.owns(s, old)) throw new ForbiddenError();
      let doc = old && spliceValue(old, path, next);
      if (!doc) {
        const m = old ? decodeDoc(old) : {};
        const v = next(lookupPath(m, path)[0]);
        if (!setPathStrict(m, path, v)) throw new ConflictError(`dopdb: ${path} passes through a value that is not an object`);
        doc = encodeValue(m);
      }
      if (!this.owns(s, doc)) throw new ForbiddenError(); // it would give the document away
      return { act: "s", doc, update: true };
    });
    return result;
  }

  // ---- reads ----

  async get(coll: string, id: string, s: Scope): Promise<Doc | null> {
    await this.open();
    const raw = await this.redis.hgetBuffer(this.key.docs(coll), id);
    return raw && this.owns(s, raw) ? withId(id, decodeDoc(raw)) : null;
  }
  /** What a caller sees of one fetched document: null when absent or someone else's. */
  view(id: string, raw: Buffer | null, s: Scope): Doc | null { return raw && this.owns(s, raw) ? withId(id, decodeDoc(raw)) : null; }
  /** Every document in scope, by id. */
  async all(coll: string, s: Scope): Promise<Record<string, Doc>> {
    const out: Record<string, Doc> = {};
    await this.each(coll, s, (id, raw) => {
      Object.defineProperty(out, id, { value: withId(id, decodeDoc(raw)), enumerable: true, configurable: true, writable: true });
    });
    return out;
  }
  /** Raw documents aligned with ids; null means absent. */
  async getMany(coll: string, ids: string[]): Promise<(Buffer | null)[]> {
    await this.open();
    const out: (Buffer | null)[] = [];
    for (let i = 0; i < ids.length; i += PAGE) out.push(...(await this.redis.hmgetBuffer(this.key.docs(coll), ...ids.slice(i, i + PAGE))));
    return out;
  }
  /** The owner set to read from, or null when the owner index cannot answer. */
  private async ownerSet(coll: string, s: Scope): Promise<string | null> {
    if (!s) { await this.open(); return null; }
    return (await this.indexes(coll)).owner === s.field ? this.key.owned(coll, s.owner) : null;
  }
  /** The ids in scope, sorted. */
  async ids(coll: string, s: Scope): Promise<string[]> {
    const set = await this.ownerSet(coll, s);
    let out: string[] = [];
    if (set) out = await this.redis.smembers(set);
    else if (!s) out = await this.redis.hkeys(this.key.docs(coll));
    else await this.each(coll, s, (id) => { out.push(id); });
    return [...new Set(out)].sort(compareText);
  }
  async count(coll: string, s: Scope): Promise<number> {
    const set = await this.ownerSet(coll, s);
    if (set) return this.redis.scard(set);
    if (!s) return this.redis.hlen(this.key.docs(coll));
    return (await this.ids(coll, s)).length;
  }
  /** Visit every document in scope, in no particular order. A scoped visit follows the
   * owner index, so it reads what the caller owns and nothing else — and still checks
   * the owner of every document, so a stale index can hide a row but never reveal one. */
  async each(coll: string, s: Scope, fn: (id: string, raw: Buffer) => void): Promise<void> {
    const set = await this.ownerSet(coll, s);
    if (set) return this.eachOf(coll, await this.redis.smembers(set), s, fn);
    await this.pages(coll, (page) => { for (const r of page) if (this.owns(s, r.raw)) fn(r.id, r.raw); });
  }
  /** Visit the given documents, as far as they exist and are in scope. */
  private async eachOf(coll: string, ids: string[], s: Scope, fn: (id: string, raw: Buffer) => void): Promise<void> {
    for (let i = 0; i < ids.length; i += PAGE) {
      const page = ids.slice(i, i + PAGE);
      (await this.getMany(coll, page)).forEach((raw, k) => { if (raw && this.owns(s, raw)) fn(page[k], raw); });
    }
  }
  /** Visit every document in scope the filter could match. A filter that names its ids is
   * answered by HMGET; anything else has to look at everything in scope. */
  private candidates(coll: string, filter: Filter, s: Scope, fn: (id: string, raw: Buffer) => void): Promise<void> {
    const ids = idsIn(filter);
    return ids ? this.eachOf(coll, ids, s, fn) : this.each(coll, s, fn);
  }
  private async pages(coll: string, fn: (page: { id: string; raw: Buffer }[]) => void | Promise<void>): Promise<void> {
    let cursor = "0";
    do {
      const [next, flat] = await this.redis.hscanBuffer(this.key.docs(coll), cursor, "COUNT", PAGE);
      cursor = next.toString();
      const page: { id: string; raw: Buffer }[] = [];
      for (let i = 0; i + 1 < flat.length; i += 2) page.push({ id: flat[i].toString(), raw: flat[i + 1] });
      if (page.length) await fn(page);
    } while (cursor !== "0");
  }
  async scanKeys(pattern: string): Promise<string[]> {
    const out = new Set<string>();
    let cursor = "0";
    do {
      const [next, keys] = await this.redis.scan(cursor, "MATCH", pattern, "COUNT", PAGE);
      cursor = next;
      for (const k of keys) out.add(k);
    } while (cursor !== "0");
    return [...out].sort(compareText);
  }

  /** find: match (the filter is already sanitized), order, page, project. */
  async find(coll: string, filter: Filter, q: Query, s: Scope): Promise<Doc[]> {
    const sort = q.sort ?? [], skip = Math.max(q.skip ?? 0, 0), limit = q.limit ?? 0;
    const shape = (id: string, raw: Buffer): Doc => {
      const doc = withId(id, decodeDoc(raw));
      return q.projection && Object.keys(q.projection).length ? applyProjection(doc, q.projection) : doc;
    };
    // "The next page of ids" needs no document but the ones it returns.
    if (Object.keys(filter).length === 0 && sort.length === 0 && limit > 0) {
      const ids = (await this.ids(coll, s)).slice(skip, skip + limit);
      const raws = await this.getMany(coll, ids);
      return ids.flatMap((id, i) => { const r = raws[i]; return r && this.owns(s, r) ? [shape(id, r)] : []; });
    }
    const keep = new Keeper(limit > 0 && skip + limit <= 1 << 20 ? skip + limit : 0, sort);
    const picker = new Picker(filterFields(filter, sort));
    await this.candidates(coll, filter, s, (id, raw) => {
      const doc = picker.pick(raw);
      doc._id = id;
      // a small view keeps its whole network chunk alive; copy what is retained
      if (matchFilter(doc, filter)) keep.push({ id, doc, raw: limit > 0 ? Buffer.from(raw) : raw } satisfies Row);
    });
    const rows = keep.sorted().slice(skip, limit > 0 ? skip + limit : undefined);
    return rows.map((r) => shape(r.id, r.raw));
  }
  async countFilter(coll: string, filter: Filter, s: Scope): Promise<number> {
    if (Object.keys(filter).length === 0) return this.count(coll, s); // HLEN or SCARD, not a scan
    const picker = new Picker(filterFields(filter)), hits = new Set<string>();
    await this.candidates(coll, filter, s, (id, raw) => {
      const doc = picker.pick(raw);
      doc._id = id;
      if (matchFilter(doc, filter)) hits.add(id);
    });
    return hits.size;
  }
  /** Up to n distinct random ids in scope (HRANDFIELD). */
  async sample(coll: string, n: number, s: Scope): Promise<string[]> {
    const set = await this.ownerSet(coll, s);
    if (set) return this.redis.srandmember(set, n);
    if (!s) return ((await this.redis.hrandfield(this.key.docs(coll), n)) as string[] | null) ?? [];
    const ids = await this.ids(coll, s);
    for (let i = ids.length - 1; i > 0; i--) { const j = Math.floor(Math.random() * (i + 1)); [ids[i], ids[j]] = [ids[j], ids[i]]; }
    return ids.slice(0, n);
  }
  /** One HSCAN page. The cursor is the server's own opaque string: "0" starts, and "0"
   * coming back means done; a page may be short or empty before that. */
  async scan(coll: string, match: string, cursor: string, count: number, s: Scope): Promise<{ cursor: string; ids: string[]; docs: Doc[] }> {
    const set = await this.ownerSet(coll, s);
    const ids: string[] = [], docs: Doc[] = [];
    const add = (id: string, raw: Buffer | null): void => {
      if (raw && this.owns(s, raw)) { ids.push(id); docs.push(withId(id, decodeDoc(raw))); }
    };
    if (set) {
      const [next, page] = await this.redis.sscan(set, cursor, "MATCH", match || "*", "COUNT", count);
      (await this.getMany(coll, page)).forEach((raw, i) => add(page[i], raw));
      return { cursor: next, ids, docs };
    }
    const [next, flat] = await this.redis.hscanBuffer(this.key.docs(coll), cursor, "MATCH", match || "*", "COUNT", count);
    for (let i = 0; i + 1 < flat.length; i += 2) add(flat[i].toString(), flat[i + 1]);
    return { cursor: next.toString(), ids, docs };
  }

  // ---- change events ----
  //
  // One subscriber connection per backend and one subscription per collection, shared by
  // all watchers. v0.2 opened a connection for each of them.

  private sub: RedisClient | null = null;
  private readonly topics = new Map<string, Set<Watcher>>();
  private readonly subscribing = new Map<string, Promise<unknown>>();

  /** Deliver changes in scope to onEvent until the returned function is called. Resolves
   * once the subscription is live. onEnd runs if the server side ends the stream. */
  async watch(coll: string, s: Scope, onEvent: (ev: ChangeEvent) => void, onEnd: () => void = () => {}): Promise<() => void> {
    const d = await this.indexes(coll);
    if (s && d.owner !== s.field) throw new Error(`dopdb: collection "${coll}" is not owner-scoped by "${s.field}"`);
    const ch = this.key.events(coll);
    if (!this.sub) {
      this.sub = this.redis.duplicate();
      this.sub.on("error", () => {}); // ioredis reconnects and resubscribes by itself
      this.sub.on("messageBuffer", (c: Buffer, msg: Buffer) => this.deliver(c.toString(), msg));
    }
    const w: Watcher = { scope: s, onEvent, onEnd };
    let set = this.topics.get(ch);
    if (!set) this.topics.set(ch, (set = new Set()));
    set.add(w);
    const stop = (): void => {
      if (!set.delete(w) || set.size > 0 || this.topics.get(ch) !== set) return;
      this.topics.delete(ch);
      this.subscribing.delete(ch);
      this.sub?.unsubscribe(ch).catch(() => {});
    };
    let p = this.subscribing.get(ch);
    if (!p) this.subscribing.set(ch, (p = this.sub.subscribe(ch)));
    try { await p; } catch (e) { stop(); throw e; }
    return stop;
  }
  private deliver(ch: string, msg: Buffer): void {
    const set = this.topics.get(ch);
    const ev = set && parseEvent(msg);
    if (!ev) return;
    let doc: Doc | null | undefined;
    for (const w of [...set]) {
      if (w.scope && w.scope.owner !== ev.owner) continue;
      if (doc === undefined) { try { doc = ev.raw.length ? withId(ev.id, decodeDoc(ev.raw)) : null; } catch { doc = null; } }
      try { w.onEvent({ op: ev.op, id: ev.id, owner: ev.owner, doc }); } catch { /* one watcher's failure is its own */ }
    }
  }
  /** End every open watch (graceful shutdown). */
  endWatches(): void {
    const all = [...this.topics.values()].flatMap((x) => [...x]);
    this.topics.clear();
    this.subscribing.clear();
    for (const w of all) w.onEnd();
  }
}

interface Watcher { scope: Scope; onEvent: (ev: ChangeEvent) => void; onEnd: () => void }

const withId = (id: string, doc: Doc): Doc => { doc._id = id; return doc; };

const OPS: Record<string, ChangeEvent["op"]> = { i: "insert", r: "replace", u: "update", d: "delete" };

/** Read the frame lua/commit.lua publishes: op char, "<len>:<id>", "<len>:<owner>", CBOR. */
export function parseEvent(b: Buffer): { op: ChangeEvent["op"]; id: string; owner: string; raw: Buffer } | null {
  const op = OPS[String.fromCharCode(b[0])];
  let i = 1;
  const take = (): string | null => {
    const colon = b.indexOf(58, i);
    const n = colon < 0 ? NaN : Number(b.toString("latin1", i, colon));
    if (colon === i || !Number.isInteger(n) || n < 0 || colon + 1 + n > b.length) return null;
    i = colon + 1 + n;
    return b.toString("utf8", colon + 1, i);
  };
  const id = op ? take() : null;
  const owner = id === null ? null : take();
  return id === null || owner === null ? null : { op, id, owner, raw: b.subarray(i) };
}
