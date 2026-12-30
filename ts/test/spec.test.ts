import { test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";

import * as pkg from "../src/index.js";
import { COMMANDS, ReadOnly, Writes } from "../src/commands.js";
import { decodeDoc, decodeValue, encodeValue, Picker } from "../src/codec.js";
import { Layout, nameProblem, namespaceProblem } from "../src/layout.js";
import { compareRows, filterFields, matchFilter, regexFor, type Doc } from "../src/query.js";
import { sanitizeFilter } from "../src/sanitize.js";
import { commit } from "../src/scripts.js";
import { likeToRegex, parseSql } from "../src/sql.js";
import { identity, resolveKey } from "../src/tags.js";

// These run ../../spec against the TypeScript engine; ../../spec_test.go runs the same
// files against the Go one. Neither needs a server.

const root = new URL(import.meta.url.includes("/dist/") ? "../../../" : "../../", import.meta.url);
const read = (p: string): string => readFileSync(new URL(p, root), "utf8");
const vector = (n: string): any => JSON.parse(read(`spec/${n}`));

test("commands", () => {
  const want = vector("commands.json") as { name: string; bit: number; kind: string; write: boolean; key: string }[];
  const got = [...COMMANDS].map((c) => ({ ...c, bit: c.bit.toString(2).length - 1 })).sort((a, b) => a.bit - b.bit);
  assert.deepEqual(got, want);
  assert.equal(ReadOnly & Writes, 0n);
});

test("codec: exact bytes, and back", () => {
  const v = vector("vectors/codec.json");
  for (const [json, hex] of v.encode) {
    const x = JSON.parse(json), b = encodeValue(x);
    assert.equal(b.toString("hex"), hex, json);
    assert.deepEqual(decodeValue(b), Object.is(x, -0) ? 0 : x, json);
  }
  for (const [iso, hex] of v.dates) {
    assert.equal(encodeValue(new Date(iso)).toString("hex"), hex, iso);
    assert.equal((decodeValue(Buffer.from(hex, "hex")) as Date).getTime(), Date.parse(iso));
  }
});

test("layout", () => {
  const v = vector("vectors/layout.json");
  for (const [ns, fn, a, want] of v.keys) {
    const l = new Layout(ns);
    const got = ["docs", "uniq", "owned", "events", "meta"].includes(fn) ? (l as any)[fn](...a) : l.entries(fn, a[0], a[1]);
    assert.equal(got, want);
  }
  for (const n of v.names.good) assert.equal(nameProblem(n), null, n);
  for (const n of v.names.bad) assert.notEqual(nameProblem(n), null, JSON.stringify(n));
  for (const n of v.namespaces.good) assert.equal(namespaceProblem(n), null, n);
  for (const n of v.namespaces.bad) assert.notEqual(namespaceProblem(n), null, JSON.stringify(n));
});

test("@-tags and identities", () => {
  const v = vector("vectors/tags.json");
  for (const [k, want] of v.keys) assert.equal(resolveKey(k, v.claims), want, k);
  for (const k of v.refused) assert.throws(() => resolveKey(k, v.claims), pkg.UnauthorizedError, k);
  for (const [json, want] of v.identity) assert.equal(identity(JSON.parse(json)), want, json);
  assert.match(resolveKey("@uuid", {}), /^[0-9a-f-]{36}$/);
  assert.match(resolveKey("x:@nanoid", {}), /^x:[\w-]{21}$/);
  assert.match(resolveKey("@nanoid8", {}), /^[\w-]{8}$/);
  assert.throws(() => resolveKey("@constructor", {}), "an inherited property is not a claim");
});

const check = (p: string) => (regexFor(p, "") ? null : "bad pattern");

test("query dialect", () => {
  const v = vector("vectors/query.json");
  v.doc.at = new Date(v.doc.at.$date);
  const raw = encodeValue(v.doc);
  for (const [f, want] of v.match) {
    const safe = sanitizeFilter(f, check);
    const d = new Picker(filterFields(safe)).pick(raw); // the lazy path, as a scan does it
    d._id = v.doc._id;
    assert.equal(matchFilter(d, safe), want, JSON.stringify(f));
    assert.equal(matchFilter(decodeDoc(raw), safe), want, JSON.stringify(f));
  }
  for (const f of v.refused) assert.throws(() => sanitizeFilter(f, check), pkg.ValidationError, JSON.stringify(f));
  const rows = v.ascending.map((x: unknown) => ({ id: "same", raw, doc: { v: x } as Doc }));
  const shuffled = [...rows].sort(() => Math.random() - 0.5).sort((a, b) => compareRows(a, b, [{ field: "v", asc: true }]));
  assert.deepEqual(shuffled.map((r) => r.doc.v), v.ascending);
});

test("sql", () => {
  const v = vector("vectors/sql.json");
  for (const [like, want] of v.like) assert.equal(likeToRegex(like), want, like);
  for (const [stmt, want] of v.filters) assert.deepEqual(parseSql(stmt).filter, want, stmt);
  for (const stmt of v.refused) assert.throws(() => parseSql(stmt), stmt);
});

test("the embedded script is lua/commit.lua", () => {
  assert.equal(commit, read("lua/commit.lua"), "run `make scripts`");
});
