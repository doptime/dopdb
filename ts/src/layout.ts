// layout.ts — key layout v2, the twin of Go's layout.go (which explains the reasons).
//
//   <ns>:h:<coll>                HASH   documents: field = id, value = CBOR
//   <ns>:{s,l,t,z}:<coll>:<key>          one String/List/Set/ZSet entry
//   <ns>:{s,l,t,z}:<coll>@<owner>:<key>  the same, in an owner-scoped collection
//   <ns>:u:<coll>:<field>        HASH   unique index: encoded value -> id
//   <ns>:o:<coll>:<owner>        SET    owner index: the ids one owner holds
//   <ns>:e:<coll>                pub/sub channel for watch
//   <ns>:m                       HASH   layout version + index declarations
//
// Pure string functions; no driver. spec/vectors/layout.json pins both engines.

import type { Kind } from "./commands.js";

export const LAYOUT_VERSION = "2";

const TAG: Record<Exclude<Kind, "hash">, string> = { string: "s", list: "l", set: "t", zset: "z" };

export class Layout {
  readonly prefix: string;
  constructor(ns: string) { this.prefix = ns ? ns + ":" : ""; }
  docs(coll: string): string { return `${this.prefix}h:${coll}`; }
  uniq(coll: string, field: string): string { return `${this.prefix}u:${coll}:${field}`; }
  owned(coll: string, owner: string): string { return `${this.prefix}o:${coll}:${escapeOwner(owner)}`; }
  events(coll: string): string { return `${this.prefix}e:${coll}`; }
  meta(): string { return `${this.prefix}m`; }
  /** The prefix shared by every entry this caller can see. */
  entries(kind: Exclude<Kind, "hash">, coll: string, owner?: string): string {
    return `${this.prefix}${TAG[kind]}:${coll}${owner ? "@" + escapeOwner(owner) : ""}:`;
  }
}

const BAD_NAME = /[:@/\\*?[\]{}%#&+"'`\s\p{Cc}]/u;

/** Why a collection name is illegal, or null. */
export function nameProblem(name: string): string | null {
  if (!name) return "empty collection name";
  if (new TextEncoder().encode(name).length > 200) return "collection name is longer than 200 bytes";
  const m = BAD_NAME.exec(name);
  return m ? `collection name ${JSON.stringify(name)} may not contain ${JSON.stringify(m[0])}` : null;
}

/** Why a namespace is illegal, or null. */
export function namespaceProblem(ns: string): string | null {
  return /[:*?[\]\\{} \t\r\n]/.test(ns)
    ? `namespace ${JSON.stringify(ns)} may not contain ':', whitespace or glob characters` : null;
}

/** Percent-encode everything outside [A-Za-z0-9._~-]. */
export function escapeOwner(s: string): string {
  if (/^[A-Za-z0-9._~-]*$/.test(s)) return s;
  let out = "";
  for (const b of new TextEncoder().encode(s)) {
    const ch = String.fromCharCode(b);
    out += /[A-Za-z0-9._~-]/.test(ch) ? ch : "%" + b.toString(16).toUpperCase().padStart(2, "0");
  }
  return out;
}

/** Make a literal safe inside a MATCH pattern. */
export const escapeGlob = (s: string): string => s.replace(/[*?[\]\\^]/g, "\\$&");
