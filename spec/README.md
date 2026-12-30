# spec/ — what the two engines must agree on, as data

dopdb has two implementations and one behaviour. These files are that behaviour, written
once. `spec_test.go` and `ts/test/spec.test.ts` run every line of them; neither needs a
server, so a divergence shows up in a second, on a bare checkout.

| File | Pins |
|---|---|
| `commands.json` | the command vocabulary: permission bit, kind, read/write, keys |
| `vectors/codec.json` | value → exact stored bytes (set members and unique slots *are* their bytes) |
| `vectors/layout.json` | names → exact Redis keys; which names are legal |
| `vectors/query.json` | document + filter → match or not; which filters are refused; sort order |
| `vectors/sql.json` | statement → filter; LIKE → pattern |
| `vectors/tags.json` | `@`-tags in keys; which claims identify a caller |

To change a behaviour: change the vector, watch both suites fail, change both engines.

What needs a server — status codes, response bodies, atomicity, one engine reading what the
other wrote — is compared live by `httpserve/conformance*_test.go`.
