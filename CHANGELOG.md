# Changelog

## 0.3.0

**Breaking: key layout v2.** Copy v0.2 data with `cmd/dopdb-migrate`; see [docs/UPGRADE-0.3.md](docs/UPGRADE-0.3.md). The reasoning behind the release is in [docs/06-design.zh.md](docs/06-design.zh.md) (Chinese).

### Fixed — data loss and isolation

- Go: a malformed JSON body answered 200 and replaced the document with an empty one.
- Scoped `HSETNX` told several concurrent callers that each had created the document.
- A document without an owner could be taken over by any user.
- `unique` ignored documents stored before the tag was added; a standalone TypeScript `serverDb` did not enforce it at all.
- String entry `x` of collection `a` and Hash collection `a:x` were the same key.
- TypeScript stored millisecond timestamps as floats, which Go could not read, and encoded equal set members differently from Go.
- TypeScript corrupted multi-byte characters split across network chunks.
- An unknown `?ds=` silently used the default datasource; `inDb()` was ignored by the server-side db.
- An increment could store a number in a string field, after which Go could not read the collection.

### Fixed — wrong answers

- TypeScript `find` ignored `sort`.
- Date fields compared with ISO strings gave wrong results in Go.
- Map-valued Go collections panicked on every read.
- Invalid filters and bodies were 500, or 200 with nothing found; they are 400.
- E-mail addresses could not be keys, and numeric claims could not own a string field.
- API names lost letters: input type `Login` was `/api/log`.

### Fixed — availability

- A TypeScript `$regex` could block the event loop for seconds.
- `Close()` hung while a watcher was connected, and Go's read timeout cut every watch after a minute.
- Each watcher held its own Redis connection.
- Bodies over 1 MiB reset the connection in TypeScript instead of answering 413.

### Added

- Typed methods for String, List, Set and ZSet collections, in Go and in the TypeScript server and client.
- `RebuildIndexes`, `As(owner)`, `Ctx(ctx)`, `Count`; `f.int`, `f.array`, `f.object`, `f.any`.
- `spec/`: the shared behaviour as test vectors, run by both engines.

### Changed

- All writes go through one atomic compare-and-set per document (`lua/commit.lua`).
- Owner-scoped reads cost what the caller owns, not the whole collection; filters decode only the fields they use; filters on `_id` do not scan.
- The npm package has no runtime dependencies.
