package dopdb

import (
	"encoding/hex"
	"encoding/json"
	"math/rand"
	"os"
	"reflect"
	"testing"
	"time"
)

// These run spec/ against the Go engine; ts/test/spec.test.ts runs the same files against
// the TypeScript one. Neither needs a server.

func vector(t *testing.T, name string, out any) {
	t.Helper()
	b, err := os.ReadFile("spec/" + name)
	if err == nil {
		err = json.Unmarshal(b, out)
	}
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
}

func TestSpecCommands(t *testing.T) {
	var want []struct {
		Name, Kind, Key string
		Bit             int
		Write           bool
	}
	vector(t, "commands.json", &want)
	if len(want) != len(commands) {
		t.Fatalf("spec has %d commands, Go has %d", len(want), len(commands))
	}
	rules := map[KeyRule]string{NoKey: "none", OneKey: "one", ManyKeys: "many"}
	var reads, writes Perm
	for _, w := range want {
		c, ok := LookupCommand(w.Name)
		if !ok || c.Bit != 1<<w.Bit || c.Kind.String() != w.Kind || c.Write != w.Write || rules[c.Key] != w.Key {
			t.Errorf("%s: spec %+v, Go %+v", w.Name, w, c)
		}
		if c.Write {
			writes |= c.Bit
		} else {
			reads |= c.Bit
		}
	}
	if reads != ReadOnly || writes != Writes {
		t.Error("ReadOnly/Writes disagree with the table")
	}
}

func TestSpecCodec(t *testing.T) {
	var v struct{ Encode, Dates [][2]string }
	vector(t, "vectors/codec.json", &v)
	for _, c := range v.Encode {
		x, err := parseJSON([]byte(c[0]))
		if err != nil {
			t.Fatalf("%s: %v", c[0], err)
		}
		b, err := encodeValue(x)
		if got := hex.EncodeToString(b); err != nil || got != c[1] {
			t.Errorf("%s = %s want %s (%v)", c[0], got, c[1], err)
			continue
		}
		var back any
		if err := decodeCBOR(b, &back); err != nil || !equalValues(back, x) {
			t.Errorf("%s decodes to %v (%v)", c[0], back, err)
		}
		if fast, err := cborValue(string(b)); err != nil || !equalValues(fast, x) {
			t.Errorf("cborValue(%s) = %v (%v)", c[0], fast, err)
		}
		if n, err := cborSkip(string(b), 0, 0); err != nil || n != len(b) {
			t.Errorf("cborSkip(%s) = %d want %d (%v)", c[0], n, len(b), err)
		}
	}
	for _, c := range v.Dates {
		at, _ := time.Parse(time.RFC3339Nano, c[0])
		if b, err := encodeValue(at); err != nil || hex.EncodeToString(b) != c[1] {
			t.Errorf("%s = %x want %s", c[0], b, c[1])
		}
	}
}

func TestSpecLayout(t *testing.T) {
	var v struct {
		Keys              [][4]any
		Names, Namespaces struct{ Good, Bad []string }
	}
	vector(t, "vectors/layout.json", &v)
	kinds := map[string]Kind{"string": KindString, "list": KindList, "set": KindSet, "zset": KindZSet}
	for _, c := range v.Keys {
		l, fn := newLayout(c[0].(string)), c[1].(string)
		a := []string{"", ""}
		for i, x := range c[2].([]any) {
			a[i] = x.(string)
		}
		var got string
		switch fn {
		case "docs":
			got = l.docs(a[0])
		case "uniq":
			got = l.uniq(a[0], a[1])
		case "owned":
			got = l.owned(a[0], a[1])
		case "events":
			got = l.events(a[0])
		case "meta":
			got = l.meta()
		default:
			got = l.entries(kinds[fn], a[0], Scope{Owner: a[1]})
		}
		if got != c[3] {
			t.Errorf("%s%v = %q want %q", fn, a, got, c[3])
		}
	}
	for _, n := range v.Names.Good {
		if err := checkName(n); err != nil {
			t.Error(err)
		}
	}
	for _, n := range v.Names.Bad {
		if checkName(n) == nil {
			t.Errorf("name %q accepted", n)
		}
	}
	for _, n := range v.Namespaces.Good {
		if err := checkNamespace(n); err != nil {
			t.Error(err)
		}
	}
	for _, n := range v.Namespaces.Bad {
		if checkNamespace(n) == nil {
			t.Errorf("namespace %q accepted", n)
		}
	}
}

func TestSpecIdentity(t *testing.T) {
	var v struct{ Identity [][2]any }
	vector(t, "vectors/tags.json", &v)
	for _, c := range v.Identity {
		x, err := parseJSON([]byte(c[0].(string)))
		if err != nil {
			t.Fatal(err)
		}
		got, ok := Identity(x)
		if want, has := c[1].(string); ok != has || got != want {
			t.Errorf("Identity(%s) = %q,%v want %v", c[0], got, ok, c[1])
		}
	}
	if s, ok := Identity(json.Number("1000000")); !ok || s != "1000000" {
		t.Errorf("Identity(json.Number) = %q", s)
	}
}

func TestSpecQuery(t *testing.T) {
	var v struct {
		Doc       map[string]any
		Match     [][2]json.RawMessage
		Refused   []json.RawMessage
		Ascending json.RawMessage
	}
	vector(t, "vectors/query.json", &v)
	at, _ := time.Parse(time.RFC3339, v.Doc["at"].(map[string]any)["$date"].(string))
	v.Doc["at"] = at
	raw, err := encodeValue(v.Doc)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range v.Match {
		f, err := parseObject(c[0])
		if err != nil {
			t.Fatalf("%s: %v", c[0], err)
		}
		if f, err = SanitizeFilter(f); err != nil {
			t.Errorf("%s: %v", c[0], err)
			continue
		}
		// through the lazy path, exactly as a scan does it
		d, err := pickFields(string(raw), filterFields(f, nil))
		if err != nil {
			t.Fatal(err)
		}
		d["_id"] = v.Doc["_id"]
		if got, want := matchFilter(d, f), string(c[1]) == "true"; got != want {
			t.Errorf("%s: got %v want %v", c[0], got, want)
		}
	}
	for _, c := range v.Refused {
		f, err := parseObject(c)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := SanitizeFilter(f); err == nil {
			t.Errorf("%s was accepted", c)
		}
	}
	x, _ := parseJSON(v.Ascending)
	want := x.([]any)
	rows := make([]row, len(want))
	for i, w := range want {
		rows[i] = row{id: "same", doc: M{"v": w}}
	}
	rand.Shuffle(len(rows), func(i, j int) { rows[i], rows[j] = rows[j], rows[i] })
	sortBy(rows, []SortKey{{Field: "v", Asc: true}})
	for i, w := range want {
		if !reflect.DeepEqual(rows[i].doc["v"], w) {
			t.Errorf("sorted[%d] = %v want %v", i, rows[i].doc["v"], w)
		}
	}
}

func TestSpecSQL(t *testing.T) {
	var v struct {
		Like    [][2]string
		Filters [][2]json.RawMessage
		Refused []string
	}
	vector(t, "vectors/sql.json", &v)
	for _, c := range v.Like {
		if got := likeToRegex(c[0]); got != c[1] {
			t.Errorf("LIKE %q = %q want %q", c[0], got, c[1])
		}
	}
	for _, c := range v.Filters {
		var stmt string
		_ = json.Unmarshal(c[0], &stmt)
		q, err := ParseSQL(stmt)
		if err != nil {
			t.Errorf("%s: %v", stmt, err)
			continue
		}
		want, _ := parseJSON(c[1])
		if !reflect.DeepEqual(normalize(q.Filter), want) {
			t.Errorf("%s\n got %#v\nwant %#v", stmt, q.Filter, want)
		}
	}
	for _, s := range v.Refused {
		if _, err := ParseSQL(s); err == nil {
			t.Errorf("%q was accepted", s)
		}
	}
}
