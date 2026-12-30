// regex.ts — a regular-expression matcher that cannot be made slow.
//
// `find` runs a caller-supplied $regex against every document, on the event loop every
// other request shares. JavaScript's own engine backtracks: /^(a|a)*$/ on 28 characters
// blocked the whole process for 2.3 s, and v0.2's guard (a regex looking for nested
// quantifiers) did not recognise it. No such guard can be complete.
//
// So this engine does what Go's does: parse the pattern, compile it to a small program,
// and run every alternative in step over the text. The work is bounded by
// pattern x text, whatever the pattern. The price is Go's price too: no lookaround and no
// backreferences. Both engines therefore accept the same patterns and give the same
// answer (spec/vectors/query.json).
//
// Supported: literals, . [] [^] (?:) () (?P<n>) (?<n>) (?flags) (?flags:) | * + ? {n,m}, lazy
// variants, ^ $ \A \z \b \B, \d \w \s and their complements, \p{..}, \xHH \x{H..}, flags i m s.

type Node =
  | { t: "set"; test: (c: number) => boolean }
  | { t: "assert"; k: Assertion }
  | { t: "cat"; xs: Node[] }
  | { t: "alt"; xs: Node[] }
  | { t: "rep"; x: Node; min: number; max: number };
type Assertion = "bol" | "eol" | "bot" | "eot" | "wb" | "nwb";
interface Flags { i: boolean; m: boolean; s: boolean }

export const MAX_PATTERN = 512;
const MAX_REPEAT = 1000;
const MAX_PROGRAM = 20_000;

const err = (m: string): never => { throw new SyntaxError(m); };
const word = (c: number): boolean => (c >= 48 && c <= 57) || (c >= 65 && c <= 90) || c === 95 || (c >= 97 && c <= 122);
const digit = (c: number): boolean => c >= 48 && c <= 57;
const space = (c: number): boolean => c === 32 || (c >= 9 && c <= 13 && c !== 11);
const other = (f: (c: number) => boolean) => (c: number): boolean => !f(c);

/** Every code point that equals c when case is ignored. */
function foldsOf(c: number): number[] {
  const s = String.fromCodePoint(c), out = [c];
  for (const v of [s.toLowerCase(), s.toUpperCase()]) if ([...v].length === 1) out.push(v.codePointAt(0)!);
  return out;
}
function fold(f: (c: number) => boolean): (c: number) => boolean {
  return (c) => f(c) || foldsOf(c).some(f);
}

class Parser {
  private readonly s: number[];
  private i = 0;
  private depth = 0;
  constructor(pattern: string, private f: Flags) { this.s = Array.from(pattern, (x) => x.codePointAt(0)!); }

  parse(): Node {
    const n = this.alt();
    if (this.i < this.s.length) err("unmatched )");
    return n;
  }
  private peek(ch: string): boolean { return this.s[this.i] === ch.charCodeAt(0); }
  private eat(ch: string): boolean { if (!this.peek(ch)) return false; this.i++; return true; }

  private alt(): Node {
    const xs = [this.cat()];
    while (this.eat("|")) xs.push(this.cat());
    return xs.length === 1 ? xs[0] : { t: "alt", xs };
  }
  private cat(): Node {
    const xs: Node[] = [];
    while (this.i < this.s.length && !this.peek("|") && !this.peek(")")) {
      const at = this.i;
      const x = this.atom();
      if (x) xs.push(this.quantified(x, at));
    }
    return { t: "cat", xs };
  }
  private quantified(x: Node, at: number): Node {
    let seen = false;
    for (;;) {
      let min: number, max: number;
      if (this.eat("*")) [min, max] = [0, Infinity];
      else if (this.eat("+")) [min, max] = [1, Infinity];
      else if (this.eat("?")) [min, max] = [0, 1];
      else if (this.peek("{")) {
        const m = /^\{(\d+)(,(\d*))?\}/.exec(String.fromCodePoint(...this.s.slice(this.i, this.i + 12)));
        if (!m) return x; // a literal brace, as in Go
        min = Number(m[1]);
        max = m[2] === undefined ? min : m[3] === "" ? Infinity : Number(m[3]);
        if (min > MAX_REPEAT || (max !== Infinity && max > MAX_REPEAT) || max < min) err("bad repeat count");
        this.i += m[0].length;
      } else return x;
      if (seen) err("invalid nested repetition operator");
      seen = true;
      this.eat("?"); // laziness changes which match is found, not whether there is one
      x = { t: "rep", x, min, max };
      void at;
    }
  }
  private set(test: (c: number) => boolean): Node { return { t: "set", test: this.f.i ? fold(test) : test }; }
  private literal(c: number): Node {
    if (!this.f.i) return { t: "set", test: (x) => x === c };
    const all = new Set(foldsOf(c));
    return { t: "set", test: (x) => all.has(x) || foldsOf(x).includes(c) };
  }
  private atom(): Node | null {
    const c = this.s[this.i++];
    switch (String.fromCodePoint(c)) {
      case "*": case "+": case "?": return err("missing argument to repetition operator");
      case ".": { const s = this.f.s; return { t: "set", test: s ? () => true : (x) => x !== 10 }; }
      case "^": return { t: "assert", k: this.f.m ? "bol" : "bot" };
      case "$": return { t: "assert", k: this.f.m ? "eol" : "eot" };
      case "(": return this.group();
      case "[": return this.klass();
      case "\\": return this.escape();
    }
    return this.literal(c);
  }
  private group(): Node | null {
    if (++this.depth > 200) err("nested too deeply");
    const saved = { ...this.f };
    if (this.eat("?")) {
      const rest = String.fromCodePoint(...this.s.slice(this.i, this.i + 64));
      const name = /^P?<([A-Za-z_][A-Za-z0-9_]*)>/.exec(rest);
      const flags = /^([ims]*)(?:-([ims]+))?([:)])/.exec(rest);
      if (name) this.i += name[0].length;
      else if (flags && (flags[1] || flags[2] || flags[3] === ":")) {
        this.i += flags[0].length;
        for (const k of flags[1]) this.f[k as keyof Flags] = true;
        for (const k of flags[2] ?? "") this.f[k as keyof Flags] = false;
        if (flags[3] === ")") { this.depth--; return null; } // (?i): to the end of the group
      } else err("invalid or unsupported group syntax");
    }
    const n = this.alt();
    if (!this.eat(")")) err("missing )");
    this.f = saved;
    this.depth--;
    return n;
  }
  /** One class escape (\d, \p{L}, ...), or null if the escape is a single character. */
  private classEscape(): ((c: number) => boolean) | null {
    const ch = String.fromCodePoint(this.s[this.i] ?? err("trailing backslash"));
    const f = { d: digit, w: word, s: space, D: other(digit), W: other(word), S: other(space) }[ch];
    if (f) { this.i++; return f; }
    if (ch !== "p" && ch !== "P") return null;
    const m = /^[pP](\{(\^?)([A-Za-z_]+)\}|([A-Za-z]))/.exec(String.fromCodePoint(...this.s.slice(this.i, this.i + 40)));
    if (!m) return err("invalid character class");
    this.i += m[0].length;
    const name = m[3] ?? m[4];
    let re: RegExp;
    try { re = new RegExp(`^\\p{${name}}$`, "u"); }
    catch {
      try { re = new RegExp(`^\\p{Script=${name}}$`, "u"); } catch { return err("unknown character class"); }
    }
    const test = (c: number): boolean => re.test(String.fromCodePoint(c));
    return (ch === "P") !== (m[2] === "^") ? other(test) : test;
  }
  private charEscape(): number {
    const c = this.s[this.i++] ?? err("trailing backslash");
    const ch = String.fromCodePoint(c);
    const simple = { a: 7, f: 12, t: 9, n: 10, r: 13, v: 11 }[ch];
    if (simple !== undefined) return simple;
    if (ch === "x") {
      const m = /^(?:\{([0-9A-Fa-f]{1,6})\}|([0-9A-Fa-f]{2}))/.exec(String.fromCodePoint(...this.s.slice(this.i, this.i + 8)));
      const v = m ? parseInt(m[1] ?? m[2], 16) : 0x110000;
      if (v > 0x10ffff) err("invalid escape");
      this.i += m![0].length;
      return v;
    }
    if (word(c) || c > 0x7f) err("invalid escape"); // \1, \k, \Q ... : not silently literal
    return c;
  }
  private escape(): Node {
    const k = ({ b: "wb", B: "nwb", A: "bot", z: "eot" } as Record<string, Assertion>)[String.fromCodePoint(this.s[this.i] ?? 92)];
    if (k) { this.i++; return { t: "assert", k }; }
    const f = this.classEscape();
    return f ? this.set(f) : this.literal(this.charEscape());
  }
  private klass(): Node {
    const neg = this.eat("^");
    const tests: ((c: number) => boolean)[] = [];
    for (let first = true; first || !this.peek("]"); first = false) {
      if (this.i >= this.s.length) err("missing ]");
      const posix = /^\[:(\^?)(\w+):\]/.exec(String.fromCodePoint(...this.s.slice(this.i, this.i + 14)));
      if (posix) {
        const f = POSIX[posix[2]] ?? err("invalid character class");
        tests.push(posix[1] ? other(f) : f);
        this.i += posix[0].length;
        continue;
      }
      let lo = this.s[this.i++];
      if (lo === 92) {
        const f = this.classEscape();
        if (f) { tests.push(f); continue; }
        lo = this.charEscape();
      }
      let hi = lo;
      if (this.peek("-") && this.i + 1 < this.s.length && this.s[this.i + 1] !== 93) {
        this.i++;
        hi = this.s[this.i++];
        if (hi === 92) hi = this.charEscape();
        if (hi < lo) err("invalid character class range");
      }
      const a = lo, b = hi;
      tests.push((c) => c >= a && c <= b);
    }
    this.i++;
    const any = (c: number): boolean => tests.some((f) => f(c));
    const test = this.f.i ? fold(any) : any;
    return { t: "set", test: neg ? other(test) : test };
  }
}

const range = (...r: number[]) => (c: number): boolean => { for (let i = 0; i < r.length; i += 2) if (c >= r[i] && c <= r[i + 1]) return true; return false; };
const POSIX: Record<string, (c: number) => boolean> = {
  alnum: range(48, 57, 65, 90, 97, 122), alpha: range(65, 90, 97, 122), ascii: range(0, 127), blank: range(9, 9, 32, 32),
  cntrl: range(0, 31, 127, 127), digit, graph: range(33, 126), lower: range(97, 122), print: range(32, 126),
  punct: range(33, 47, 58, 64, 91, 96, 123, 126), space: range(9, 13, 32, 32), upper: range(65, 90), word, xdigit: range(48, 57, 65, 70, 97, 102),
};

// The program: SET consumes a character, SPLIT/JMP/ASSERT do not.
type Op = { op: "set"; test: (c: number) => boolean } | { op: "split"; a: number; b: number } | { op: "assert"; k: Assertion } | { op: "match" };

function compile(n: Node): Op[] {
  const prog: Op[] = [];
  const push = (o: Op): number => {
    if (prog.length >= MAX_PROGRAM) err("expression too large");
    return prog.push(o) - 1;
  };
  const split = (): { op: "split"; a: number; b: number } => { const o = { op: "split" as const, a: 0, b: 0 }; push(o); return o; };
  const emit = (x: Node): void => {
    switch (x.t) {
      case "set": push({ op: "set", test: x.test }); return;
      case "assert": push({ op: "assert", k: x.k }); return;
      case "cat": x.xs.forEach(emit); return;
      case "alt": {
        const exits: { a: number; b: number }[] = [];
        x.xs.forEach((y, k) => {
          if (k === x.xs.length - 1) { emit(y); return; }
          const s = split(); s.a = prog.length;
          emit(y);
          exits.push(split());
          s.b = prog.length;
        });
        for (const e of exits) e.a = e.b = prog.length;
        return;
      }
      case "rep": {
        for (let k = 0; k < x.min; k++) emit(x.x);
        if (x.max === Infinity) {
          const s = split(); const at = prog.length - 1; s.a = prog.length;
          emit(x.x);
          const j = split(); j.a = j.b = at;
          s.b = prog.length;
          return;
        }
        const outs: { a: number; b: number }[] = [];
        for (let k = x.min; k < x.max; k++) { const s = split(); s.a = prog.length; outs.push(s); emit(x.x); }
        for (const s of outs) s.b = prog.length;
      }
    }
  };
  emit(n);
  push({ op: "match" });
  return prog;
}

export interface Matcher { test(s: string): boolean }

/** Compile a pattern. Throws SyntaxError for one outside the supported syntax. */
export function compileRegex(pattern: string, flags = ""): Matcher {
  const f = { i: flags.includes("i"), m: flags.includes("m"), s: flags.includes("s") };
  const prog = compile(new Parser(pattern, f).parse());

  // Plain text, optionally anchored, is what most filters are: let the string search do it.
  const plain = /^(\^?)([^\\^$.|?*+()[\]{}]*)(\$?)$/.exec(pattern);
  if (plain && !f.i && !f.m) {
    const [, a, lit, z] = plain;
    if (a && z) return { test: (s) => s === lit };
    if (a) return { test: (s) => s.startsWith(lit) };
    if (z) return { test: (s) => s.endsWith(lit) };
    return { test: (s) => s.includes(lit) };
  }

  const mark = new Uint32Array(prog.length);
  let gen = 0;
  const anchored = prog[0].op === "assert" && prog[0].k === "bot";
  return {
    test(s: string): boolean {
      if (gen > 0xfffffff0 - s.length) { mark.fill(0); gen = 0; }
      let cur: number[] = [], nxt: number[] = [];
      const stack: number[] = [];
      let prev = -1;
      // Follow everything that consumes nothing from pc; true when the match is reached.
      const add = (list: number[], pc0: number, before: number, after: number): boolean => {
        stack.push(pc0);
        while (stack.length) {
          const pc = stack.pop()!;
          if (mark[pc] === gen) continue;
          mark[pc] = gen;
          const o = prog[pc];
          if (o.op === "match") { stack.length = 0; return true; }
          if (o.op === "set") list.push(pc);
          else if (o.op === "split") stack.push(o.b, o.a);
          else {
            const wb = (before >= 0 && word(before)) !== (after >= 0 && word(after));
            const ok = o.k === "bot" ? before < 0 : o.k === "eot" ? after < 0
              : o.k === "bol" ? before < 0 || before === 10 : o.k === "eol" ? after < 0 || after === 10
              : o.k === "wb" ? wb : !wb;
            if (ok) stack.push(pc + 1);
          }
        }
        return false;
      };
      gen++;
      let i = 0;
      let c = s.length ? s.codePointAt(0)! : -1;
      if (add(cur, 0, -1, c)) return true;
      while (c >= 0) {
        i += c > 0xffff ? 2 : 1;
        const after = i < s.length ? s.codePointAt(i)! : -1;
        gen++;
        nxt.length = 0;
        for (const pc of cur) if ((prog[pc] as { test: (c: number) => boolean }).test(c) && add(nxt, pc + 1, c, after)) return true;
        prev = c;
        if (!anchored && add(nxt, 0, prev, after)) return true; // a match may start here
        if (nxt.length === 0 && anchored) return false;
        [cur, nxt] = [nxt, cur];
        c = after;
      }
      return false;
    },
  };
}
