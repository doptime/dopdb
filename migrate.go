package dopdb

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// ----------------------------------------------------------------------------
// Migrating a namespace from dopdb v0.2 (key layout v1) to layout v2.
//
// THE OLD NAMESPACE IS ONLY READ. The data is copied into a new, empty namespace, so
// going back means pointing the configuration at the old name again. The new one is
// stamped with its layout version last: a copy that died half way is refused by every
// dopdb process instead of being served as if it were complete.
//
// What changes on the way:
//
//	<ns>:<coll>                 -> <new>:h:<coll>
//	<ns>:<coll>:<key>           -> <new>:{s,l,t,z}:<coll>:<key>
//	  ... claimed in __owner    -> <new>:{s,l,t,z}:<coll>@<owner>:<key>
//	<ns>:<coll>:__uniq:<field>  -> not copied; rebuilt from the documents on first use
//	every CBOR value            -> re-encoded, so that both engines read it alike
//	                               (sorted set members are plain strings, copied as is)
//
// The last line matters as much as the keys: v0.2's TypeScript engine stored
// millisecond timestamps as floats, which Go could not read into an int64, and
// spelled equal set members differently from Go.
// ----------------------------------------------------------------------------

// MigrateOptions configures MigrateV1.
type MigrateOptions struct {
	From, To string            // namespaces; To must be empty
	Rename   map[string]string // old collection name -> new one, for names v2 refuses
	Apply    bool              // false: read and check everything, write nothing
}

// MigratedCollection is one line of the report.
type MigratedCollection struct {
	From, To string
	Kind     Kind
	Keys     int // documents of a hash collection, entries of the others
	Owned    int // entries moved under their owner's prefix
}

// MigrateReport says what was, or would be, copied.
type MigrateReport struct {
	Collections []MigratedCollection
	Problems    []string // anything here stops the copy before it starts
	Notes       []string // worth reading, but not an obstacle
	Applied     bool
}

type migration struct {
	src    *redis.Client
	dst    *kvBackend
	opt    MigrateOptions
	prefix string // "<from>:"
	owners map[string]map[string]string
	cols   map[string]*MigratedCollection
	rep    *MigrateReport
	noted  map[string]bool
	write  bool
}

// MigrateV1 copies a layout v1 namespace to layout v2. It always makes a full
// checking pass first and copies only when that pass found no problem. Stop the
// writers before applying: what they write to the old namespace meanwhile stays there.
func MigrateV1(ctx context.Context, rdb *redis.Client, opt MigrateOptions) (*MigrateReport, error) {
	if opt.From == "" || opt.To == "" || opt.From == opt.To {
		return nil, fmt.Errorf("%w: From and To must be two different namespaces", ErrInvalid)
	}
	if err := checkNamespace(opt.To); err != nil {
		return nil, err
	}
	dst := newBackend(rdb, opt.To)
	if v, err := rdb.HGet(ctx, opt.From+":m", "layout").Result(); err == nil {
		return nil, fmt.Errorf("%w: namespace %q is already on layout %s", ErrInvalid, opt.From, v)
	}
	busy, err := dst.scanKeys(ctx, escapeGlob(dst.key.prefix)+"*")
	if err != nil {
		return nil, err
	}
	if len(busy) > 0 {
		return nil, fmt.Errorf("%w: the target namespace %q is not empty (e.g. %q)", ErrInvalid, opt.To, busy[0])
	}
	m := &migration{src: rdb, dst: dst, opt: opt, prefix: opt.From + ":"}
	keys, err := dst.scanKeys(ctx, escapeGlob(m.prefix)+"*")
	if err != nil {
		return nil, err
	}
	for _, m.write = range []bool{false, true} {
		m.rep = &MigrateReport{Applied: m.write}
		m.cols, m.noted, m.owners = map[string]*MigratedCollection{}, map[string]bool{}, map[string]map[string]string{}
		if err := m.pass(ctx, keys); err != nil {
			return m.report(), err
		}
		if !opt.Apply || len(m.rep.Problems) > 0 {
			break
		}
	}
	if m.write && len(m.rep.Problems) > 0 {
		return m.report(), fmt.Errorf("dopdb: the data changed while it was being copied; stop the writers, empty %q and start again", opt.To)
	}
	if opt.Apply && len(m.rep.Problems) == 0 {
		return m.report(), rdb.HSet(ctx, dst.key.meta(), "layout", layoutVersion).Err()
	}
	return m.report(), nil
}

func (m *migration) report() *MigrateReport {
	m.rep.Collections = m.rep.Collections[:0]
	for _, c := range m.cols {
		m.rep.Collections = append(m.rep.Collections, *c)
	}
	sort.Slice(m.rep.Collections, func(i, j int) bool {
		a, b := m.rep.Collections[i], m.rep.Collections[j]
		return a.To+a.Kind.String() < b.To+b.Kind.String()
	})
	return m.rep
}

func (m *migration) problem(format string, args ...any) {
	if s := fmt.Sprintf(format, args...); !m.noted[s] {
		m.noted[s] = true
		m.rep.Problems = append(m.rep.Problems, s)
	}
}

func (m *migration) note(format string, args ...any) {
	if s := fmt.Sprintf(format, args...); !m.noted[s] {
		m.noted[s] = true
		m.rep.Notes = append(m.rep.Notes, s)
	}
}

func (m *migration) pass(ctx context.Context, keys []string) error {
	// the ownership claims first: they decide where the entries go
	for _, k := range keys {
		coll, ok := strings.CutSuffix(strings.TrimPrefix(k, m.prefix), ":__owner")
		if !ok {
			continue
		}
		claims, err := m.src.HGetAll(ctx, k).Result()
		if err != nil {
			return fmt.Errorf("%s: %w", k, err)
		}
		for key, claim := range claims {
			claims[key], _, _ = strings.Cut(claim, "\x1f") // "<owner>\x1f<unixMillis>"
		}
		m.owners[coll] = claims
	}
	for _, k := range keys {
		rest := strings.TrimPrefix(k, m.prefix)
		if strings.HasSuffix(rest, ":__owner") || strings.Contains(rest, ":__uniq:") {
			continue
		}
		kind, err := m.src.Type(ctx, k).Result()
		if err != nil {
			return fmt.Errorf("%s: %w", k, err)
		}
		switch kind {
		case "none": // expired since the listing
		case "hash":
			err = m.hash(ctx, k, rest)
		case "string", "list", "set", "zset":
			err = m.entry(ctx, k, rest, map[string]Kind{"string": KindString, "list": KindList, "set": KindSet, "zset": KindZSet}[kind])
		default:
			m.problem("%s has type %s, which dopdb never writes", k, kind)
		}
		if err != nil {
			return fmt.Errorf("%s: %w", k, err)
		}
	}
	return nil
}

// target registers a collection and returns its report line, or nil if its name is
// not legal under v2.
func (m *migration) target(old string, kind Kind) *MigratedCollection {
	name := old
	if to, ok := m.opt.Rename[old]; ok {
		name = to
	}
	if err := checkName(name); err != nil {
		m.problem("%s collection %q needs a new name (-rename %q): %v", kind, old, old+"=...", err)
		return nil
	}
	id := string(rune(kind)) + ":" + name
	c := m.cols[id]
	if c == nil {
		c = &MigratedCollection{From: old, To: name, Kind: kind}
		m.cols[id] = c
	} else if c.From != old {
		m.problem("collections %q and %q would both become %q", c.From, old, name)
		return nil
	}
	return c
}

func (m *migration) hash(ctx context.Context, key, coll string) error {
	c := m.target(coll, KindHash)
	if c == nil {
		return nil
	}
	seen := map[string]bool{}
	dst := m.dst.key.docs(c.To)
	err := m.scan(ctx, "HSCAN", key, func(flat []string) error {
		args := make([]any, 0, len(flat))
		for i := 0; i+1 < len(flat); i += 2 {
			doc, err := decodeDoc([]byte(flat[i+1]))
			if err != nil {
				m.problem("%s[%s] is not a CBOR document: %v", key, flat[i], err)
				continue
			}
			raw, err := encodeValue(doc)
			if err != nil {
				m.problem("%s[%s] cannot be re-encoded: %v", key, flat[i], err)
				continue
			}
			if flat[i] == "" {
				m.note("%s: a document with an empty id is unreachable in v0.3", key)
			}
			if !seen[flat[i]] {
				seen[flat[i]] = true
				c.Keys++
			}
			args = append(args, flat[i], raw)
		}
		if !m.write || len(args) == 0 {
			return nil
		}
		return m.src.HSet(ctx, dst, args...).Err()
	})
	if err != nil {
		return err
	}
	return m.expire(ctx, key, dst)
}

func (m *migration) entry(ctx context.Context, key, rest string, kind Kind) error {
	coll, name := m.split(rest)
	if name == "" {
		m.note("%s is a bare %s without an entry name; skipped", key, kind)
		return nil
	}
	c := m.target(coll, kind)
	if c == nil {
		return nil
	}
	c.Keys++
	var s Scope
	if claims, scoped := m.owners[coll]; scoped {
		if s.Owner = claims[name]; s.Owner != "" {
			c.Owned++
		} else {
			m.note("%s collection %q is owner-scoped, but some of its entries (e.g. %q) have no owner: "+
				"they stay outside every user's key space, reachable only from server code", kind, coll, name)
		}
	}
	dst := m.dst.key.entries(kind, c.To, s) + name
	var err error
	switch kind {
	case KindString:
		var raw string
		if raw, err = m.src.Get(ctx, key).Result(); err == nil {
			err = m.put(ctx, key, dst, "SET", []string{raw})
		} else if isRedisNil(err) {
			return nil
		}
	case KindList:
		for at := int64(0); err == nil; at += scanPage {
			var page []string
			page, err = m.src.LRange(ctx, key, at, at+scanPage-1).Result()
			if err == nil {
				err = m.put(ctx, key, dst, "RPUSH", page)
			}
			if len(page) < scanPage {
				break
			}
		}
	case KindSet:
		err = m.scan(ctx, "SSCAN", key, func(page []string) error { return m.put(ctx, key, dst, "SADD", page) })
	case KindZSet:
		err = m.scan(ctx, "ZSCAN", key, func(page []string) error { return m.putScored(ctx, dst, page) })
	}
	if err != nil {
		return err
	}
	return m.expire(ctx, key, dst)
}

// split tells the collection from the entry name. v1 allowed ':' in both, so the
// first ':' decides unless -rename names a longer collection.
func (m *migration) split(rest string) (coll, name string) {
	for old := range m.opt.Rename {
		if strings.HasPrefix(rest, old+":") && len(old) > len(coll) {
			coll = old
		}
	}
	for old := range m.owners {
		if strings.HasPrefix(rest, old+":") && len(old) > len(coll) {
			coll = old
		}
	}
	if coll == "" {
		coll, name, _ = strings.Cut(rest, ":")
		return coll, name
	}
	return coll, rest[len(coll)+1:]
}

// put re-encodes one page of values and writes them with cmd.
func (m *migration) put(ctx context.Context, src, dst, cmd string, page []string) error {
	args := []any{cmd, dst}
	for _, stored := range page {
		var v any
		err := decodeCBOR([]byte(stored), &v)
		var raw []byte
		if err == nil {
			raw, err = encodeValue(v)
		}
		if err != nil {
			m.problem("%s holds a value that is not CBOR: %v", src, err)
			continue
		}
		args = append(args, raw)
	}
	if !m.write || len(args) == 2 {
		return nil
	}
	return m.src.Do(ctx, args...).Err()
}

// putScored copies one page of a sorted set, which ZSCAN gives as member, score, ...
// Members are plain strings in both layouts, so they are copied as they are.
func (m *migration) putScored(ctx context.Context, dst string, page []string) error {
	if !m.write || len(page) == 0 {
		return nil
	}
	args := []any{"ZADD", dst}
	for i := 0; i+1 < len(page); i += 2 {
		args = append(args, page[i+1], page[i])
	}
	return m.src.Do(ctx, args...).Err()
}

func (m *migration) scan(ctx context.Context, cmd, key string, fn func(page []string) error) error {
	for cursor := "0"; ; {
		page, next, err := m.dst.scanCmd(ctx, cmd, key, cursor, "COUNT", scanPage)
		if err != nil {
			return err
		}
		if err := fn(page); err != nil {
			return err
		}
		if cursor = next; cursor == "0" {
			return nil
		}
	}
}

// expire carries a time to live over.
func (m *migration) expire(ctx context.Context, src, dst string) error {
	ttl, err := m.src.Do(ctx, "PTTL", src).Int64()
	if err != nil || ttl <= 0 || !m.write {
		return err
	}
	return m.src.PExpire(ctx, dst, time.Duration(ttl)*time.Millisecond).Err()
}

// String renders the report for a terminal.
func (r *MigrateReport) String() string {
	var b strings.Builder
	for _, c := range r.Collections {
		name := c.To
		if c.From != c.To {
			name = c.From + " -> " + c.To
		}
		fmt.Fprintf(&b, "  %-7s %-32s %8d", c.Kind, name, c.Keys)
		if c.Owned > 0 {
			fmt.Fprintf(&b, "  (%d under their owner)", c.Owned)
		}
		b.WriteByte('\n')
	}
	for _, list := range []struct {
		title string
		lines []string
	}{{"problems", r.Problems}, {"notes", r.Notes}} {
		if len(list.lines) == 0 {
			continue
		}
		lines := slices.Clone(list.lines)
		fmt.Fprintf(&b, "\n%s:\n", list.title)
		if n := len(lines); n > 20 {
			lines = append(lines[:20], fmt.Sprintf("... and %d more", n-20))
		}
		for _, l := range lines {
			fmt.Fprintf(&b, "  - %s\n", l)
		}
	}
	return b.String()
}
