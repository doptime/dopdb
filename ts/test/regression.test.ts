import { test, before, after } from "node:test";
import assert from "node:assert/strict";
import net from "node:net";
import { Redis } from "ioredis";
import { collection, f } from "../src/schema.js";
import { serve, serverDb, type DopdbServer } from "../src/server.js";
import { KvBackend } from "../src/kvrocks.js";
import { decodeValue, encodeValue } from "../src/codec.js";
import { compileRegex } from "../src/regex.js";

// Each test here is a bug v0.2 had, reproduced against it before the fix.

const uri = process.env.DOPDB_TEST_KVROCKS_URI;
const skip = uri ? false : "set DOPDB_TEST_KVROCKS_URI to run";
const NS = `dopdb_ts_rg_${Date.now()}`;

const schema = {
  P: collection({
    _id: f.string(), text: f.string().optional(), n: f.number().optional(), at: f.date().optional(), code: f.string().unique().optional(),
  }).named("p").httpOn(),
  Far: collection({ _id: f.string(), x: f.number() }).named("far").inDb("ana").httpOn(),
};

let srv: DopdbServer<typeof schema>;
let r: Redis;
let base = "";
const api = async (path: string, body?: unknown, raw = false) => {
  const res = await fetch(base + path, body === undefined ? {} : { method: "POST", body: raw ? (body as string) : JSON.stringify(body) });
  const text = await res.text();
  return { status: res.status, body: text ? JSON.parse(text) : undefined };
};
const q = (v: unknown) => encodeURIComponent(JSON.stringify(v));

before(async () => {
  if (!uri) return;
  r = new Redis(uri);
  srv = await serve({
    schema, jwtSecret: "k", port: 0,
    datasources: [{ name: "default", kvrocks: { uri, namespace: NS } }, { name: "ana", kvrocks: { uri, namespace: NS + "ana" } }],
  });
  base = `http://127.0.0.1:${(srv.http!.address() as net.AddressInfo).port}/api/`;
});
after(async () => {
  if (!uri) return;
  await srv.close();
  for (const k of await r.keys(NS + "*")) await r.del(k);
  await r.quit();
});

test("find applies sort, skip and projection", { skip }, async () => {
  for (const n of [3, 1, 5, 2, 4]) await srv.db.P.hset("s" + n, { n, text: "s" });
  const got = await api(`find/p?limit=2&skip=1&s=${q({ n: -1 })}&p=${q({ n: 1 })}`, { text: "s" });
  assert.deepEqual(got.body, [{ _id: "s4", n: 4 }, { _id: "s3", n: 3 }]);
});

test("an unknown datasource is refused, and inDb reaches its own", { skip }, async () => {
  assert.equal((await api("hlen/p?ds=typo")).status, 400);
  await srv.db.Far.hset("1", { x: 1 });
  assert.deepEqual([await r.hlen(`${NS}ana:h:far`), await r.hlen(`${NS}:h:far`)], [1, 0]);
});

test("a body that is not a document is 400 and changes nothing", { skip }, async () => {
  await srv.db.P.hset("keep", { text: "precious" });
  for (const body of ["null", "{", "[]", "5", "", '{"at":"not a date"}', '{"n":"5"}']) {
    assert.equal((await api("hset/p?f=keep", body, true)).status, 400, body);
  }
  assert.equal((await srv.db.P.hget("keep"))!.text, "precious");
});

test("a body that is too large is answered, not cut off", { skip }, async () => {
  assert.equal((await api("hset/p?f=big", JSON.stringify({ text: "x".repeat(1_100_000) }), true)).status, 413);
});

test("multi-byte text survives being split across chunks", { skip }, async () => {
  const text = "汉字😀".repeat(2000);
  const body = Buffer.from(JSON.stringify({ text }));
  await new Promise<void>((done, fail) => {
    const c = net.connect(Number(new URL(base).port), "127.0.0.1", async () => {
      c.write(`POST /api/hset/p?f=u HTTP/1.1\r\nhost: x\r\ncontent-length: ${body.length}\r\n\r\n`);
      for (let i = 0; i < body.length; i += 1000) {
        c.write(body.subarray(i, i + 1000));
        await new Promise((z) => setTimeout(z, 1));
      }
    });
    c.on("error", fail);
    c.once("data", () => { c.destroy(); done(); });
  });
  assert.equal((await srv.db.P.hget("u"))!.text, text);
});

test("a 64-bit integer from Go is an exact JSON number", { skip }, async () => {
  await r.hset(`${NS}:h:p`, "i64", Buffer.from("a1616e1b0020000000000001", "hex"));
  const text = await (await fetch(base + "hget/p?f=i64")).text();
  assert.match(text, /"n":9007199254740993/);
});

test("server code is not capped at the client's page size", { skip }, async () => {
  for (let i = 0; i < 250; i++) await srv.db.P.hset("z" + i, { text: "many", n: i });
  assert.equal((await srv.db.P.find({ text: "many" })).length, 250);
});

test("a standalone serverDb enforces unique indexes, over existing data too", { skip }, async () => {
  const back = new KvBackend(r, NS + "solo");
  const plain = serverDb({ P: collection({ _id: f.string(), e: f.string().optional() }).named("solo") }, back);
  await plain.P.hset("1", { e: "dup" });
  const tagged = serverDb({ P: collection({ _id: f.string(), e: f.string().unique().optional() }).named("solo") }, new KvBackend(r, NS + "solo"));
  await assert.rejects(tagged.P.hset("2", { e: "dup" }), /duplicate/);
});

test("a hostile pattern takes linear time", () => {
  const re = compileRegex("^(a|a)*$", "");
  const start = Date.now();
  assert.equal(re.test("a".repeat(5000) + "!"), false);
  assert.ok(Date.now() - start < 1000, `took ${Date.now() - start} ms`);
});

test("numbers are stored as Go reads them", () => {
  assert.equal(encodeValue(1767225600000).toString("hex"), "1b0000019b76daa800"); // an integer, not a float64
  assert.equal(encodeValue(1.5).toString("hex"), "f93e00");
  assert.equal(encodeValue({ b: 1, aa: 1 }).toString("hex"), "a2616201626161" + "01"); // shorter keys first
  assert.equal(decodeValue(encodeValue(-7)), -7);
});

test("close() ends open watches", { skip }, async () => {
  const s = await serve({ schema: { P: schema.P }, jwtSecret: "k", port: 0, kvrocks: { uri: uri!, namespace: NS + "close" } });
  const res = await fetch(`http://127.0.0.1:${(s.http!.address() as net.AddressInfo).port}/api/watch/p`);
  assert.equal(res.status, 200);
  const start = Date.now();
  await s.close();
  assert.ok(Date.now() - start < 2000, `took ${Date.now() - start} ms`);
  await res.text().catch(() => "");
});
