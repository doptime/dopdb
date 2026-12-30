package httpserve

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/doptime/dopdb"
)

// ReqCtx is the parsed, authenticated context of one request.
type ReqCtx struct {
	IsAPI  bool     // /api/<name> rather than /api/<cmd>/<coll>
	Cmd    string   // the command as sent; "API" for api calls
	Coll   string   // collection name, or the endpoint name
	Fields []string // ?f= values
	DB     string   // ?ds=; "" is the collection's own datasource

	Queries url.Values
	Params  map[string]any // api calls: query + body + "@" context
	Claims  Claims
	Body    []byte
}

// Field returns the first ?f= value (the document key for per-key commands).
func (c *ReqCtx) Field() string {
	if len(c.Fields) > 0 {
		return c.Fields[0]
	}
	return ""
}

// Server holds configuration for parsing and authenticating requests.
type Server struct {
	JWTSecret string
	cache     *tokenCache
}

// NewServer constructs a Server with the given JWT secret (HS256 key or RS256
// PEM public key).
func NewServer(jwtSecret string) *Server {
	return &Server{JWTSecret: jwtSecret, cache: newTokenCache(10000)}
}

// parse reads the route, verifies the token, and reads the body — in that order, so an
// invalid token is refused before its megabyte is.
//
//	data command:  /api/<cmd>/<coll>
//	api call:      /api/<name>
func (s *Server) parse(r *http.Request) (*ReqCtx, error) {
	bad := func(msg string) error { return &httpError{http.StatusBadRequest, "validation", msg} }
	_, rest, found := strings.Cut(r.URL.EscapedPath(), "/api/")
	rest = strings.Trim(rest, "/")
	if !found || rest == "" {
		return nil, bad("url must be /api/<cmd>/<coll> (data) or /api/<name> (api)")
	}
	parts := strings.Split(rest, "/")
	for i, p := range parts {
		// PathUnescape, not QueryUnescape: in a path "+" is a plus sign.
		dec, err := url.PathUnescape(p)
		if err != nil || dec == "" {
			return nil, bad("malformed path")
		}
		parts[i] = dec
	}
	c := &ReqCtx{Claims: Claims{}, Queries: r.URL.Query()}
	switch len(parts) {
	case 1:
		c.IsAPI, c.Cmd, c.Coll = true, "API", parts[0]
	case 2:
		c.Cmd, c.Coll = parts[0], parts[1]
	default:
		return nil, bad("url has too many segments")
	}
	c.Fields = c.Queries["f"]
	c.DB = c.Queries.Get("ds")
	if err := s.parseJWT(r, c); err != nil {
		// One message for every reason: telling "bad signature" from "expired" from
		// "no secret configured" only helps someone probing the deployment.
		return nil, &httpError{http.StatusUnauthorized, "unauthorized", "invalid token"}
	}
	var err error
	if c.Body, err = io.ReadAll(r.Body); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return nil, err
		}
		return nil, bad("could not read the request body")
	}
	return c, nil
}

func (s *Server) parseJWT(r *http.Request, c *ReqCtx) error {
	tok := r.Header.Get("Authorization")
	if len(tok) >= 7 && strings.EqualFold(tok[:7], "Bearer ") {
		tok = strings.TrimSpace(tok[7:])
	}
	if tok == "" {
		return nil // anonymous; downstream policy decides
	}
	if claims, ok := s.cache.get(tok); ok {
		c.Claims = claims
		return checkExp(claims)
	}
	claims, err := VerifyJWT(tok, s.JWTSecret)
	if err != nil {
		return err
	}
	s.cache.put(tok, claims)
	c.Claims = claims
	return nil
}

// resolveKeys replaces the @-tags in every ?f=.
func (c *ReqCtx) resolveKeys() error {
	out := make([]string, len(c.Fields))
	for i, f := range c.Fields {
		var err error
		if out[i], err = c.replaceTags(f); err != nil {
			return err
		}
	}
	c.Fields = out
	return nil
}

// keyTag finds a tag: "@name" at the start of the key or after a character that is not
// a letter or a digit.
//
// "Anywhere" is what it used to be, and it made every e-mail address an error: the key
// "ana@example.com" asked for a claim called "example.com". The rule is shared with
// ts/src/tags.ts and pinned by spec/vectors/tags.json.
var keyTag = regexp.MustCompile(`(^|[^A-Za-z0-9])@([A-Za-z_][A-Za-z0-9_]*)`)

// replaceTags resolves the tags of one key: @uuid and @nanoid[N] generate, any other
// @name is a verified claim. A claim the token does not carry is a refusal, never an
// empty string or the literal text.
func (c *ReqCtx) replaceTags(key string) (string, error) {
	if !strings.Contains(key, "@") {
		return key, nil
	}
	var sb strings.Builder
	at := 0
	for _, m := range keyTag.FindAllStringSubmatchIndex(key, -1) {
		sb.WriteString(key[at:m[3]])
		at = m[1]
		tag := key[m[4]:m[5]]
		switch n, isNano := nanoidTag(tag); {
		case tag == "uuid":
			sb.WriteString(newUUID())
		case isNano:
			sb.WriteString(nanoID(n))
		default:
			v := claimToString(c.Claims[tag])
			if v == "" {
				return "", &httpError{http.StatusUnauthorized, "unauthorized", "the token has no claim " + strconv.Quote(tag) + " for the key"}
			}
			sb.WriteString(v)
		}
	}
	sb.WriteString(key[at:])
	return sb.String(), nil
}

// nanoidTag parses "nanoid" and "nanoid<N>", 1 to 256 characters.
func nanoidTag(tag string) (int, bool) {
	rest, ok := strings.CutPrefix(tag, "nanoid")
	if !ok {
		return 0, false
	}
	if rest == "" {
		return 21, true
	}
	n, err := strconv.Atoi(rest)
	return n, err == nil && n > 0 && n <= 256
}

// claimToString renders a claim used as a key; "" for one that cannot be.
func claimToString(v any) string {
	s, _ := dopdb.Identity(v)
	return s
}

// context is the server-controlled part of a request, as "@name" keys. The claims come
// last under their own names but never replace a server value.
func (c *ReqCtx) context(r *http.Request) map[string]any {
	m := make(map[string]any, len(c.Claims)+7)
	for k, v := range c.Claims {
		m["@"+k] = v
	}
	m["@key"] = c.Coll
	m["@field"] = c.Field()
	m["@remoteAddr"] = r.RemoteAddr
	m["@host"] = r.Host
	m["@method"] = r.Method
	m["@path"] = r.URL.Path
	m["@rawQuery"] = r.URL.RawQuery
	return m
}

// mergeBody folds a JSON object body into the params of an api call. Query parameters
// give way to the body, and neither can set an @-key. A body that is JSON but not an
// object is left for the endpoint to decode; one that is not JSON is an error.
func (c *ReqCtx) mergeBody() error {
	if len(bytes.TrimSpace(c.Body)) == 0 {
		return nil
	}
	var v any
	dec := json.NewDecoder(bytes.NewReader(c.Body))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return &httpError{http.StatusBadRequest, "validation", "invalid JSON body"}
	}
	m, _ := v.(map[string]any)
	for k, v := range m {
		if !strings.HasPrefix(k, "@") {
			c.Params[k] = v
		}
	}
	return nil
}

// ---- local uuid / nanoid (no external deps) ----

func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // variant 10
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

const nanoAlphabet = "useandom-26T198340PX75pxJACKVERYMINDBUSHWOLF_GQZbfghjklqvwyzrict"

func nanoID(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	for i := range b {
		b[i] = nanoAlphabet[int(b[i])&63]
	}
	return string(b)
}
