package dopdb

import (
	"encoding/json"
	"math"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/fxamacker/cbor/v2"
)

// ----------------------------------------------------------------------------
// Storage codec: CBOR (RFC 8949).
//
// The Mongo build stored BSON. KVRocks stores opaque bytes, so dopdb owns the
// value format outright and uses CBOR: compact, self-describing, and — in
// canonical mode — deterministic, which matters here because Set members are
// deduplicated by their encoded bytes and unique-index claims are keyed by an
// encoded value.
//
// Field names come from the `json:"..."` struct tags (cbor/v2 falls back to the
// json tag when no `cbor` tag is present), so the on-disk field names are exactly
// the ones the HTTP JSON round-trip uses. That is why the former `bson:"..."`
// tags are simply gone rather than renamed.
// ----------------------------------------------------------------------------

var (
	// cborEnc is deterministic (canonical): sorted map keys, shortest-form
	// integers, definite lengths. Times are written as tagged RFC3339 strings so
	// they survive a round-trip into either time.Time or `any`.
	cborEnc cbor.EncMode
	// cborDec decodes untyped maps into map[string]any (the default is
	// map[any]any, which the query engine cannot walk).
	cborDec cbor.DecMode
)

func init() {
	eo := cbor.CanonicalEncOptions()
	eo.Time = cbor.TimeRFC3339Nano
	eo.TimeTag = cbor.EncTagRequired
	enc, err := eo.EncMode()
	if err != nil {
		panic("dopdb: cbor encoder: " + err.Error())
	}
	cborEnc = enc

	do := cbor.DecOptions{DefaultMapType: reflect.TypeOf(map[string]any(nil))}
	dec, err := do.DecMode()
	if err != nil {
		panic("dopdb: cbor decoder: " + err.Error())
	}
	cborDec = dec
}

// encodeCBOR marshals any value to the storage format.
func encodeCBOR(v any) ([]byte, error) { return cborEnc.Marshal(v) }

// encodeValue encodes a value whose BYTES are its identity: set members, list
// elements (LREM and LINSERT compare them) and unique-index slots.
func encodeValue(v any) ([]byte, error) { return encodeCBOR(normalize(v)) }

// maxSafeInt is the largest integer a float64 — hence a JavaScript number — holds
// exactly along with all its neighbours.
const maxSafeInt = 1<<53 - 1

// normalize gives equal values one representation: an integral number is an
// integer however it was spelled, and a time is in UTC.
//
// Without it the two engines disagree about identity. JSON has one number type;
// Go decodes 1 as float64(1) and used to store f9 3c00 where TypeScript stored 01,
// so SADD [1] from both left two members, LREM found nothing, and one unique value
// had two slots.
func normalize(v any) any {
	switch t := v.(type) {
	case json.Number:
		if n, err := strconv.ParseInt(string(t), 10, 64); err == nil {
			return n
		}
		if n, err := strconv.ParseUint(string(t), 10, 64); err == nil {
			return n
		}
		f, err := t.Float64()
		if err != nil {
			return string(t)
		}
		return normalize(f)
	case float64:
		if t == math.Trunc(t) && math.Abs(t) <= maxSafeInt {
			return int64(t)
		}
		return t
	case float32:
		return normalize(float64(t))
	case time.Time:
		return t.UTC()
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, x := range t {
			out[k] = normalize(x)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, x := range t {
			out[i] = normalize(x)
		}
		return out
	}
	return v
}

// parseJSON decodes a request body into normalized values, keeping 64-bit integers
// exact (encoding/json alone would round them through float64).
func parseJSON(b []byte) (any, error) {
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, invalid("invalid JSON body: %v", err)
	}
	if dec.More() {
		return nil, invalid("invalid JSON body: trailing data")
	}
	return normalize(v), nil
}

// parseObject is parseJSON for a body that must be an object. null, a list or a
// number is an error, never an empty object: "nothing" must not overwrite a stored
// document.
func parseObject(b []byte) (map[string]any, error) {
	v, err := parseJSON(b)
	if err != nil {
		return nil, err
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, invalid("the body must be a JSON object")
	}
	return m, nil
}

// decodeCBOR unmarshals storage bytes into out (a pointer).
func decodeCBOR(b []byte, out any) error { return cborDec.Unmarshal(b, out) }

// decodeDoc decodes a stored document into a generic map so the query engine and
// the index bookkeeping can inspect its fields without knowing V.
func decodeDoc(b []byte) (map[string]any, error) {
	m := map[string]any{}
	if len(b) == 0 {
		return m, nil
	}
	if err := cborDec.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	return m, nil
}

// Identity renders a JWT claim the way dopdb compares owners and builds keys from
// @-tags: strings as they are, numbers in plain decimal. ok is false for a claim that
// identifies nobody.
func Identity(claim any) (string, bool) { return identity(claim) }

// identity renders an owner — a JWT claim or a document field — as the one string
// ownership is compared by. ok is false for anything that cannot identify a caller
// (null, "", a list, an object): such a claim is a missing claim.
//
// It used to be fmt.Sprint, which prints a float claim of 1000000 as "1e+06" and an
// absent field as "<nil>".
func identity(v any) (string, bool) {
	switch t := normalize(v).(type) {
	case string:
		return t, t != ""
	case bool, nil, time.Time, map[string]any, []any:
		return "", false
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64), true
	default:
		rv := reflect.ValueOf(t)
		switch {
		case rv.CanInt():
			return strconv.FormatInt(rv.Int(), 10), true
		case rv.CanUint():
			return strconv.FormatUint(rv.Uint(), 10), true
		}
	}
	return "", false
}
