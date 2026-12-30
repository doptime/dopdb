// Package config loads dopdb runtime configuration from a TOML file, resolving
// secrets from environment variables (never from the file — RL4).
//
// It is dependency-free (a small TOML reader covering exactly this schema), so
// it compiles and is testable without external modules. Schema:
//
//	[http]
//	addr           = ":8080"
//	jwt_secret_env = "DOPTIME_JWT_SECRET"   # env var holding the HS256 key / RS256 PEM
//	cors_origins   = ["https://app.example.com"]
//
//	[[kvrocks]]
//	name         = "default"                    # a "default" source is required
//	uri_env      = "DOPTIME_KVROCKS_URI"        # env var holding the connection URL
//	uri          = "redis://localhost:6666"     # literal fallback (dev only); env wins
//	password_env = "DOPTIME_KVROCKS_PASSWORD"   # env var holding the auth token
//	namespace    = "appdb"                      # key prefix; the KVRocks stand-in for a database
//
//	[[kvrocks]]
//	name      = "analytics"
//	uri       = "redis://localhost:6666"
//	namespace = "analytics"
//
// Why `namespace` and not `db`: KVRocks speaks the Redis protocol and has no
// per-database collections, so a datasource's logical database is a key prefix
// applied to every key dopdb writes. On a KVRocks server that also uses native
// namespace tokens, `password` selects that namespace and `namespace` still
// partitions keys within it.
package config

import (
	"fmt"
	"os"
	"strings"
)

// HTTPConfig is the [http] section.
type HTTPConfig struct {
	Addr         string
	JWTSecretEnv string
	JWTSecret    string // resolved from JWTSecretEnv at Load time; never read from the file
	CORSOrigins  []string
}

// KvrocksSource is one [[kvrocks]] datasource.
type KvrocksSource struct {
	Name        string
	URIEnv      string
	URI         string // resolved: env (URIEnv) wins over the literal
	PasswordEnv string
	Password    string // resolved from PasswordEnv; a literal is accepted for dev
	Namespace   string
}

// Config is the whole document.
type Config struct {
	HTTP    HTTPConfig
	Kvrocks []KvrocksSource
}

// Load reads and resolves a config file. Secrets and connection strings are
// pulled from the named environment variables, overriding any literal in the
// file. The result is validated.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("config: read %s: %w", path, err)
	}
	cfg, err := parse(string(data))
	if err != nil {
		return nil, fmt.Errorf("config: parse %s: %w", path, err)
	}
	cfg.resolveEnv()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// resolveEnv applies environment overrides for secrets / connection strings.
func (c *Config) resolveEnv() {
	if c.HTTP.JWTSecretEnv != "" {
		if v := os.Getenv(c.HTTP.JWTSecretEnv); v != "" {
			c.HTTP.JWTSecret = v
		}
	}
	for i := range c.Kvrocks {
		if c.Kvrocks[i].URIEnv != "" {
			if v := os.Getenv(c.Kvrocks[i].URIEnv); v != "" {
				c.Kvrocks[i].URI = v
			}
		}
		if c.Kvrocks[i].PasswordEnv != "" {
			if v := os.Getenv(c.Kvrocks[i].PasswordEnv); v != "" {
				c.Kvrocks[i].Password = v
			}
		}
	}
}

// Source returns the datasource with the given name.
func (c *Config) Source(name string) (KvrocksSource, bool) {
	for _, m := range c.Kvrocks {
		if m.Name == name {
			return m, true
		}
	}
	return KvrocksSource{}, false
}

// Default returns the "default" datasource (required to exist).
func (c *Config) Default() KvrocksSource {
	m, _ := c.Source("default")
	return m
}

// Validate enforces the invariants the framework relies on.
func (c *Config) Validate() error {
	if len(c.Kvrocks) == 0 {
		return fmt.Errorf("config: at least one [[kvrocks]] datasource is required")
	}
	if _, ok := c.Source("default"); !ok {
		return fmt.Errorf("config: a [[kvrocks]] datasource named \"default\" is required")
	}
	seen := map[string]bool{}
	for _, m := range c.Kvrocks {
		if m.Name == "" {
			return fmt.Errorf("config: a [[kvrocks]] datasource is missing name")
		}
		if seen[m.Name] {
			return fmt.Errorf("config: duplicate datasource name %q", m.Name)
		}
		seen[m.Name] = true
		if m.URI == "" {
			return fmt.Errorf("config: datasource %q has no uri (set uri or %s)", m.Name, m.URIEnv)
		}
		if !strings.HasPrefix(m.URI, "redis://") && !strings.HasPrefix(m.URI, "rediss://") {
			return fmt.Errorf("config: datasource %q uri must start with redis:// or rediss:// (got %q)", m.Name, m.URI)
		}
		if m.Namespace == "" {
			return fmt.Errorf("config: datasource %q has no namespace", m.Name)
		}
		if strings.ContainsAny(m.Namespace, ":*?[]\\{} \t\r\n") {
			// ':' separates the parts of a key: namespace "a:s" would overlap the
			// String entries of namespace "a"
			return fmt.Errorf("config: datasource %q: namespace %q may not contain ':', whitespace or glob characters", m.Name, m.Namespace)
		}
	}
	if c.HTTP.JWTSecret == "" {
		return fmt.Errorf("config: http jwt secret is empty (set env %q)", c.HTTP.JWTSecretEnv)
	}
	return nil
}

// Warnings surfaces non-fatal risks (e.g. dev settings left on). The caller may
// log these at startup.
func (c *Config) Warnings() []string {
	var w []string
	for _, m := range c.Kvrocks {
		if m.URIEnv == "" && strings.Contains(m.URI, "@") {
			w = append(w, fmt.Sprintf("datasource %q has credentials in a literal uri — move it to %s via uri_env", m.Name, "an env var"))
		}
		if m.PasswordEnv == "" && m.Password != "" {
			w = append(w, fmt.Sprintf("datasource %q has a literal password — move it to an env var via password_env", m.Name))
		}
	}
	return w
}

// ----------------------------------------------------------------------------
// Minimal TOML reader (covers exactly this schema: [section], [[array]], and
// key = string | int | float | bool | [string,...]). Not a general TOML parser.
// ----------------------------------------------------------------------------

func parse(text string) (*Config, error) {
	cfg := &Config{}
	var (
		section string         // current [section]
		kvOpen  bool           // inside a [[kvrocks]] element
		cur     *KvrocksSource // current [[kvrocks]] element
	)
	lines := strings.Split(text, "\n")
	for n, raw := range lines {
		line := stripComment(strings.TrimSpace(raw))
		if line == "" {
			continue
		}
		switch {
		case strings.HasPrefix(line, "[[") && strings.HasSuffix(line, "]]"):
			name := strings.TrimSpace(line[2 : len(line)-2])
			if name != "kvrocks" {
				return nil, fmt.Errorf("line %d: unknown array-of-tables [[%s]]", n+1, name)
			}
			cfg.Kvrocks = append(cfg.Kvrocks, KvrocksSource{})
			cur = &cfg.Kvrocks[len(cfg.Kvrocks)-1]
			kvOpen = true
			section = ""
		case strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]"):
			section = strings.TrimSpace(line[1 : len(line)-1])
			kvOpen = false
			cur = nil
		default:
			key, val, err := splitKV(line)
			if err != nil {
				return nil, fmt.Errorf("line %d: %w", n+1, err)
			}
			if kvOpen {
				if err := assignKvrocks(cur, key, val, n+1); err != nil {
					return nil, err
				}
			} else if section == "http" {
				if err := assignHTTP(&cfg.HTTP, key, val, n+1); err != nil {
					return nil, err
				}
			} else {
				return nil, fmt.Errorf("line %d: key %q outside a known section", n+1, key)
			}
		}
	}
	return cfg, nil
}

func assignHTTP(h *HTTPConfig, key, val string, line int) error {
	switch key {
	case "addr":
		h.Addr = mustString(val)
	case "jwt_secret_env":
		h.JWTSecretEnv = mustString(val)
	case "jwt_secret":
		h.JWTSecret = mustString(val) // dev only; prefer jwt_secret_env
	case "cors_origins":
		h.CORSOrigins = parseStringArray(val)
	default:
		return fmt.Errorf("line %d: unknown http key %q", line, key)
	}
	return nil
}

func assignKvrocks(m *KvrocksSource, key, val string, line int) error {
	switch key {
	case "name":
		m.Name = mustString(val)
	case "uri_env":
		m.URIEnv = mustString(val)
	case "uri":
		m.URI = mustString(val)
	case "password_env":
		m.PasswordEnv = mustString(val)
	case "password":
		m.Password = mustString(val) // dev only; prefer password_env
	case "namespace":
		m.Namespace = mustString(val)
	default:
		return fmt.Errorf("line %d: unknown kvrocks key %q", line, key)
	}
	return nil
}

func splitKV(line string) (key, val string, err error) {
	eq := strings.IndexByte(line, '=')
	if eq < 0 {
		return "", "", fmt.Errorf("expected key = value, got %q", line)
	}
	return strings.TrimSpace(line[:eq]), strings.TrimSpace(line[eq+1:]), nil
}

// stripComment removes a trailing # comment that is not inside quotes.
func stripComment(line string) string {
	inS, inD := false, false
	for i, r := range line {
		switch r {
		case '\'':
			if !inD {
				inS = !inS
			}
		case '"':
			if !inS {
				inD = !inD
			}
		case '#':
			if !inS && !inD {
				return strings.TrimSpace(line[:i])
			}
		}
	}
	return line
}

func mustString(v string) string {
	v = strings.TrimSpace(v)
	if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
		return v[1 : len(v)-1]
	}
	return v // lenient: accept bareword
}

func parseStringArray(v string) []string {
	v = strings.TrimSpace(v)
	if !strings.HasPrefix(v, "[") || !strings.HasSuffix(v, "]") {
		return nil
	}
	inner := strings.TrimSpace(v[1 : len(v)-1])
	if inner == "" {
		return nil
	}
	var out []string
	for _, part := range strings.Split(inner, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		out = append(out, mustString(part))
	}
	return out
}
