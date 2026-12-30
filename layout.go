package dopdb

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ----------------------------------------------------------------------------
// Key layout v2 — the only file that knows how a dopdb name becomes a Redis key.
// ts/src/layout.ts is its twin; spec/vectors/layout.json pins both.
//
//	<ns>:h:<coll>                  HASH   documents: field = id, value = CBOR
//	<ns>:s:<coll>:<key>            STRING one entry of a String collection
//	<ns>:l:<coll>:<key>            LIST   ... of a List collection
//	<ns>:t:<coll>:<key>            SET    ... of a Set collection
//	<ns>:z:<coll>:<key>            ZSET   ... of a ZSet collection
//	<ns>:s:<coll>@<owner>:<key>    the same four, for an owner-scoped collection
//	<ns>:u:<coll>:<field>          HASH   unique index: encoded value -> id
//	<ns>:o:<coll>:<owner>          SET    owner index: the ids one owner holds
//	<ns>:e:<coll>                  pub/sub channel for WATCH
//	<ns>:m                         HASH   layout version + index declarations
//
// WHY A TYPE TAG. Layout v1 put everything under "<ns>:<coll>...": the documents
// of collection "a:x" and the entry "x" of String collection "a" were one key,
// and an entry named "__owner" WAS the isolation index. Such names had to be
// blacklisted, and enumerating collection "a" also returned "a:x"'s entries. With
// the tag first and names that cannot contain ':' or '@', every key parses exactly
// one way. There are no reserved entry names any more: any non-empty key is legal.
//
// WHY THE OWNER IS IN THE KEY. A native list has no field to hold an owner, so v1
// kept a side hash of claims, with timestamps, a grace period and stale-claim
// takeover, checked in a separate round trip from the command it guarded. Naming
// the key after the owner makes isolation a property of the address instead of a
// check: there is nothing to race, nothing to clean up, and listing one user's
// entries is a prefix scan. (Hash documents keep one hash per collection, because
// trusted code must be able to reach any document by id; they get the owner index
// instead.)
// ----------------------------------------------------------------------------

const layoutVersion = "2"

// Kind is the Redis type behind a collection.
type Kind byte

const (
	KindHash   Kind = 'h'
	KindString Kind = 's'
	KindList   Kind = 'l'
	KindSet    Kind = 't'
	KindZSet   Kind = 'z'
)

func (k Kind) String() string {
	switch k {
	case KindHash:
		return "hash"
	case KindString:
		return "string"
	case KindList:
		return "list"
	case KindSet:
		return "set"
	case KindZSet:
		return "zset"
	}
	return "unknown"
}

type layout struct{ prefix string }

func newLayout(ns string) layout {
	if ns == "" {
		return layout{}
	}
	return layout{prefix: ns + ":"}
}

func (l layout) docs(coll string) string        { return l.prefix + "h:" + coll }
func (l layout) uniq(coll, field string) string { return l.prefix + "u:" + coll + ":" + field }
func (l layout) owned(coll, owner string) string {
	return l.prefix + "o:" + coll + ":" + escapeOwner(owner)
}
func (l layout) events(coll string) string { return l.prefix + "e:" + coll }
func (l layout) meta() string              { return l.prefix + "m" }

// entries is the prefix shared by every entry the caller can see.
func (l layout) entries(kind Kind, coll string, s Scope) string {
	p := l.prefix + string(rune(kind)) + ":" + coll
	if s.On() {
		p += "@" + escapeOwner(s.Owner)
	}
	return p + ":"
}

// checkName validates a collection name. The excluded characters are the ones the
// layout, URLs and Redis globs give a meaning to.
func checkName(name string) error {
	if name == "" {
		return fmt.Errorf("%w: empty collection name", ErrInvalid)
	}
	if !utf8.ValidString(name) || len(name) > 200 {
		return fmt.Errorf("%w: collection name %q must be valid UTF-8 of at most 200 bytes", ErrInvalid, name)
	}
	for _, r := range name {
		if strings.ContainsRune(":@/\\*?[]{}%#&+\"'`", r) || unicode.IsSpace(r) || unicode.IsControl(r) {
			return fmt.Errorf("%w: collection name %q may not contain %q", ErrInvalid, name, r)
		}
	}
	return nil
}

// checkNamespace validates a datasource namespace. ':' is refused because
// namespace "a:s" would overlap the String entries of namespace "a".
func checkNamespace(ns string) error {
	if strings.ContainsAny(ns, ":*?[]\\{} \t\r\n") {
		return fmt.Errorf("%w: namespace %q may not contain ':', whitespace or glob characters", ErrInvalid, ns)
	}
	return nil
}

// escapeOwner percent-encodes everything outside [A-Za-z0-9._~-], so an owner such
// as "a:b" or "x@y.io" cannot be confused with a separator or a glob.
func escapeOwner(s string) string {
	const hex = "0123456789ABCDEF"
	plain := true
	for i := 0; i < len(s) && plain; i++ {
		plain = unreserved(s[i])
	}
	if plain {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if c := s[i]; unreserved(c) {
			b.WriteByte(c)
		} else {
			b.WriteByte('%')
			b.WriteByte(hex[c>>4])
			b.WriteByte(hex[c&15])
		}
	}
	return b.String()
}

func unreserved(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
		c == '.' || c == '_' || c == '~' || c == '-'
}

// escapeGlob makes a literal safe inside a MATCH pattern.
func escapeGlob(s string) string {
	if !strings.ContainsAny(s, `*?[]\^`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if strings.IndexByte(`*?[]\^`, s[i]) >= 0 {
			b.WriteByte('\\')
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
