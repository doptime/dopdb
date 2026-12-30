// query.ts — the query engine, the twin of Go's query.go.
//
// KVRocks cannot query by content, so filters, sorts and projections run here, over the
// fields of each document that the query names (codec.ts Picker). spec/vectors/query.json
// is the dialect as data; both engines run every line of it.
//
//   - Sorting orders different types by typeRank, so it is total. A FILTER does not
//     compare across types: {age: {$gt: 5}} is about numbers, and a document whose age
//     is a string does not match.
//   - Strings order by their UTF-8 bytes, as in Go. (JavaScript's own < orders UTF-16
//     units and puts an emoji before U+FF01.)

import type { Filter } from "./sanitize.js";
import { compileRegex, MAX_PATTERN, type Matcher } from "./regex.js";
import { toDate } from "./schema.js";

export type Doc = Record<string, unknown>;

const isObj = (v: unknown): v is Doc => v !== null && typeof v === "object" && !Array.isArray(v) && !(v instanceof Date) && !(v instanceof Uint8Array);

/** The ids a filter restricts itself to, by {_id: "a"}, {_id: {$eq: "a"}} or
 * {_id: {$in: [...]}} at the top level or under $and; null when it does not. An id is
 * always a string, so other values in the list cannot match and are left out. */
export function idsIn(filter: Filter): string[] | null {
  const c = Object.hasOwn(filter, "_id") ? filter._id : undefined;
  if (typeof c === "string") return [c];
  if (isObj(c)) {
    if (typeof c.$eq === "string") return [c.$eq];
    if (Array.isArray(c.$in)) return [...new Set(c.$in.filter((v): v is string => typeof v === "string"))];
  }
  for (const s of Array.isArray(filter.$and) ? filter.$and : []) {
    const ids = isObj(s) ? idsIn(s as Filter) : null;
    if (ids) return ids;
  }
  return null;
}

/** Does doc satisfy filter? An operator the engine does not implement matches
 * NOTHING — an unknown filter must never widen a result set. */
export function matchFilter(doc: Doc, filter: Filter): boolean {
  for (const [k, cond] of Object.entries(filter as Doc)) {
    switch (k) {
      case "$and": {
        if (!Array.isArray(cond)) return false;
        for (const s of cond) if (!isObj(s) || !matchFilter(doc, s as Filter)) return false;
        break;
      }
      case "$or": {
        if (!Array.isArray(cond)) return false;
        if (!cond.some((s) => isObj(s) && matchFilter(doc, s as Filter))) return false;
        break;
      }
      case "$nor": {
        if (!Array.isArray(cond)) return false;
        if (cond.some((s) => isObj(s) && matchFilter(doc, s as Filter))) return false;
        break;
      }
      default: {
        if (k.startsWith("$")) return false; // top-level operator outside the logical set
        if (!matchField(doc, k, cond)) return false;
      }
    }
  }
  return true;
}

/** An operator document is a map whose keys ALL start with '$'. A map with plain
 * keys is an embedded-document equality comparison. */
function operatorDoc(cond: unknown): Doc | null {
  if (!isObj(cond)) return null;
  const keys = Object.keys(cond);
  if (keys.length === 0) return null;
  return keys.every((k) => k.startsWith("$")) ? cond : null;
}

function matchField(doc: Doc, path: string, cond: unknown): boolean {
  const [val, present] = lookupPath(doc, path);
  const ops = operatorDoc(cond);
  if (ops) return matchOperators(val, present, ops);
  return valueMatches(val, present, cond);
}

function matchOperators(val: unknown, present: boolean, ops: Doc): boolean {
  if ("$regex" in ops) {
    const opts = typeof ops.$options === "string" ? ops.$options : "";
    if (!matchRegex(val, present, ops.$regex, opts)) return false;
  }
  for (const [op, arg] of Object.entries(ops)) {
    switch (op) {
      case "$regex":
      case "$options":
        break; // handled above
      case "$eq":
        if (!valueMatches(val, present, arg)) return false;
        break;
      case "$ne":
        if (valueMatches(val, present, arg)) return false;
        break;
      case "$gt":
      case "$gte":
      case "$lt":
      case "$lte":
        if (!matchCompare(val, present, op, arg)) return false;
        break;
      case "$in":
        if (!matchIn(val, present, arg)) return false;
        break;
      case "$nin":
        if (matchIn(val, present, arg)) return false;
        break;
      case "$exists":
        if (typeof arg !== "boolean" || present !== arg) return false;
        break;
      case "$type":
        if (!present || !matchType(val, arg)) return false;
        break;
      case "$size":
        if (!present || !Array.isArray(val) || typeof arg !== "number" || val.length !== arg) return false;
        break;
      case "$all": {
        if (!present || !Array.isArray(arg)) return false;
        for (const w of arg) if (!valueMatches(val, true, w)) return false;
        break;
      }
      case "$elemMatch": {
        if (!present || !isObj(arg) || !Array.isArray(val)) return false;
        const sub = arg as Filter;
        const scalarOps: Doc = {};
        for (const [k, v] of Object.entries(sub as Doc)) if (k.startsWith("$")) scalarOps[k] = v;
        const hit = val.some((e) =>
          isObj(e) ? matchFilter(e, sub) : matchOperators(e, true, scalarOps),
        );
        if (!hit) return false;
        break;
      }
      case "$mod": {
        if (!present || !Array.isArray(arg) || arg.length !== 2) return false;
        const [div, rem] = arg as [unknown, unknown];
        if (typeof div !== "number" || typeof rem !== "number" || Math.trunc(div) === 0) return false;
        if (typeof val !== "number" && typeof val !== "bigint") return false;
        if (Math.trunc(Number(val)) % Math.trunc(div) !== rem) return false;
        break;
      }
      case "$not": {
        const sub = operatorDoc(arg);
        if (!sub) return false;
        if (matchOperators(val, present, sub)) return false;
        break;
      }
      default:
        return false; // outside the allowlist: never matches
    }
  }
  return true;
}

/** Equality with array semantics: a field holding an array matches if the array
 * itself equals the operand OR any element does. */
function valueMatches(val: unknown, present: boolean, want: unknown): boolean {
  if (!present) return want === null || want === undefined;
  if (equalValues(val, want)) return true;
  if (Array.isArray(val)) return val.some((e) => equalValues(e, want));
  return false;
}

function matchCompare(val: unknown, present: boolean, op: string, arg: unknown): boolean {
  if (!present) return false;
  const test = (v: unknown): boolean => {
    // JSON has no date type, so a filter spells one as a string
    const x = v instanceof Date ? toDate(arg) ?? arg : arg;
    if (typeRank(v) !== typeRank(x)) return false;
    const c = compareValues(v, x);
    if (c === null) return false;
    if (op === "$gt") return c > 0;
    if (op === "$gte") return c >= 0;
    if (op === "$lt") return c < 0;
    return c <= 0;
  };
  if (test(val)) return true;
  return Array.isArray(val) && val.some(test);
}

function matchIn(val: unknown, present: boolean, arg: unknown): boolean {
  if (!Array.isArray(arg)) return false;
  return arg.some((w) => valueMatches(val, present, w));
}

const regexCache = new Map<string, Matcher | null>();

/** Compile a filter pattern once, not once per document. null = not a valid pattern. */
export function regexFor(pattern: string, flags: string): Matcher | null {
  const key = `${flags}\u0000${pattern}`;
  const hit = regexCache.get(key);
  if (hit !== undefined) return hit;
  let re: Matcher | null = null;
  if (new TextEncoder().encode(pattern).length <= MAX_PATTERN) {
    try { re = compileRegex(pattern, flags); } catch { re = null; }
  }
  if (regexCache.size >= 1000) regexCache.clear(); // patterns come from callers: stay bounded
  regexCache.set(key, re);
  return re;
}

function matchRegex(val: unknown, present: boolean, pattern: unknown, opts: string): boolean {
  if (!present || typeof pattern !== "string") return false;
  const re = regexFor(pattern, opts);
  if (re === null) return false;
  const test = (v: unknown) => typeof v === "string" && re.test(v);
  if (test(val)) return true;
  return Array.isArray(val) && val.some(test);
}

/** $type accepts the JSON-flavoured names dopdb's wire protocol uses. Mongo's
 * numeric BSON type codes have no meaning here and are rejected. */
function matchType(val: unknown, arg: unknown): boolean {
  if (typeof arg !== "string") return false;
  const got = typeName(val);
  switch (arg.toLowerCase()) {
    case "number": case "double": case "int": case "long": case "decimal":
      return got === "number";
    case "bool": case "boolean": return got === "bool";
    case "string": return got === "string";
    case "array": return got === "array";
    case "object": return got === "object";
    case "null": return got === "null";
    case "date": case "timestamp": return got === "date";
    default: return false;
  }
}

function typeName(v: unknown): string {
  if (v === null || v === undefined) return "null";
  if (typeof v === "boolean") return "bool";
  if (typeof v === "number" || typeof v === "bigint") return "number";
  if (typeof v === "string") return "string";
  if (v instanceof Uint8Array) return "unknown";
  if (Array.isArray(v)) return "array";
  if (v instanceof Date) return "date";
  if (typeof v === "object") return "object";
  return "unknown";
}

// ---- field access -----------------------------------------------------------

/** Resolve a dot path, traversing intermediate arrays the way the previous
 * engine did: "tags.name" against {tags:[{name:"a"}]} yields ["a"]. */
export function lookupPath(doc: Doc, path: string): [unknown, boolean] {
  const parts = path.split(".");
  let cur: unknown = doc;
  for (let i = 0; i < parts.length; i++) {
    const p = parts[i];
    if (Array.isArray(cur)) {
      const out: unknown[] = [];
      for (const e of cur) if (isObj(e) && Object.hasOwn(e, p)) out.push(e[p]);
      if (out.length === 0) return [undefined, false];
      if (i === parts.length - 1) return [out, true];
      cur = out;
      continue;
    }
    if (isObj(cur)) {
      if (!Object.hasOwn(cur, p)) return [undefined, false];
      cur = cur[p];
      continue;
    }
    return [undefined, false];
  }
  return [cur, true];
}

// ---- value comparison -------------------------------------------------------

/** A total order across types, so sorting a heterogeneous field is deterministic.
 * This is dopdb's own ordering (matching Go's typeRank), not BSON's. */
function typeRank(v: unknown): number {
  if (v === null || v === undefined) return 0;
  if (typeof v === "number" || typeof v === "bigint") return 1;
  if (typeof v === "string") return 2;
  if (typeof v === "boolean") return 3;
  if (v instanceof Date) return 4;
  if (Array.isArray(v)) return 5;
  if (v instanceof Uint8Array) return 7;
  if (typeof v === "object") return 6;
  return 7;
}

/** Order two strings by code point, which is the order of their UTF-8 bytes. */
export function compareText(a: string, b: string): number {
  if (a === b) return 0;
  const n = Math.min(a.length, b.length);
  for (let i = 0; i < n; i++) {
    let x = a.charCodeAt(i), y = b.charCodeAt(i);
    if (x === y) continue;
    // surrogates (code points above U+FFFF) sort after everything else
    if (x >= 0xd800 && y >= 0xd800) {
      x += x >= 0xe000 ? -0x800 : 0x2000;
      y += y >= 0xe000 ? -0x800 : 0x2000;
    }
    return x < y ? -1 : 1;
  }
  return a.length < b.length ? -1 : 1;
}

/** -1 / 0 / +1, or null when the two values are not comparable. */
export function compareValues(a: unknown, b: unknown): number | null {
  const ra = typeRank(a), rb = typeRank(b);
  if (ra !== rb) return ra < rb ? -1 : 1;
  switch (ra) {
    case 0: return 0;
    case 1: {
      const x = a as number | bigint, y = b as number | bigint; // mixed compares exactly
      return x < y ? -1 : x > y ? 1 : 0;
    }
    case 2: return compareText(a as string, b as string);
    case 3: {
      const x = a as boolean, y = b as boolean;
      return x === y ? 0 : x ? 1 : -1;
    }
    case 4: {
      const x = (a as Date).getTime(), y = (b as Date).getTime();
      return x < y ? -1 : x > y ? 1 : 0;
    }
    default:
      return equalValues(a, b) ? 0 : null;
  }
}

/** Deep equality, with Date/ISO-string coercion so a JSON filter can match a
 * stored timestamp. */
export function equalValues(a: unknown, b: unknown): boolean {
  if (a === null || a === undefined || b === null || b === undefined) {
    return (a ?? null) === (b ?? null);
  }
  if (a instanceof Date) {
    const d = toDate(b);
    return d !== null && a.getTime() === d.getTime();
  }
  // eslint-disable-next-line eqeqeq -- 5n == 5 is the comparison wanted here
  if (typeof a === "bigint" || typeof b === "bigint") return typeRank(a) === 1 && typeRank(b) === 1 && (a as bigint) == (b as bigint);
  if (typeof a === "number" || typeof a === "string" || typeof a === "boolean") return a === b;
  if (Array.isArray(a)) {
    if (!Array.isArray(b) || a.length !== b.length) return false;
    return a.every((x, i) => equalValues(x, b[i]));
  }
  if (isObj(a)) {
    if (!isObj(b)) return false;
    const ka = Object.keys(a), kb = Object.keys(b);
    if (ka.length !== kb.length) return false;
    return ka.every((k) => Object.hasOwn(b, k) && equalValues(a[k], b[k]));
  }
  return false;
}

// ---- result shaping ---------------------------------------------------------

export interface SortKey { field: string; asc: boolean }

/** Turn an unordered sort map into ordered directives. Object key order is not a
 * contract, so field names are sorted first to keep a multi-key sort at least
 * deterministic across both engines. */
export function sortKeysFromMap(sort: Record<string, unknown>): SortKey[] {
  return Object.keys(sort).sort(compareText).map((field) => {
    const v = sort[field];
    const asc = typeof v === "number" ? v >= 0 : v !== false;
    return { field, asc };
  });
}

/** One candidate document of a scan: its id, the fields decoded so far, its bytes. */
export interface Row { id: string; doc: Doc; raw: Buffer }

/** Order by the requested keys, with the id as the final tiebreak, so the order is total
 * and does not depend on the server's iteration. */
export function compareRows(a: Row, b: Row, keys: readonly SortKey[]): number {
  for (const k of keys) {
    const x = k.field === "_id" ? a.id : lookupPath(a.doc, k.field)[0];
    const y = k.field === "_id" ? b.id : lookupPath(b.doc, k.field)[0];
    const c = compareValues(x, y);
    if (c === null || c === 0) continue;
    return k.asc ? c : -c;
  }
  return compareText(a.id, b.id);
}

/** Collects matches: the best n when the query has a limit (O(n) memory, O(log n) per
 * row), all of them when n is 0, and each id once — HSCAN may repeat an element while the
 * server resizes the hash. */
export class Keeper {
  private readonly rows: Row[] = [];
  private readonly seen = new Set<string>();
  constructor(private readonly n: number, private readonly keys: readonly SortKey[]) {}

  /** rows[i] sorts after rows[j], and so is further from the answer. */
  private worse(i: number, j: number): boolean { return compareRows(this.rows[i], this.rows[j], this.keys) > 0; }
  private swap(i: number, j: number): void { [this.rows[i], this.rows[j]] = [this.rows[j], this.rows[i]]; }

  push(r: Row): void {
    if (this.seen.has(r.id)) return;
    this.seen.add(r.id);
    this.rows.push(r);
    if (this.n === 0) return;
    // a max-heap: the worst retained row at the root, so that is the one evicted
    for (let i = this.rows.length - 1; i > 0; ) {
      const p = (i - 1) >> 1;
      if (!this.worse(i, p)) break;
      this.swap(i, p);
      i = p;
    }
    if (this.rows.length > this.n) this.popWorst();
  }
  private popWorst(): void {
    this.rows[0] = this.rows[this.rows.length - 1];
    this.rows.pop();
    for (let i = 0; ; ) {
      const l = 2 * i + 1, r = l + 1;
      let worst = i;
      if (l < this.rows.length && this.worse(l, worst)) worst = l;
      if (r < this.rows.length && this.worse(r, worst)) worst = r;
      if (worst === i) return;
      this.swap(i, worst);
      i = worst;
    }
  }
  sorted(): Row[] { return this.rows.sort((a, b) => compareRows(a, b, this.keys)); }
}

/** The top-level fields a filter and a sort look at — all a scan has to decode. */
export function filterFields(filter: Filter, keys: readonly SortKey[] = []): string[] {
  const out = new Set<string>();
  const add = (path: string): void => { const name = path.split(".", 1)[0]; if (name !== "_id") out.add(name); };
  const walk = (f: Doc): void => {
    for (const [k, v] of Object.entries(f)) {
      if (!k.startsWith("$")) add(k);
      else if (Array.isArray(v)) for (const s of v) if (isObj(s)) walk(s);
    }
  };
  walk(filter as Doc);
  for (const k of keys) add(k.field);
  return [...out];
}

const truthyProj = (v: unknown): boolean => (typeof v === "boolean" ? v : typeof v === "number" ? v !== 0 : false);

/** Include mode and exclude mode are mutually exclusive; _id follows its own flag
 * and is included by default in include mode. */
export function applyProjection(doc: Doc, proj: Record<string, unknown>): Doc {
  const include = Object.entries(proj).some(([k, v]) => k !== "_id" && truthyProj(v));
  if (include) {
    const out: Doc = {};
    for (const [k, v] of Object.entries(proj)) {
      if (k === "_id" || !truthyProj(v)) continue;
      const [val, present] = lookupPath(doc, k);
      if (present) setPath(out, k, val);
    }
    if (!("_id" in proj) || truthyProj(proj._id)) {
      if ("_id" in doc) out._id = doc._id;
    }
    return out;
  }
  const out: Doc = { ...doc };
  for (const [k, v] of Object.entries(proj)) if (!truthyProj(v)) delete out[k];
  return out;
}

/** Set a dot path in a document about to be stored. False when that would replace
 * something that is not an object. */
export function setPathStrict(dst: Doc, path: string, val: unknown): boolean {
  const parts = path.split(".");
  let cur = dst;
  for (const p of parts.slice(0, -1)) {
    const next = Object.hasOwn(cur, p) ? cur[p] : undefined;
    if (isObj(next)) { cur = next; continue; }
    if (next !== undefined && next !== null) return false;
    cur = cur[p] = {} as Doc;
  }
  cur[parts[parts.length - 1]] = val;
  return true;
}

export function setPath(dst: Doc, path: string, val: unknown): void {
  const parts = path.split(".");
  let cur = dst;
  for (let i = 0; i < parts.length; i++) {
    if (i === parts.length - 1) { cur[parts[i]] = val; return; }
    let next = cur[parts[i]];
    if (!isObj(next)) { next = {}; cur[parts[i]] = next; }
    cur = next as Doc;
  }
}
