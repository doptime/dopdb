import { test } from "node:test";
import assert from "node:assert/strict";

import { Keeper, compareRows, type Row, type SortKey } from "../src/query.js";

// Bounded retention must return EXACTLY what a full sort-then-slice would. It is
// an optimisation, so any difference is a correctness bug, not a trade-off.
// (An inverted heap comparison here kept the WORST n instead of the best, and
// only the end-to-end tests caught it — hence this direct one.)
test("Keeper matches a full sort followed by slice", () => {
  const orders: SortKey[][] = [
    [],
    [{ field: "age", asc: true }],
    [{ field: "age", asc: false }],
    [{ field: "age", asc: true }, { field: "name", asc: false }],
    [{ field: "_id", asc: false }],
  ];
  for (const keys of orders) {
    for (const n of [1, 3, 10, 50, 500]) {
      const rows: Row[] = [];
      for (let i = 0; i < 300; i++) {
        rows.push({
          id: `k${String(i).padStart(3, "0")}`,
          raw: Buffer.alloc(0),
          doc: {
            age: Math.floor(Math.random() * 20),
            name: `n${String(Math.floor(Math.random() * 50)).padStart(3, "0")}`,
          },
        });
      }
      const want = [...rows]
        .sort((a, b) => compareRows(a, b, keys))
        .slice(0, n)
        .map((r) => r.id);

      const heap = new Keeper(n, keys);
      for (const r of rows) heap.push(r);
      heap.push(rows[0]); // HSCAN may repeat an element; it must not count twice
      const got = heap.sorted().map((r) => r.id);

      assert.deepEqual(got, want, `keys=${JSON.stringify(keys)} n=${n}`);
    }
  }
});
