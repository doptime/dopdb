# Testing

```bash
redis-server --port 6666 --save '' &              # or KVRocks; only the common command set is used
export DOPDB_TEST_KVROCKS_URI=redis://127.0.0.1:6666

go test ./...                                     # includes Go↔TypeScript conformance; needs `npm install` in ts/
(cd ts && npm run typecheck && npm test)
```

Without the variable, whatever needs a server is skipped. Every test uses a namespace of its own and deletes it, so a shared server is fine.

## Three layers

1. **The specification**: `spec_test.go` and `ts/test/spec.test.ts` run every vector in [`spec/`](../spec/README.md). No server, about a second. This is where the engines are kept the same.
2. **Each engine**: unit and integration tests beside the code. `regression_test.go`, `httpserve/regression_test.go` and `ts/test/regression.test.ts` hold one test per bug found in v0.2, each reproduced against v0.2 first.
3. **Both engines live**: `httpserve/conformance*_test.go` start the TypeScript server, send both the same requests, and compare status and body.

| Test | Compares |
|---|---|
| `TestConformanceContract` | well over 100 requests: every command, every way to get one wrong |
| `TestConformanceRandomWalk` | 700 random operations on a few keys. The seed is logged |
| `TestConformanceSharedNamespace` | one namespace: what one engine writes, the other reads, indexes included, while both run |

**Not compared**: the content of `watch` streams (each engine tests its own), entry expiry, and answers above 1 MiB.

## To change a behaviour

Change the vector, see both suites fail, change both engines. A passing test of one engine says nothing about the other.

`make scripts` regenerates `ts/src/scripts.ts` after a change to `lua/commit.lua`.

## Load

```bash
make bench          # the query engine on 20 000 documents
make stress-all     # both engines over HTTP, 9 scenarios × 3 concurrencies; see bench/REPORT.md
```
