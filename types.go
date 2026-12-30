package dopdb

import (
	"errors"
	"fmt"
)

// ----------------------------------------------------------------------------
// Core types and sentinels.
//
// The Store / Codec abstraction was removed: dopdb is now bound directly to
// KVRocks (no swappable backend, no in-memory store). What remains here are the
// engine-neutral data types the rest of the framework speaks — filters, query
// shaping, index declarations — plus the sentinel errors callers match with
// errors.Is. Keeping these out of the KVRocks-specific file means the HTTP
// layer, the modifiers, and the sanitizer do not import the redis client.
// ----------------------------------------------------------------------------

// ErrNoDoc is the canonical "document/field not found" error. Callers match it
// with errors.Is so the storage engine can change without rewriting handling.
var ErrNoDoc = errors.New("dopdb: document not found")

// ErrForbidden is returned when a row-level ownership check fails (the caller
// tried to read or overwrite a document owned by someone else).
var ErrForbidden = errors.New("dopdb: forbidden")

// ErrDuplicate is returned when a write would break an `index:"unique"`
// declaration. Mongo surfaced this as driver error E11000; on KVRocks dopdb
// enforces it itself (see index.go), so it needs a sentinel of its own.
var ErrDuplicate = errors.New("dopdb: duplicate key")

// ErrInvalid marks every error that is the caller's mistake: a malformed body, an
// operator outside the allowlist, an illegal name. HTTP answers 400. (These used to
// arrive as anonymous errors and so as 500 — a client bug reported as an outage.)
var ErrInvalid = errors.New("dopdb: invalid request")

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

// ErrReservedKey is no longer returned: key layout v2 has no reserved entry names
// (see layout.go).
//
// Deprecated: kept so existing errors.Is checks compile.
var ErrReservedKey = errors.New("dopdb: reserved key name")

// ErrFieldType is returned when an increment targets a field that holds a
// non-numeric value. Mongo's $inc refused this; silently overwriting the value
// with a number would destroy data.
var ErrFieldType = errors.New("dopdb: field is not numeric")

// M is a free-form document/filter/update map, intentionally identical in shape
// to a JSON object so the wire protocol is a trivial conversion.
type M = map[string]any

// FindOpt carries the optional shaping of a Find query. All fields are optional.
type FindOpt struct {
	// Sort: field -> +1 ascending / -1 descending. Order is not guaranteed
	// across map iteration; for multi-key sorts use SortKeys.
	Sort     M
	SortKeys []SortKey
	Limit    int64
	Skip     int64
	// Projection: field -> 1 (include) / 0 (exclude). Optional.
	Projection M
}

// SortKey is an ordered sort directive (use when sort order matters).
type SortKey struct {
	Field string
	Asc   bool
}
