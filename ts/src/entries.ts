// entries.ts — the String/List/Set/ZSet commands: one native Redis command per method,
// on the key layout.ts gives the entry. The twin of Go's string.go, list.go, set.go and
// zset.go. serverDb hands these objects to server code; the HTTP dispatcher calls the
// same ones.
//
// Server-only.

import { decodeValue, encodeValue } from "./codec.js";
import { NotFoundError, ValidationError } from "./errors.js";
import { escapeGlob } from "./layout.js";
import type { KvBackend } from "./kvrocks.js";
import type { ListApi, SetApi, StringApi, ZMember, ZSetApi } from "./client.js";
import { checkItem, type Collection, type Kind } from "./schema.js";
import { identity } from "./tags.js";

const opt = (b: Buffer | null): any => (b === null ? null : decodeValue(b));
const bound = (n: number): string => (n === Infinity ? "+inf" : n === -Infinity ? "-inf" : String(n));

class Entries {
  constructor(
    protected readonly b: KvBackend,
    protected readonly coll: Collection<any>,
    protected readonly name: string,
    protected readonly kind: Exclude<Kind, "hash">,
    protected readonly owner?: string,
  ) {}
  protected get r() { return this.b.redis; }
  protected prefix(): string { return this.b.key.entries(this.kind, this.name, this.owner); }
  protected async at(key: string): Promise<string> {
    if (typeof key !== "string" || key === "") throw new ValidationError([], "dopdb: empty key");
    await this.b.open();
    return this.prefix() + key;
  }
  protected enc = (v: unknown): Buffer => {
    if (v === undefined) throw new ValidationError([], "dopdb: missing value");
    return encodeValue(checkItem(this.coll, v));
  };
}

export class StringOps extends Entries implements StringApi<any> {
  async get(key: string) { return opt(await this.r.getBuffer(await this.at(key))); }
  async set(key: string, value: unknown, o: { ttl?: number } = {}) {
    const k = await this.at(key), v = this.enc(value);
    if (o.ttl !== undefined && (!Number.isSafeInteger(o.ttl) || o.ttl < 0)) throw new ValidationError([], "dopdb: ttl must be a whole number of seconds");
    if (o.ttl) await this.r.set(k, v, "EX", o.ttl);
    else await this.r.set(k, v);
  }
  /** One MSET, which is atomic. */
  async setAll(items: Record<string, unknown>) {
    const args: (string | Buffer)[] = [];
    for (const [k, v] of Object.entries(items)) args.push(await this.at(k), this.enc(v));
    if (args.length) await this.r.mset(...args);
  }
  async all(match = "*") {
    await this.b.open();
    const p = this.prefix();
    const keys = await this.b.scanKeys(escapeGlob(p) + (match || "*"));
    const out: Record<string, any> = {};
    for (let i = 0; i < keys.length; i += 500) {
      const page = keys.slice(i, i + 500);
      (await this.r.mgetBuffer(...page)).forEach((raw, k) => {
        if (raw) Object.defineProperty(out, page[k].slice(p.length), { value: decodeValue(raw), enumerable: true, configurable: true, writable: true });
      });
    }
    return out;
  }
  async del(...keys: string[]) {
    const ks: string[] = [];
    for (const k of keys) ks.push(await this.at(k));
    return ks.length ? this.r.del(...ks) : 0;
  }
}

export class ListOps extends Entries implements ListApi<any> {
  /** Inserts at the head in the order given: lpush(k, a, b) onto [c] is [a, b, c]. */
  async lpush(key: string, ...items: unknown[]) {
    const k = await this.at(key), vs = items.map(this.enc).reverse();
    return vs.length ? this.r.lpush(k, ...vs) : this.r.llen(k);
  }
  async rpush(key: string, ...items: unknown[]) {
    const k = await this.at(key), vs = items.map(this.enc);
    return vs.length ? this.r.rpush(k, ...vs) : this.r.llen(k);
  }
  async lpop(key: string) { return opt(await this.r.lpopBuffer(await this.at(key))); }
  async rpop(key: string) { return opt(await this.r.rpopBuffer(await this.at(key))); }
  async lrange(key: string, start = 0, stop = -1) { return (await this.r.lrangeBuffer(await this.at(key), start, stop)).map(opt); }
  async llen(key: string) { return this.r.llen(await this.at(key)); }
  async lindex(key: string, index: number) { return opt(await this.r.lindexBuffer(await this.at(key), index)); }
  async lset(key: string, index: number, item: unknown) {
    try { await this.r.lset(await this.at(key), index, this.enc(item)); } catch (e) {
      if (/out of range|no such key/i.test(String((e as Error)?.message))) throw new NotFoundError();
      throw e;
    }
  }
  async lrem(key: string, count: number, item: unknown) { return this.r.lrem(await this.at(key), count, this.enc(item)); }
  async ltrim(key: string, start: number, stop: number) { await this.r.ltrim(await this.at(key), start, stop); }
  async linsertBefore(key: string, pivot: unknown, item: unknown) {
    return (await this.r.linsert(await this.at(key), "BEFORE", this.enc(pivot), this.enc(item))) > 0;
  }
  async linsertAfter(key: string, pivot: unknown, item: unknown) {
    return (await this.r.linsert(await this.at(key), "AFTER", this.enc(pivot), this.enc(item))) > 0;
  }
}

export class SetOps extends Entries implements SetApi<any> {
  async sadd(key: string, ...members: unknown[]) {
    const k = await this.at(key);
    return members.length ? this.r.sadd(k, ...members.map(this.enc)) : 0;
  }
  async srem(key: string, ...members: unknown[]) {
    const k = await this.at(key);
    return members.length ? this.r.srem(k, ...members.map(this.enc)) : 0;
  }
  /** In a stable order (by encoded bytes); Redis promises none. */
  async smembers(key: string) { return (await this.r.smembersBuffer(await this.at(key))).sort(Buffer.compare).map(opt); }
  async sismember(key: string, member: unknown) { return (await this.r.sismember(await this.at(key), encodeValue(member))) === 1; }
  async scard(key: string) { return this.r.scard(await this.at(key)); }
}

const pairs = (flat: string[]): ZMember[] => {
  const out: ZMember[] = [];
  for (let i = 0; i + 1 < flat.length; i += 2) out.push({ m: flat[i], score: Number(flat[i + 1]) });
  return out;
};
const score = (n: number, m: string): string => {
  if (typeof n !== "number" || Number.isNaN(n)) throw new ValidationError([], `dopdb: the score of "${m}" is not a number`);
  return bound(n);
};

export class ZSetOps extends Entries implements ZSetApi {
  async zadd(key: string, scores: Record<string, number>) {
    const k = await this.at(key);
    const args = Object.entries(scores).flatMap(([m, s]) => [score(s, m), m]);
    return args.length ? Number(await this.r.zadd(k, ...args)) : 0;
  }
  async zrem(key: string, ...members: string[]) {
    const k = await this.at(key);
    return members.length ? this.r.zrem(k, ...members) : 0;
  }
  async zscore(key: string, member: string) { const s = await this.r.zscore(await this.at(key), member); return s === null ? null : Number(s); }
  async zcard(key: string) { return this.r.zcard(await this.at(key)); }
  async zcount(key: string, min = -Infinity, max = Infinity) { return this.r.zcount(await this.at(key), bound(min), bound(max)); }
  async zincrby(key: string, member: string, by: number) { return Number(await this.r.zincrby(await this.at(key), by, member)); }
  async zrange(key: string, start = 0, stop = -1) { return pairs(await this.r.zrange(await this.at(key), start, stop, "WITHSCORES")); }
  async zrevrange(key: string, start = 0, stop = -1) { return pairs(await this.r.zrevrange(await this.at(key), start, stop, "WITHSCORES")); }
  async zrangebyscore(key: string, min = -Infinity, max = Infinity) { return pairs(await this.r.zrangebyscore(await this.at(key), bound(min), bound(max), "WITHSCORES")); }
  async zrevrangebyscore(key: string, min = -Infinity, max = Infinity) { return pairs(await this.r.zrevrangebyscore(await this.at(key), bound(max), bound(min), "WITHSCORES")); }
  async zrank(key: string, member: string) { return this.r.zrank(await this.at(key), member); }
  async zrevrank(key: string, member: string) { return this.r.zrevrank(await this.at(key), member); }
  async zpopmin(key: string, count = 1) { return pairs(await this.r.zpopmin(await this.at(key), Math.max(count, 1))); }
  async zpopmax(key: string, count = 1) { return pairs(await this.r.zpopmax(await this.at(key), Math.max(count, 1))); }
  async zremrangebyrank(key: string, start: number, stop: number) { return this.r.zremrangebyrank(await this.at(key), start, stop); }
  async zremrangebyscore(key: string, min: number, max: number) { return this.r.zremrangebyscore(await this.at(key), bound(min), bound(max)); }
}

const OPS = { string: StringOps, list: ListOps, set: SetOps, zset: ZSetOps };

/** The commands of one entry collection. `owner` selects one caller's key space. */
export function entryOps(b: KvBackend, coll: Collection<any>, name: string, owner?: string): StringOps | ListOps | SetOps | ZSetOps {
  const kind = coll.opts.kind as Exclude<Kind, "hash">;
  return new OPS[kind](b, coll, name, kind, owner);
}

/** Server code's handle: the unowned entries, plus as(owner) for what one user sees. */
export function serverEntries(b: () => KvBackend, coll: Collection<any>, name: string): unknown {
  const ops = entryOps(b(), coll, name);
  return Object.assign(ops, {
    as(who: string | number): unknown {
      const id = identity(who);
      if (id === null) throw new Error("dopdb: as() needs a non-empty string or a number, the value of the owner claim");
      return entryOps(b(), coll, name, id);
    },
  });
}
