package dopdb

import (
	"strings"
	"sync"
)

// ----------------------------------------------------------------------------
// Owner scope (row-level isolation).
//
// A collection declares which document field carries the owner and which verified
// JWT claim supplies the caller's identity. From then on every HTTP request against
// it runs inside a Scope, which the client can neither widen nor omit.
//
//   - Hash collections: the scope is checked against the stored document inside the
//     same atomic commit as the write, and collection-wide reads start from the
//     owner index, so they cost what the caller owns, not what everybody owns.
//   - String/List/Set/ZSet: the scope is part of the key (layout.go).
// ----------------------------------------------------------------------------

// Scope restricts an operation to one owner's data. The zero Scope is unrestricted.
type Scope struct {
	Field string // document field holding the owner, e.g. "owner"
	Owner string // the caller's identity; see identity()
}

// On reports whether the scope restricts anything.
func (s Scope) On() bool { return s.Owner != "" }

type scopePolicy struct {
	field string // field on the document, e.g. "owner"
	claim string // JWT claim name, e.g. "uid"
}

var (
	ownerScopes   = map[string]scopePolicy{}
	ownerScopesMu sync.RWMutex
)

// SetOwnerScope declares that collection coll is row-isolated: over HTTP a caller
// reaches only documents whose top-level docField equals the caller's jwtClaim.
// Call it at startup, beside the collection's definition.
func SetOwnerScope(coll, docField, jwtClaim string) {
	if docField == "" || jwtClaim == "" || strings.ContainsAny(docField, ".$") {
		panic("dopdb: SetOwnerScope(" + coll + "): docField must be a top-level field name and jwtClaim must be set")
	}
	ownerScopesMu.Lock()
	defer ownerScopesMu.Unlock()
	ownerScopes[coll] = scopePolicy{field: docField, claim: jwtClaim}
}

// OwnerScope returns the mandatory scope for coll given the caller's claims. ok is
// false when the collection is scoped but the claims identify nobody — the claim is
// absent, null or empty. Callers MUST treat that as "deny".
func OwnerScope(coll string, claims map[string]any) (scope Scope, ok bool) {
	ownerScopesMu.RLock()
	p, scoped := ownerScopes[coll]
	ownerScopesMu.RUnlock()
	if !scoped {
		return Scope{}, true
	}
	id, ok := identity(claims[p.claim])
	if !ok {
		return Scope{}, false
	}
	return Scope{Field: p.field, Owner: id}, true
}

// IsOwnerScoped reports whether coll has a row-isolation policy.
func IsOwnerScoped(coll string) bool { return ownerFieldOf(coll) != "" }

func ownerFieldOf(coll string) string {
	ownerScopesMu.RLock()
	defer ownerScopesMu.RUnlock()
	return ownerScopes[coll].field
}

// ownerOf reads the owner of a stored document ("" when it has none).
func ownerOf(raw, field string) (string, error) {
	if field == "" || raw == "" {
		return "", nil
	}
	v, _, err := fieldOf(raw, field)
	if err != nil {
		return "", err
	}
	id, _ := identity(v)
	return id, nil
}

// owns reports whether the scope covers a stored document. A document with no owner
// belongs to nobody, so no scoped caller may touch it. (v0.2 let whoever wrote to it
// first take it over.)
func (s Scope) owns(raw string) (bool, error) {
	if !s.On() {
		return true, nil
	}
	o, err := ownerOf(raw, s.Field)
	return o == s.Owner, err
}
