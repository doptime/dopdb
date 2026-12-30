// Writes ts/src/scripts.ts from lua/*.lua. Run it with `make scripts`.
import { readFileSync, writeFileSync } from "node:fs";

const root = new URL("..", import.meta.url);
const lua = readFileSync(new URL("lua/commit.lua", root), "utf8");
if (lua.includes("`") || lua.includes("${")) throw new Error("lua/commit.lua may not contain a backtick or ${");
writeFileSync(new URL("ts/src/scripts.ts", root), `// scripts.ts — GENERATED from ../../lua by \`make scripts\`. Do not edit.
//
// The atomic commit, shared byte for byte with the Go engine. What it does and why it runs
// in the server is documented in the script itself. test/spec.test.ts fails if this file
// and lua/ differ.

export const commit = String.raw\`${lua}\`;
`);
