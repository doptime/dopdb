package dopdb

import (
	"errors"
	"math"
	"strings"
)

// ----------------------------------------------------------------------------
// Lazy document access.
//
// A scan used to decode every document in full — a map, a boxed value per field, a
// string per string — to look at one or two of them and throw the rest away. That
// was most of the CPU cost of FIND. CBOR items carry their length, so a field can
// be stepped over without being decoded: these helpers walk the top level of a
// document in place and decode only what the filter and the sort actually name.
//
// Everything here is an optimisation with a fallback. Input it does not recognise
// goes to the full decoder, which stays the single authority on what a document
// means (FuzzPickFields checks the two agree).
// ----------------------------------------------------------------------------

var errMalformed = errors.New("dopdb: malformed document")

const maxNesting = 64

// cborHead reads one item head: major type, additional info, argument, next index.
func cborHead(s string, i int) (major, info byte, arg uint64, next int, err error) {
	if i >= len(s) {
		return 0, 0, 0, 0, errMalformed
	}
	c := s[i]
	i++
	major, info = c>>5, c&31
	switch {
	case info < 24:
		return major, info, uint64(info), i, nil
	case info < 28:
		n := 1 << (info - 24)
		if len(s)-i < n {
			return 0, 0, 0, 0, errMalformed
		}
		for k := 0; k < n; k++ {
			arg = arg<<8 | uint64(s[i+k])
		}
		return major, info, arg, i + n, nil
	case info == 31:
		return major, info, 0, i, nil
	}
	return 0, 0, 0, 0, errMalformed
}

// cborSkip returns the index just past the item at i.
func cborSkip(s string, i, depth int) (int, error) {
	if depth > maxNesting {
		return 0, errMalformed
	}
	major, info, arg, i, err := cborHead(s, i)
	if err != nil {
		return 0, err
	}
	switch major {
	case 0, 1:
		return i, nil
	case 7:
		return i, nil
	case 6:
		return cborSkip(s, i, depth+1)
	case 2, 3:
		if info != 31 {
			if arg > uint64(len(s)-i) {
				return 0, errMalformed
			}
			return i + int(arg), nil
		}
	case 5:
		if info != 31 {
			if arg > uint64(len(s)) {
				return 0, errMalformed
			}
			arg *= 2
		}
	}
	for n := uint64(0); info == 31 || n < arg; n++ {
		if info == 31 {
			if i >= len(s) {
				return 0, errMalformed
			}
			if s[i] == 0xff {
				return i + 1, nil
			}
		}
		if i, err = cborSkip(s, i, depth+1); err != nil {
			return 0, err
		}
	}
	return i, nil
}

// cborFields calls fn for each top-level (key, value) of a document, giving the value's
// byte range. fn returning false stops the walk. ok is false when the document has
// a shape this walker does not handle; the caller then decodes it in full.
func cborFields(s string, fn func(key string, from, to int) bool) (ok bool) {
	major, info, n, i, err := cborHead(s, 0)
	if err != nil || major != 5 || info == 31 {
		return false
	}
	for ; n > 0; n-- {
		km, ki, kl, ks, err := cborHead(s, i)
		if err != nil || km != 3 || ki == 31 || kl > uint64(len(s)-ks) {
			return false
		}
		from := ks + int(kl)
		to, err := cborSkip(s, from, 0)
		if err != nil {
			return false
		}
		if !fn(s[ks:from], from, to) {
			return true
		}
		i = to
	}
	return i == len(s)
}

// cborValue decodes one item, taking the short way for the common scalars.
func cborValue(s string) (any, error) {
	major, info, arg, i, err := cborHead(s, 0)
	if err != nil {
		return nil, err
	}
	switch {
	case major == 0:
		return arg, nil
	case major == 1 && arg <= math.MaxInt64:
		return -1 - int64(arg), nil
	case major == 3 && info != 31 && arg == uint64(len(s)-i):
		return s[i:], nil
	case major == 7 && (info == 20 || info == 21):
		return info == 21, nil
	case major == 7 && info == 27:
		return math.Float64frombits(arg), nil
	}
	var v any
	err = decodeCBOR([]byte(s), &v)
	return v, err
}

// pickFields decodes the wanted top-level fields of a stored document. A string it
// returns is a slice of raw, so it must not outlive raw in anything long-lived.
func pickFields(raw string, want []string) (map[string]any, error) {
	return pickInto(make(map[string]any, len(want)+1), raw, want)
}

// pickInto is pickFields into a map the caller reuses: a scan that rejects 20 000
// documents should not allocate 20 000 maps.
func pickInto(out map[string]any, raw string, want []string) (map[string]any, error) {
	clear(out)
	left := len(want)
	var verr error
	ok := left == 0 || cborFields(raw, func(key string, from, to int) bool {
		for _, w := range want {
			if w == key {
				var v any
				if v, verr = cborValue(raw[from:to]); verr != nil {
					return false
				}
				out[w] = v
				left--
				break
			}
		}
		return left > 0
	})
	if ok && verr == nil {
		return out, nil
	}
	return decodeDoc([]byte(raw))
}

// fieldOf decodes one top-level field; ok is false when it is absent.
func fieldOf(raw, name string) (v any, ok bool, err error) {
	m, err := pickFields(raw, []string{name})
	if err != nil {
		return nil, false, err
	}
	v, ok = m[name]
	return v, ok, nil
}

// filterFields lists the top-level fields a filter and a sort look at.
func filterFields(filter M, keys []SortKey) []string {
	var out []string
	add := func(path string) {
		name, _, _ := strings.Cut(path, ".")
		if name == "_id" {
			return // the id is the hash field, not part of the document
		}
		for _, x := range out {
			if x == name {
				return
			}
		}
		out = append(out, name)
	}
	var walk func(M)
	walk = func(f M) {
		for k, v := range f {
			if !strings.HasPrefix(k, "$") {
				add(k)
				continue
			}
			if subs, ok := v.([]any); ok {
				for _, s := range subs {
					if m, ok := s.(map[string]any); ok {
						walk(m)
					}
				}
			}
		}
	}
	walk(filter)
	for _, k := range keys {
		add(k.Field)
	}
	return out
}

// spliceNumber replaces the number at path inside an encoded document without
// decoding the rest, so an increment cannot disturb its neighbours (a nanosecond
// timestamp or a 64-bit id survives even when the other engine's number type could
// not hold it). done is false when the path is absent or passes through something
// that is not a map; the caller then takes the decode/encode route.
func spliceNumber(raw, path string, next func(old any) (any, error)) (out string, done bool, err error) {
	base, sub := 0, raw
	parts := strings.Split(path, ".")
	for n, p := range parts {
		from, to := -1, -1
		if !cborFields(sub, func(key string, f, t int) bool {
			if key == p {
				from, to = f, t
			}
			return from < 0
		}) || from < 0 {
			return "", false, nil
		}
		base += from
		sub = sub[from:to]
		if n < len(parts)-1 {
			continue
		}
		old, err := cborValue(sub)
		if err != nil {
			return "", false, err
		}
		v, err := next(old)
		if err != nil {
			return "", false, err
		}
		enc, err := encodeCBOR(v)
		if err != nil {
			return "", false, err
		}
		return raw[:base] + string(enc) + raw[base+len(sub):], true, nil
	}
	return "", false, nil
}

// eventFrame / parseEvent are the change-event wire form the commit script builds:
// op char, "<len>:<id>", "<len>:<owner>", then the document's own CBOR bytes. No
// re-encoding on either side, and a delete still says whose document it was.
func parseEvent(s string) (op byte, id, owner, doc string, ok bool) {
	if len(s) < 1 {
		return 0, "", "", "", false
	}
	op, s = s[0], s[1:]
	take := func() (string, bool) {
		n, i := 0, 0
		for ; i < len(s) && s[i] >= '0' && s[i] <= '9' && n < 1<<28; i++ {
			n = n*10 + int(s[i]-'0')
		}
		if i == 0 || i >= len(s) || s[i] != ':' || n > len(s)-i-1 {
			return "", false
		}
		v := s[i+1 : i+1+n]
		s = s[i+1+n:]
		return v, true
	}
	if id, ok = take(); !ok {
		return 0, "", "", "", false
	}
	if owner, ok = take(); !ok {
		return 0, "", "", "", false
	}
	return op, id, owner, s, true
}

func eventFrame(op byte, id, owner, doc string) string {
	b := make([]byte, 0, len(id)+len(owner)+len(doc)+24)
	b = append(b, op)
	b = append(appendInt(b, len(id)), ':')
	b = append(b, id...)
	b = append(appendInt(b, len(owner)), ':')
	b = append(b, owner...)
	return string(append(b, doc...))
}

func appendInt(b []byte, n int) []byte {
	if n >= 10 {
		b = appendInt(b, n/10)
	}
	return append(b, byte('0'+n%10))
}
