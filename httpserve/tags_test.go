package httpserve

import (
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"
)

// spec/vectors/tags.json, against this engine; ts/test/spec.test.ts runs it too.
func TestSpecTags(t *testing.T) {
	b, err := os.ReadFile("../spec/vectors/tags.json")
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Claims  Claims
		Keys    [][2]string
		Refused []string
	}
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.UseNumber() // as VerifyJWT does
	if err := dec.Decode(&v); err != nil {
		t.Fatal(err)
	}
	c := &ReqCtx{Claims: v.Claims}
	for _, k := range v.Keys {
		if got, err := c.replaceTags(k[0]); err != nil || got != k[1] {
			t.Errorf("%q = %q, %v; want %q", k[0], got, err, k[1])
		}
	}
	for _, k := range v.Refused {
		if got, err := c.replaceTags(k); err == nil {
			t.Errorf("%q = %q, want a refusal", k, got)
		}
	}
	for tag, want := range map[string]string{"@uuid": `^[0-9a-f-]{36}$`, "x:@nanoid": `^x:[\w-]{21}$`, "@nanoid8": `^[\w-]{8}$`} {
		if got, err := c.replaceTags(tag); err != nil || !regexp.MustCompile(want).MatchString(got) {
			t.Errorf("%q = %q, %v", tag, got, err)
		}
	}
}
