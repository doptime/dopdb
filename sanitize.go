package dopdb

import (
	"math"
	"strings"
)

// ----------------------------------------------------------------------------
// Filter sanitization.
//
// In Redis/doptime the frontend could only invoke a CLOSED set of verbs, so a
// per-key on/off whitelist was a sufficient safety model. FIND reopened that
// surface: a filter is an arbitrary document supplied by the caller.
//
// On KVRocks the filter is no longer handed to a database — query.go evaluates
// it in this process (see the dialect note below). That removes the server-side
// injection class outright, but NOT the need for this function: an unbounded
// filter is still a denial-of-service surface (pathological nesting, operators
// with no bounded cost) and the allowlist is what keeps the accepted dialect
// identical to the one the TypeScript engine implements. Anything outside the
// list is rejected here rather than silently ignored downstream.
//
// The operator names are unchanged from the Mongo build on purpose: the HTTP
// wire protocol, the typed clients and the docs all speak this dialect, and the
// storage swap was not a reason to break them. The evaluator in query.go accepts
// exactly this set.
// ----------------------------------------------------------------------------

// allowedQueryOps are filter operators considered safe to accept from callers.
var allowedQueryOps = map[string]bool{
	// comparison
	"$eq": true, "$ne": true, "$gt": true, "$gte": true,
	"$lt": true, "$lte": true, "$in": true, "$nin": true,
	// logical
	"$and": true, "$or": true, "$nor": true, "$not": true,
	// element
	"$exists": true, "$type": true,
	// array
	"$all": true, "$elemMatch": true, "$size": true,
	// evaluation (safe subset)
	"$regex": true, "$options": true, "$mod": true,
}

// forbiddenOps are operators that executed code, performed writes, or traversed
// collections in the Mongo dialect. query.go implements none of them, so they
// could simply fall through the allowlist — they are named explicitly anyway,
// because a filter that contains one is a caller expecting behaviour dopdb will
// not provide, and a clear error beats a silent empty result set.
var forbiddenOps = map[string]bool{
	"$where": true, "$function": true, "$accumulator": true,
	"$expr":   true, // $expr can embed $function/$let; disallow wholesale
	"$lookup": true, "$graphLookup": true, "$unionWith": true,
	"$merge": true, "$out": true, "$facet": true,
}

// SanitizeFilter validates a query filter, returning a safe copy or an ErrInvalid.
// The original is not mutated.
//
// It checks operands, not only names. {$regex: "("}, {$in: 3} or {$mod: [0, 1]} used to
// pass here and then quietly match nothing — or, for a divisor of 0.5, panic. A filter
// that cannot mean anything is answered with an error that says so.
func SanitizeFilter(filter M) (M, error) {
	if filter == nil {
		return M{}, nil
	}
	out, err := sanitizeDoc(filter, 0)
	if err != nil {
		return nil, err
	}
	return out.(M), nil
}

const maxFilterDepth = 12

func sanitizeDoc(v any, depth int) (any, error) {
	if depth > maxFilterDepth {
		return nil, invalid("filter nested too deeply (>%d)", maxFilterDepth)
	}
	switch t := v.(type) {
	case M: // note: M is an alias of map[string]any, so this also covers plain maps
		out := make(M, len(t))
		for k, val := range t {
			if err := checkKey(k); err != nil {
				return nil, err
			}
			sv, err := sanitizeDoc(val, depth+1)
			if err != nil {
				return nil, err
			}
			if err := checkOperand(k, sv, t); err != nil {
				return nil, err
			}
			out[k] = sv
		}
		return out, nil
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			sv, err := sanitizeDoc(e, depth+1)
			if err != nil {
				return nil, err
			}
			out[i] = sv
		}
		return out, nil
	default:
		return normalize(v), nil // scalar leaf
	}
}

func checkKey(k string) error {
	if !strings.HasPrefix(k, "$") {
		if strings.Contains(k, "$") {
			return invalid("illegal field path %q", k)
		}
		return nil
	}
	if forbiddenOps[k] {
		return invalid("operator %q is not permitted", k)
	}
	if !allowedQueryOps[k] {
		return invalid("operator %q is not in the query allowlist", k)
	}
	return nil
}

// checkOperand rejects an operator whose operand cannot mean anything.
func checkOperand(op string, v any, siblings M) error {
	list, isList := v.([]any)
	obj, isObj := v.(map[string]any)
	bad := func(want string) error { return invalid("%s needs %s", op, want) }
	switch op {
	case "$and", "$or", "$nor":
		for _, e := range list {
			if _, ok := e.(map[string]any); !ok {
				isList = false
			}
		}
		if !isList {
			return bad("a list of filters")
		}
	case "$in", "$nin", "$all":
		if !isList {
			return bad("a list")
		}
	case "$exists":
		if _, ok := v.(bool); !ok {
			return bad("true or false")
		}
	case "$size":
		if _, ok := asFloat(v); !ok {
			return bad("a number")
		}
	case "$type":
		if s, ok := v.(string); !ok || !knownTypes[strings.ToLower(s)] {
			return bad("a type name such as \"string\" or \"number\"")
		}
	case "$elemMatch":
		if !isObj {
			return bad("a filter")
		}
	case "$not":
		if _, ok := operatorDoc(obj); !isObj || !ok {
			return bad("an operator document such as {$gt: 3}")
		}
	case "$mod":
		if len(list) == 2 {
			div, ok1 := asFloat(list[0])
			_, ok2 := asFloat(list[1])
			if ok1 && ok2 && math.Trunc(div) != 0 {
				return nil
			}
		}
		return bad("[divisor, remainder] with a non-zero divisor")
	case "$options":
		s, ok := v.(string)
		if _, has := siblings["$regex"]; !ok || !has || strings.Trim(s, "ims") != "" {
			return bad("$regex beside it and only the flags i, m and s")
		}
	case "$regex":
		pat, ok := v.(string)
		if !ok || len(pat) > maxRegexLen {
			return bad("a pattern of at most 512 bytes")
		}
		if compileRegex(pat, "") == nil {
			return invalid("$regex %q is not a valid pattern (RE2 syntax: no lookaround, no backreferences)", pat)
		}
	}
	return nil
}

var knownTypes = map[string]bool{
	"number": true, "double": true, "int": true, "long": true, "decimal": true,
	"bool": true, "boolean": true, "string": true, "array": true, "object": true,
	"null": true, "date": true, "timestamp": true,
}
