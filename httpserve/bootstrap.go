package httpserve

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/doptime/dopdb"
	"github.com/doptime/dopdb/config"
)

// Serve is the one-line bootstrap. Given a loaded config it connects every
// [[kvrocks]] datasource, installs them on dopdb, builds the HTTP handler,
// applies CORS, and listens until the listener fails. Define your collections with
// HttpOn(...) before calling:
//
//	cfg, _ := config.Load("config.toml")
//	dopdb.New[string, *Note](dopdb.WithCollection("notes")).HttpOn(dopdb.ReadOnly)
//	log.Fatal(httpserve.Serve(cfg))
//
// Datasource selection per request is by ?ds=<name>.
func Serve(cfg *config.Config, opts ...ServeOption) error {
	h, err := ServeWithHandle(cfg, opts...)
	if err != nil {
		return err
	}
	return <-h.ListenErr
}

// ServeHandle is what ServeWithHandle returns: the running HTTP server and a
// Close function that shuts it down gracefully (drains connections, releases
// listeners). Callers use this instead of Serve when they need lifecycle control.
type ServeHandle struct {
	Server *http.Server
	Close  func(ctx context.Context) error
	// ListenErr receives a listener failure that happens after startup, and is
	// closed when the server stops. Reading it is optional.
	ListenErr <-chan error
}

// ServeWithHandle is like Serve but returns a *ServeHandle so the caller can
// shut the server down gracefully. The Serve signature is kept for backward
// compatibility (it delegates here and blocks).
//
//	srv, err := httpserve.ServeWithHandle(cfg, httpserve.WithPermissions(perms))
//	// ... later ...
//	srv.Close(context.Background())
func ServeWithHandle(cfg *config.Config, opts ...ServeOption) (*ServeHandle, error) {
	ctx := context.Background()

	sources := make([]dopdb.DatasourceConfig, 0, len(cfg.Kvrocks))
	for _, k := range cfg.Kvrocks {
		sources = append(sources, dopdb.DatasourceConfig{
			Name:      k.Name,
			URI:       k.URI,
			Namespace: k.Namespace,
			Password:  k.Password,
		})
	}
	ds, err := dopdb.ConnectDatasources(ctx, sources)
	if err != nil {
		return nil, err
	}
	dopdb.SetDatasources(ds)

	o := &serveOptions{perms: NewPermissions()}
	for _, opt := range opts {
		opt(o)
	}

	h := NewHandler(NewServer(cfg.HTTP.JWTSecret), o.perms)

	var handler http.Handler = h
	if len(cfg.HTTP.CORSOrigins) > 0 {
		handler = withCORS(handler, cfg.HTTP.CORSOrigins)
	}

	// Without these a client that never finishes its request holds a connection
	// forever. WriteTimeout stays zero: a watch is long-lived by design. (ReadTimeout
	// would cut one too; serveWatch clears it for its own connection.)
	srv := &http.Server{
		Addr:              cfg.HTTP.Addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	// Bind before returning, so a port that is taken is an error here and not a process
	// that is alive, silent and serving nothing.
	ln, err := net.Listen("tcp", cfg.HTTP.Addr)
	if err != nil {
		_ = ds.Close()
		return nil, fmt.Errorf("httpserve: listen on %s: %w", cfg.HTTP.Addr, err)
	}
	listenErr := make(chan error, 1)
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			listenErr <- err
		}
		close(listenErr)
	}()

	return &ServeHandle{
		Server:    srv,
		ListenErr: listenErr,
		Close: func(ctx context.Context) error {
			// Refuse new connections and let requests finish — but a watch never
			// finishes by itself, so one open browser tab used to hang Close until ctx
			// expired. End those, then hand back the KVRocks connections.
			done := make(chan error, 1)
			go func() { done <- srv.Shutdown(ctx) }()
			for {
				ds.EndWatches()
				select {
				case err := <-done:
					if cerr := ds.Close(); err == nil {
						err = cerr
					}
					return err
				case <-time.After(50 * time.Millisecond):
				}
			}
		},
	}, nil
}

type serveOptions struct{ perms *Permissions }

// ServeOption configures Serve.
type ServeOption func(*serveOptions)

// WithPermissions supplies the permission set Serve should use (otherwise an
// empty, default-deny set is created — grant entries on it, or load from JSON).
func WithPermissions(p *Permissions) ServeOption {
	return func(o *serveOptions) {
		if p != nil {
			o.perms = p
		}
	}
}

// withCORS is a minimal CORS middleware honouring an explicit origin allowlist
// (use "*" to allow any). It answers preflight OPTIONS directly.
func withCORS(next http.Handler, origins []string) http.Handler {
	allow := make(map[string]bool, len(origins))
	for _, o := range origins {
		allow[o] = true
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin != "" && (allow["*"] || allow[origin]) {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Vary", "Origin")
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}
