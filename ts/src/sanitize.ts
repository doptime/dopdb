// Filter sanitization — a faithful TS port of sanitize.go.
//
// A filter is an arbitrary document supplied by the caller. This walks it and admits
// ONLY a vetted operator allowlist, with operands that make sense.
//
// This is the operator-level floor every Find passes through. Field-level
// scoping (which fields a collection exposes, the mandatory owner == @uid
// predicate) is layered on top by the server. Running it on the client too is
// a courtesy: bad filters fail before the network round-trip.

import { ValidationError } from "./errors.js";

export type Filter = Record<string, unknown>;

const ALLOWED = new Set<string>([
  // comparison
  "$eq", "$ne", "$gt", "$gte", "$lt", "$lte", "$in", "$nin",
  // logical
  "$and", "$or", "$nor", "$not",
  // element
  "$exists", "$type",
  // array
  "$all", "$elemMatch", "$size",
  // evaluation (safe subset)
  "$regex", "$options", "$mod",
]);

const FORBIDDEN = new Set<string>([
  "$where", "$function", "$accumulator",
  "$expr", // can embed $function/$let — disallow wholesale
  "$lookup", "$graphLookup", "$unionWith",
  "$merge", "$out", "$facet",
]);

const MAX_DEPTH = 12;

/** Called with every $regex pattern; throws or returns a complaint to reject it. */
export type PatternCheck = (pattern: string) => string | null;

/** Validate a query filter, returning a safe copy. Throws ValidationError for a forbidden
 * or unknown operator, an illegal field path, or an operand that cannot mean anything
 * ({$in: 3}, {$mod: [0, 1]}) — which used to match nothing and say nothing. The server
 * also passes a PatternCheck; the browser leaves patterns to it. */
export function sanitizeFilter(filter: Filter | null | undefined, checkPattern?: PatternCheck): Filter {
  if (filter == null) return {};
  if (typeof filter !== "object" || Array.isArray(filter)) throw invalid("a filter must be an object");
  return sanitizeDoc(filter, 0, checkPattern) as Filter;
}

const invalid = (m: string): ValidationError => new ValidationError([], `dopdb: ${m}`);
const isObj = (v: unknown): v is Record<string, unknown> =>
  v !== null && typeof v === "object" && !Array.isArray(v) && !(v instanceof Date);

function sanitizeDoc(v: unknown, depth: number, cp?: PatternCheck): unknown {
  if (depth > MAX_DEPTH) throw invalid(`filter nested too deeply (>${MAX_DEPTH})`);
  if (Array.isArray(v)) return v.map((e) => sanitizeDoc(e, depth + 1, cp));
  if (!isObj(v)) return v; // scalar leaf
  const out: Record<string, unknown> = {};
  for (const [k, val] of Object.entries(v)) {
    checkKey(k);
    checkOperand(k, val, v, cp);
    Object.defineProperty(out, k, { value: sanitizeDoc(val, depth + 1, cp), enumerable: true, configurable: true, writable: true });
  }
  return out;
}

function checkKey(k: string): void {
  if (!k.startsWith("$")) {
    if (k.includes("$")) throw invalid(`illegal field path "${k}"`);
    return;
  }
  if (FORBIDDEN.has(k)) throw invalid(`operator "${k}" is not permitted`);
  if (!ALLOWED.has(k)) throw invalid(`operator "${k}" is not in the query allowlist`);
}

const TYPES = new Set(["number", "double", "int", "long", "decimal", "bool", "boolean", "string", "array", "object", "null", "date", "timestamp"]);

function checkOperand(op: string, v: unknown, siblings: Record<string, unknown>, cp?: PatternCheck): void {
  const need = (ok: boolean, want: string): void => { if (!ok) throw invalid(`${op} needs ${want}`); };
  switch (op) {
    case "$and": case "$or": case "$nor": return need(Array.isArray(v) && v.every(isObj), "a list of filters");
    case "$in": case "$nin": case "$all": return need(Array.isArray(v), "a list");
    case "$exists": return need(typeof v === "boolean", "true or false");
    case "$size": return need(typeof v === "number", "a number");
    case "$type": return need(typeof v === "string" && TYPES.has(v.toLowerCase()), 'a type name such as "string" or "number"');
    case "$elemMatch": return need(isObj(v), "a filter");
    case "$not": return need(isObj(v) && Object.keys(v).length > 0 && Object.keys(v).every((k) => k.startsWith("$")), "an operator document such as {$gt: 3}");
    case "$mod": return need(Array.isArray(v) && v.length === 2 && v.every((x) => typeof x === "number") && Math.trunc(v[0] as number) !== 0,
      "[divisor, remainder] with a non-zero divisor");
    case "$options": return need(typeof v === "string" && "$regex" in siblings && /^[ims]*$/.test(v), "$regex beside it and only the flags i, m and s");
    case "$regex": {
      need(typeof v === "string" && v.length <= 512, "a pattern of at most 512 bytes");
      const why = cp?.(v as string);
      if (why) throw invalid(why);
    }
  }
}
