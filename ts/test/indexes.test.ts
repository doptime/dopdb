import { test } from "node:test";
import assert from "node:assert/strict";

import { f, collection, lists } from "../src/schema.js";
import { ensureIndexes } from "../src/server.js";

// KVRocks has no secondary indexes. Two declarations have runtime meaning and dopdb
// maintains them itself: `unique`, and the owner field of a scoped collection. The rest
// are accepted and inert, so this asserts what is REGISTERED.
test("ensureIndexes registers unique fields and the owner field, and ignores the rest", async () => {
  const registered: Record<string, unknown> = {};
  const fakeBackend = { registerIndexes: (coll: string, d: unknown) => { registered[coll] = d; } };
  const schema = {
    Session: collection({
      _id: f.string(),
      email: f.string().unique(),
      label: f.string().index("desc"),
      owner: f.string().bind("@uid"),
    }).named("sessions").ownerScope("owner"),
    Plain: collection({ _id: f.string(), x: f.number() }).named("plain"),
    Queue: lists().named("queue"),
  };
  await ensureIndexes(schema, fakeBackend as never);
  assert.deepEqual(registered, {
    sessions: { owner: "owner", unique: ["email"] },
    plain: { owner: undefined, unique: [] },
  });
});
