package dopdb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"sync"
)

// ----------------------------------------------------------------------------
// Indexes: what a collection declares, and how that is kept true.
//
// Two kinds have meaning on a key/value store, and dopdb maintains both itself,
// inside the same atomic commit as the document (lua/commit.lua):
//
//	unique   <ns>:u:<coll>:<field>   encoded value -> id
//	owner    <ns>:o:<coll>:<owner>   the set of ids one owner holds
//
// THE DECLARATION LIVES IN THE DATABASE, in <ns>:m. An index is only as good as its
// least careful writer: a seeding script that forgot SetOwnerScope, or the other
// engine on an older schema, would store documents the owner index never hears of.
// So every process first reads what the namespace already declares and maintains
// that plus its own additions.
//
// ADDING AN INDEX TO EXISTING DATA BUILDS IT, on first use. v0.2 did not: tagging a
// field `index:"unique"` ignored every document already stored, and duplicates of
// them were accepted.
// ----------------------------------------------------------------------------

// indexDecl is a collection's index declaration, as stored in <ns>:m.
type indexDecl struct {
	Owner  string   `json:"owner,omitempty"`
	Unique []string `json:"unique,omitempty"`
}

func (d indexDecl) empty() bool { return d.Owner == "" && len(d.Unique) == 0 }
func (d indexDecl) covers(x indexDecl) bool {
	if x.Owner != "" && x.Owner != d.Owner {
		return false
	}
	for _, f := range x.Unique {
		if !slices.Contains(d.Unique, f) {
			return false
		}
	}
	return true
}
func (d indexDecl) String() string {
	b, _ := json.Marshal(d)
	return string(b)
}

var (
	uniqueFields   = map[string][]string{}
	uniqueFieldsMu sync.RWMutex
)

// registerUniqueFields adds to the unique-tagged fields of a collection.
func registerUniqueFields(coll string, fields []string) {
	uniqueFieldsMu.Lock()
	defer uniqueFieldsMu.Unlock()
	merged := slices.Clone(uniqueFields[coll])
	for _, f := range fields {
		if !slices.Contains(merged, f) {
			merged = append(merged, f)
		}
	}
	slices.Sort(merged)
	if len(merged) > 0 {
		uniqueFields[coll] = merged
	}
}

// localDecl is what this process declares for a collection.
func localDecl(coll string) indexDecl {
	uniqueFieldsMu.RLock()
	defer uniqueFieldsMu.RUnlock()
	return indexDecl{Owner: ownerFieldOf(coll), Unique: uniqueFields[coll]}
}

// uniqueSlot renders a field value as the hash field that claims it. A missing or
// null value claims nothing (sparse behaviour): several documents may omit it.
func uniqueSlot(v any) (string, bool) {
	if v == nil {
		return "", false
	}
	b, err := encodeValue(v)
	return string(b), err == nil
}

// slotsOf returns the unique slots a stored document occupies, by field.
func slotsOf(raw string, unique []string) (map[string]string, error) {
	if raw == "" || len(unique) == 0 {
		return nil, nil
	}
	m, err := pickFields(raw, unique)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(unique))
	for _, f := range unique {
		if s, ok := uniqueSlot(m[f]); ok {
			out[f] = s
		}
	}
	return out, nil
}

// indexes returns the declaration this backend must maintain for coll, building
// anything newly declared. The answer is cached until the local declaration grows.
func (b *kvBackend) indexes(ctx context.Context, coll string) (indexDecl, error) {
	if err := b.open(ctx); err != nil {
		return indexDecl{}, err
	}
	local := localDecl(coll)
	b.idxMu.RLock()
	have, ok := b.idx[coll]
	b.idxMu.RUnlock()
	if ok && have.covers(local) {
		return have, nil
	}
	b.buildMu.Lock() // one builder per process; the loser re-reads the cache
	defer b.buildMu.Unlock()
	b.idxMu.RLock()
	have, ok = b.idx[coll]
	b.idxMu.RUnlock()
	if ok && have.covers(local) {
		return have, nil
	}

	stored, err := b.storedDecl(ctx, coll)
	if err != nil {
		return indexDecl{}, err
	}
	if stored.Owner != "" && local.Owner != "" && stored.Owner != local.Owner {
		return indexDecl{}, fmt.Errorf("dopdb: collection %q is owner-scoped by %q in this namespace but %q in this process; "+
			"run RebuildIndexes to change it", coll, stored.Owner, local.Owner)
	}
	want := indexDecl{Owner: stored.Owner, Unique: slices.Clone(stored.Unique)}
	if want.Owner == "" {
		want.Owner = local.Owner
	}
	for _, f := range local.Unique {
		if !slices.Contains(want.Unique, f) {
			want.Unique = append(want.Unique, f)
		}
	}
	slices.Sort(want.Unique)
	if !stored.covers(want) {
		if err := b.declare(ctx, coll, want); err != nil {
			return indexDecl{}, err
		}
	}
	b.cacheDecl(coll, want)
	return want, nil
}

func (b *kvBackend) cacheDecl(coll string, d indexDecl) {
	b.idxMu.Lock()
	b.idx[coll] = d
	b.idxMu.Unlock()
}

func (b *kvBackend) storedDecl(ctx context.Context, coll string) (d indexDecl, err error) {
	raw, err := b.rdb.HGet(ctx, b.key.meta(), "c:"+coll).Bytes()
	if isRedisNil(err) {
		return d, nil
	}
	if err == nil {
		err = json.Unmarshal(raw, &d)
	}
	return d, err
}

// declare builds the indexes over the stored documents, then records them. Recording
// comes last: a build that dies half way is simply done again.
func (b *kvBackend) declare(ctx context.Context, coll string, d indexDecl) error {
	if err := b.buildIndexes(ctx, coll, d); err != nil {
		return fmt.Errorf("dopdb: building indexes of %q: %w", coll, err)
	}
	return b.rdb.HSet(ctx, b.key.meta(), "c:"+coll, d.String()).Err()
}

func (b *kvBackend) buildIndexes(ctx context.Context, coll string, d indexDecl) error {
	if d.empty() {
		return nil
	}
	return b.pages(ctx, coll, func(ids, raws []string) error {
		skip := map[string][]string{} // id -> unique fields lost to an earlier holder
		for {
			ops := make([]docOp, len(ids))
			for i := range ids {
				ops[i] = docOp{id: ids[i], mode: '=', expect: raws[i], act: 'n', doc: raws[i], skip: skip[ids[i]]}
			}
			_, err := b.commit(ctx, coll, d, ops)
			var stale *staleError
			var dup *dupError
			switch {
			case errors.As(err, &stale):
				// changed since the page was read: index what is there now
				now, gerr := b.get(ctx, coll, ids[stale.op])
				if errors.Is(gerr, ErrNoDoc) {
					ids, raws = slices.Delete(ids, stale.op, stale.op+1), slices.Delete(raws, stale.op, stale.op+1)
					if len(ids) == 0 {
						return nil
					}
				} else if gerr != nil {
					return gerr
				} else {
					raws[stale.op] = now
				}
			case errors.As(err, &dup):
				id := ids[dup.op]
				log.Printf("dopdb: %s[%s]: the value of unique field %q is already held by another document; "+
					"left unindexed until one of them changes", coll, id, dup.field)
				skip[id] = append(skip[id], dup.field)
			default:
				return err
			}
		}
	})
}

// RebuildIndexes drops the owner and unique indexes of this collection and builds
// exactly what is declared now. Use it to stop enforcing a removed `unique` tag, to
// change the owner field, or after writing documents behind dopdb's back. Reads and
// writes are served meanwhile, but uniqueness is not guaranteed until it returns.
func (c *Collection[K, V]) RebuildIndexes(ctx context.Context) error {
	b := c.backendRaw("")
	if err := b.open(ctx); err != nil {
		return err
	}
	b.buildMu.Lock()
	defer b.buildMu.Unlock()
	d := localDecl(c.coll)
	b.cacheDecl(c.coll, d)
	for _, pattern := range []string{b.key.uniq(c.coll, ""), b.key.owned(c.coll, "")} {
		keys, err := b.scanKeys(ctx, escapeGlob(pattern)+"*")
		if err != nil {
			return err
		}
		for len(keys) > 0 {
			n := min(len(keys), 500)
			if err := b.rdb.Del(ctx, keys[:n]...).Err(); err != nil {
				return err
			}
			keys = keys[n:]
		}
	}
	return b.declare(ctx, c.coll, d)
}
