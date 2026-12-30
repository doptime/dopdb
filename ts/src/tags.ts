// tags.ts — @-tags in keys, and the one string an identity is compared by. The twin of
// replaceTags in httpserve/context.go and identity in codec.go; spec/vectors/tags.json
// pins both engines.

import { UnauthorizedError } from "./errors.js";
import { nanoid } from "./schema.js";

/** Render a JWT claim or an owner field as the string owners are compared by; null for
 * a value that identifies nobody (absent, null, "", a boolean, a list, an object). */
export function identity(v: unknown): string | null {
  if (typeof v === "string") return v === "" ? null : v;
  if (typeof v === "bigint") return v.toString();
  if (typeof v !== "number" || !Number.isFinite(v)) return null;
  if (Number.isInteger(v)) return BigInt(v).toString();
  const s = String(v);
  if (!s.includes("e")) return s;
  const digits = Number(s.slice(s.indexOf("e") + 1)); // plain decimal, as Go prints it
  return v.toFixed(Math.min(100, Math.abs(digits) + s.replace(/e.*|[-.]/g, "").length - 1)).replace(/0+$/, "");
}

// "@name" at the start of the key or after a character that is not a letter or digit.
// Anywhere else an "@" is just a character: "ana@example.com" is a key, not a tag.
const KEY_TAG = /(^|[^A-Za-z0-9])@([A-Za-z_][A-Za-z0-9_]*)/g;

/** Resolve the tags of one key. @uuid and @nanoid[N] generate; any other @name is a
 * verified claim, and a claim the token does not carry is a refusal. */
export function resolveKey(key: string, claims: Record<string, unknown>): string {
  if (!key.includes("@")) return key;
  return key.replace(KEY_TAG, (_m, before: string, tag: string) => {
    if (tag === "uuid") return before + globalThis.crypto.randomUUID();
    const nano = /^nanoid(\d*)$/.exec(tag);
    if (nano) {
      const n = nano[1] === "" ? 21 : Number(nano[1]);
      if (n > 0 && n <= 256) return before + nanoid(n);
    }
    const v = Object.hasOwn(claims, tag) ? identity(claims[tag]) : null;
    if (v === null) throw new UnauthorizedError(`the token has no claim "${tag}" for the key`);
    return before + v;
  });
}
