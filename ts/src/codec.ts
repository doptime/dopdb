// codec.ts — the storage format: canonical CBOR (RFC 8949), byte for byte what the Go
// engine writes.
//
// "Byte for byte" is the point. A set member and a unique-index slot ARE their bytes, so
// two encoders that disagree about 1.5 or about the order of two keys are two different
// databases. v0.2 used cbor-x here, which writes every float as a double, maps with a
// 16-bit length and, above 2^32, integers as floats: a millisecond timestamp written by
// this engine could not be read into a Go int64 at all, and neither engine's unique
// index saw the other's values.
//
// The rules: shortest integers and floats; map keys by encoded length, then bytes; an
// integral number is an integer; dates are tag 0, RFC 3339 in UTC, no trailing zeros.
// spec/vectors/codec.json pins them for both engines.
//
// Server-only: imported by server.ts, never by client.ts or index.ts.

type Doc = Record<string, unknown>;

// ---- encoding ---------------------------------------------------------------

const f32 = new Float32Array(1);
const u32 = new Uint32Array(f32.buffer);

/** The half-precision bits of a float32-exact number, or -1 when it does not fit. */
function halfBits(v: number): number {
  f32[0] = v;
  const bits = u32[0];
  const sign = (bits >>> 16) & 0x8000, exp = ((bits >>> 23) & 0xff) - 127, man = bits & 0x7fffff;
  if (exp === -127 && man === 0) return sign;
  if (exp >= -14 && exp <= 15 && (man & 0x1fff) === 0) return sign | ((exp + 15) << 10) | (man >>> 13);
  if (exp >= -24 && exp < -14) {
    const full = man | 0x800000, shift = 13 + (-14 - exp);
    if ((full & ((1 << shift) - 1)) === 0) return sign | (full >>> shift);
  }
  return -1;
}

class Writer {
  private buf = Buffer.allocUnsafe(512);
  private n = 0;

  private room(k: number): void {
    if (this.n + k <= this.buf.length) return;
    const next = Buffer.allocUnsafe(Math.max(this.buf.length * 2, this.n + k));
    this.buf.copy(next, 0, 0, this.n);
    this.buf = next;
  }
  private head(major: number, v: number): void {
    this.room(9);
    const m = major << 5;
    if (v < 24) this.buf[this.n++] = m | v;
    else if (v < 0x100) { this.buf[this.n++] = m | 24; this.buf[this.n++] = v; }
    else if (v < 0x10000) { this.buf[this.n++] = m | 25; this.n = this.buf.writeUInt16BE(v, this.n); }
    else if (v < 0x100000000) { this.buf[this.n++] = m | 26; this.n = this.buf.writeUInt32BE(v, this.n); }
    else { this.buf[this.n++] = m | 27; this.n = this.buf.writeBigUInt64BE(BigInt(v), this.n); }
  }
  private text(s: string): void {
    const len = Buffer.byteLength(s);
    this.head(3, len);
    this.room(len);
    this.n += this.buf.write(s, this.n, len, "utf8");
  }
  private float(v: number): void {
    this.room(9);
    if (Number.isNaN(v)) { this.buf[this.n++] = 0xf9; this.n = this.buf.writeUInt16BE(0x7e00, this.n); return; }
    if (!Number.isFinite(v)) { this.buf[this.n++] = 0xf9; this.n = this.buf.writeUInt16BE(v > 0 ? 0x7c00 : 0xfc00, this.n); return; }
    if (Math.fround(v) === v) {
      const h = halfBits(v);
      if (h >= 0) { this.buf[this.n++] = 0xf9; this.n = this.buf.writeUInt16BE(h, this.n); }
      else { this.buf[this.n++] = 0xfa; this.n = this.buf.writeFloatBE(v, this.n); }
      return;
    }
    this.buf[this.n++] = 0xfb;
    this.n = this.buf.writeDoubleBE(v, this.n);
  }
  put(v: unknown, depth = 0): void {
    if (depth > 64) throw new RangeError("dopdb: value nested too deeply");
    switch (typeof v) {
      case "string": return this.text(v);
      case "number":
        if (Number.isSafeInteger(v)) return v < 0 ? this.head(1, -1 - v) : this.head(0, v);
        return this.float(v);
      case "boolean": this.room(1); this.buf[this.n++] = v ? 0xf5 : 0xf4; return;
      case "bigint": {
        if (v >= -9007199254740991n && v <= 9007199254740991n) return this.put(Number(v), depth);
        const mag = v < 0n ? -1n - v : v;
        if (mag > 0xffffffffffffffffn) throw new RangeError("dopdb: integer does not fit in 64 bits");
        this.room(9);
        this.buf[this.n++] = v < 0n ? 0x3b : 0x1b;
        this.n = this.buf.writeBigUInt64BE(mag, this.n);
        return;
      }
      case "object": break;
      default: this.room(1); this.buf[this.n++] = 0xf6; return; // undefined and the like
    }
    if (v === null) { this.room(1); this.buf[this.n++] = 0xf6; return; }
    if (Array.isArray(v)) {
      this.head(4, v.length);
      for (const e of v) this.put(e, depth + 1);
      return;
    }
    if (v instanceof Date) {
      if (Number.isNaN(v.getTime())) throw new RangeError("dopdb: invalid date");
      this.room(1);
      this.buf[this.n++] = 0xc0;
      return this.text(v.toISOString().replace(/\.?0+Z$/, "Z"));
    }
    if (v instanceof Uint8Array) {
      this.head(2, v.length);
      this.room(v.length);
      this.buf.set(v, this.n);
      this.n += v.length;
      return;
    }
    const src = v as Doc;
    const keys = Object.keys(src).filter((k) => src[k] !== undefined);
    if (keys.length > 1) sortKeys(keys);
    this.head(5, keys.length);
    for (const k of keys) { this.text(k); this.put(src[k], depth + 1); }
  }
  done(): Buffer { return Buffer.from(this.buf.subarray(0, this.n)); }
}

const ASCII = /^[\x00-\x7f]*$/;

/** Canonical key order: encoded length first, then bytes. */
function sortKeys(keys: string[]): void {
  if (keys.every((k) => ASCII.test(k))) {
    keys.sort((a, b) => a.length - b.length || (a < b ? -1 : a > b ? 1 : 0));
    return;
  }
  const enc = new Map(keys.map((k) => [k, Buffer.from(k)]));
  keys.sort((a, b) => enc.get(a)!.length - enc.get(b)!.length || Buffer.compare(enc.get(a)!, enc.get(b)!));
}

/** Encode a value to its stored representation. */
export function encodeValue(v: unknown): Buffer {
  const w = new Writer();
  w.put(v);
  return w.done();
}

/** The hash field that claims a value in a unique index. null for an absent value:
 * a missing field claims nothing (sparse behaviour). */
export function uniqueSlot(v: unknown): Buffer | null {
  return v === undefined || v === null ? null : encodeValue(v);
}

// ---- decoding ---------------------------------------------------------------

const bad = (): never => { throw new RangeError("dopdb: malformed document"); };

// The head of the last item read: [major, info, argument]. Module-level scalars, not an
// object per item — this runs once per field of every document of a scan.
let hMajor = 0, hInfo = 0, hArg = 0;

function readHead(b: Uint8Array, i: number): number {
  if (i >= b.length) bad();
  const c = b[i++];
  hMajor = c >> 5; hInfo = c & 31;
  if (hInfo < 24) { hArg = hInfo; return i; }
  if (hInfo === 31) { hArg = 0; return i; }
  if (hInfo > 27) bad();
  const n = 1 << (hInfo - 24);
  if (i + n > b.length) bad();
  let v = 0;
  for (let k = 0; k < n; k++) v = v * 256 + b[i + k];
  hArg = v;
  return i + n;
}

function text(b: Buffer, from: number, to: number): string {
  if (to > b.length) bad();
  if (to - from < 16) { // short ASCII strings: faster than crossing into C++
    let s = "";
    for (let i = from; i < to; i++) {
      if (b[i] > 0x7f) return b.toString("utf8", from, to);
      s += String.fromCharCode(b[i]);
    }
    return s;
  }
  return b.toString("utf8", from, to);
}

class Reader {
  i = 0;
  constructor(private readonly b: Buffer) {}

  private more(info: number, count: number, done: number): boolean {
    if (info !== 31) return done < count;
    if (this.i >= this.b.length) bad();
    if (this.b[this.i] !== 0xff) return true;
    this.i++;
    return false;
  }
  private chunks(major: number): Buffer {
    const parts: Buffer[] = [];
    while (this.more(31, 0, 0)) {
      this.i = readHead(this.b, this.i);
      if (hMajor !== major || hInfo === 31 || this.i + hArg > this.b.length) bad();
      parts.push(this.b.subarray(this.i, this.i + hArg));
      this.i += hArg;
    }
    return Buffer.concat(parts);
  }
  value(depth = 0): unknown {
    if (depth > 64) bad();
    const b = this.b, at = this.i;
    this.i = readHead(b, this.i);
    const info = hInfo, arg = hArg;
    switch (hMajor) {
      case 0: return arg <= Number.MAX_SAFE_INTEGER ? arg : b.readBigUInt64BE(at + 1);
      case 1: return arg < Number.MAX_SAFE_INTEGER ? -1 - arg : -1n - b.readBigUInt64BE(at + 1);
      case 2: {
        if (info === 31) return new Uint8Array(this.chunks(2));
        if (this.i + arg > b.length) bad();
        return new Uint8Array(b.subarray(this.i, (this.i += arg)));
      }
      case 3:
        if (info === 31) return this.chunks(3).toString("utf8");
        return text(b, this.i, (this.i += arg));
      case 4: {
        const out: unknown[] = [];
        for (let n = 0; this.more(info, arg, n); n++) out.push(this.value(depth + 1));
        return out;
      }
      case 5: {
        const out: Doc = {};
        for (let n = 0; this.more(info, arg, n); n++) {
          const k = this.value(depth + 1);
          if (typeof k !== "string") bad();
          setOwn(out, k as string, this.value(depth + 1));
        }
        return out;
      }
      case 6: {
        const v = this.value(depth + 1);
        if (arg === 0 && typeof v === "string") return new Date(v);
        if (arg === 1 && typeof v === "number") return new Date(v * 1000);
        return v;
      }
    }
    switch (info) {
      case 20: return false;
      case 21: return true;
      case 22: case 23: return null;
      case 25: return half(arg);
      case 26: return b.readFloatBE(at + 1);
      case 27: return b.readDoubleBE(at + 1);
    }
    return bad();
  }
}

/** A field named "__proto__" is data; assigning it would replace the prototype. */
function setOwn(o: Doc, k: string, v: unknown): void {
  if (k === "__proto__") Object.defineProperty(o, k, { value: v, enumerable: true, configurable: true, writable: true });
  else o[k] = v;
}

function half(h: number): number {
  const sign = h & 0x8000 ? -1 : 1, exp = (h >> 10) & 31, man = h & 1023;
  if (exp === 0) return sign * man * 2 ** -24;
  if (exp === 31) return man ? NaN : sign * Infinity;
  return sign * (1024 + man) * 2 ** (exp - 25);
}

const asBuffer = (b: Uint8Array): Buffer => (Buffer.isBuffer(b) ? b : Buffer.from(b.buffer, b.byteOffset, b.byteLength));

/** Decode stored bytes back into a value. */
export function decodeValue(b: Uint8Array): unknown {
  const r = new Reader(asBuffer(b));
  const v = r.value();
  if (r.i !== b.length) bad();
  return v;
}

/** Decode a stored document. */
export function decodeDoc(b: Uint8Array): Doc {
  if (b.length === 0) return {};
  const v = decodeValue(b);
  return v && typeof v === "object" && !Array.isArray(v) && !(v instanceof Date) && !(v instanceof Uint8Array) ? (v as Doc) : {};
}

// ---- lazy access ------------------------------------------------------------
//
// A scan looks at one or two fields of each document. CBOR items carry their length, so
// the rest can be stepped over instead of decoded; this is most of what makes `find` on a
// large collection fast. Anything unusual falls back to the full decoder.

/** The index just past the item at i, or -1 for a shape left to the full decoder. */
function skip(b: Uint8Array, i: number, depth: number): number {
  if (depth > 64) return -1;
  i = readHead(b, i);
  const major = hMajor, info = hInfo;
  let arg = hArg;
  if (info === 31) return -1;
  switch (major) {
    case 0: case 1: case 7: return i;
    case 2: case 3: return i + arg <= b.length ? i + arg : -1;
    case 5: arg *= 2; break;
    case 6: arg = 1; break;
  }
  if (arg > b.length) return -1;
  for (; arg > 0 && i >= 0; arg--) i = skip(b, i, depth + 1);
  return i;
}

/** Decodes a fixed set of top-level fields out of many documents. */
export class Picker {
  private readonly keys: Buffer[];
  constructor(private readonly names: readonly string[]) {
    this.keys = names.map((n) => encodeValue(n)); // header included: one comparison
  }
  /** The byte range of each wanted field ([from, to) pairs, -1 when absent); null when
   * the document needs the full decoder. */
  ranges(raw: Buffer): number[] | null {
    const out = new Array<number>(this.keys.length * 2).fill(-1);
    let left = this.keys.length;
    let i = readHead(raw, 0);
    if (hMajor !== 5 || hInfo === 31) return null;
    for (let n = hArg; n > 0 && left > 0; n--) {
      const start = i;
      i = readHead(raw, i);
      if ((hMajor as number) !== 3 || hInfo === 31) return null;
      const from = i + hArg;
      let hit = -1;
      next: for (let k = 0; k < this.keys.length; k++) {
        const key = this.keys[k];
        if (key.length !== from - start || out[2 * k] >= 0) continue;
        for (let j = key.length - 1; j >= 0; j--) if (raw[start + j] !== key[j]) continue next;
        hit = k;
        break;
      }
      const to = skip(raw, from, 0);
      if (to < 0) return null;
      if (hit >= 0) { out[2 * hit] = from; out[2 * hit + 1] = to; left--; }
      i = to;
    }
    return out;
  }
  pick(raw: Buffer): Doc {
    const out: Doc = {};
    if (this.keys.length === 0) return out;
    const r = this.ranges(raw);
    if (!r) return decodeDoc(raw);
    for (let k = 0; k < this.names.length; k++) {
      if (r[2 * k] >= 0) setOwn(out, this.names[k], decodeValue(raw.subarray(r[2 * k], r[2 * k + 1])));
    }
    return out;
  }
}

/** Replace the value at a dot path inside an encoded document, leaving every other byte
 * alone: what this engine cannot represent (a nanosecond timestamp) must survive an
 * increment beside it. null when the path is absent or not all maps. */
export function spliceValue(raw: Buffer, path: string, next: (old: unknown) => unknown): Buffer | null {
  let base = 0, sub = raw;
  const parts = path.split(".");
  for (let n = 0; n < parts.length; n++) {
    if (sub.length === 0 || sub[0] >> 5 !== 5) return null;
    const r = new Picker([parts[n]]).ranges(sub);
    if (!r || r[0] < 0) return null;
    base += r[0];
    sub = sub.subarray(r[0], r[1]);
  }
  return Buffer.concat([raw.subarray(0, base), encodeValue(next(decodeValue(sub))), raw.subarray(base + sub.length)]);
}

// ---- JSON output ------------------------------------------------------------

const MARK = `\u0001${Math.random().toString(36).slice(2)}:`;
const MARKED = new RegExp(`"\\\\u0001${MARK.slice(1)}(-?\\d+)"`, "g");

/** JSON for a response. A 64-bit integer is printed exactly and bytes as base64, both
 * as Go prints them; plain JSON.stringify throws on the first and mangles the second. */
export function toJSON(v: unknown): string {
  let big = false;
  const s = JSON.stringify(v ?? null, (_k, x) => {
    if (typeof x === "bigint") { big = true; return MARK + x.toString(); }
    if (x instanceof Uint8Array) return Buffer.from(x).toString("base64");
    return x;
  });
  return big ? s.replace(MARKED, "$1") : s;
}
