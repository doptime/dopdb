package httpserve

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/doptime/dopdb"
	"github.com/doptime/dopdb/api"
)

// Handler is the dopdb HTTP entry point: a closed command vocabulary over HTTP, with
// JWT @-binding, per-(command, collection) permissions and row-level owner scoping.
//
// Its job ends where a collection's begins. ServeHTTP decides whether this caller may
// run this command on this collection, in one fixed order; the collection parses its
// own arguments and does the work (dopdb.HttpCollection).
type Handler struct {
	*Server
	Perms *Permissions
	// APIDispatch overrides the api.Api pipeline for /api/<name> (e.g. for streaming).
	APIDispatch func(w http.ResponseWriter, r *http.Request, c *ReqCtx)
}

// NewHandler wires a Server (JWT) and a permission set into an http.Handler. A nil
// permission set grants nothing beyond what collections declare with HttpOn.
func NewHandler(s *Server, perms *Permissions) *Handler {
	if perms == nil {
		perms = NewPermissions()
	}
	return &Handler{Server: s, Perms: perms}
}

// maxBodyBytes is the request-body ceiling (413 above it).
const maxBodyBytes = 1 << 20

// httpError is a refusal decided by this package rather than by a collection.
type httpError struct {
	status int
	code   string
	msg    string
}

func (e *httpError) Error() string { return e.msg }

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	defer func() {
		// One bad request must not look like a dropped connection.
		if p := recover(); p != nil {
			if p == http.ErrAbortHandler {
				panic(p)
			}
			log.Printf("dopdb: panic serving %s: %v", r.URL.Path, p)
			writeErr(w, http.StatusInternalServerError, "error", "internal error")
		}
	}()
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	c, err := h.parse(r)
	if err != nil {
		fail(w, r, err)
		return
	}
	if c.IsAPI {
		if !h.Perms.Allowed("API", c.Coll) {
			writeErr(w, http.StatusForbidden, "forbidden", "not permitted: API::"+c.Coll)
			return
		}
		h.serveAPI(w, r, c)
		return
	}
	coll, req, err := h.authorize(w, r, c)
	if err != nil {
		fail(w, r, err)
		return
	}
	if req.Cmd == "WATCH" {
		serveWatch(w, r, coll, req)
		return
	}
	v, err := coll.HttpExec(r.Context(), req)
	if err != nil {
		fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// authorize runs every check that stands between a parsed request and a collection.
// The order is part of the contract, and ts/src/server.ts has the same one:
//
//	command exists -> method -> permission -> collection exists -> right kind ->
//	datasource exists -> caller identified -> keys present
//
// Permission comes before existence, so a caller with no grant cannot use the answers
// to find out which collections there are.
func (h *Handler) authorize(w http.ResponseWriter, r *http.Request, c *ReqCtx) (dopdb.HttpCollection, *dopdb.HttpReq, error) {
	cmd, ok := dopdb.LookupCommand(c.Cmd)
	if !ok {
		return nil, nil, &httpError{http.StatusBadRequest, "validation", "unknown command: " + c.Cmd}
	}
	// Writes are POST-only. A write reachable by GET is reachable by a link, and mail
	// scanners, prefetchers and shared proxies follow links.
	if cmd.Write && r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		return nil, nil, &httpError{http.StatusMethodNotAllowed, "method_not_allowed", cmd.Name + " is a write; use POST"}
	}
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		w.Header().Set("Allow", "GET, POST")
		return nil, nil, &httpError{http.StatusMethodNotAllowed, "method_not_allowed", "unsupported method " + r.Method}
	}
	if !dopdb.HttpAllowed(cmd.Name, c.Coll) && !h.Perms.Allowed(cmd.Name, c.Coll) {
		return nil, nil, &httpError{http.StatusForbidden, "forbidden", "not permitted: " + cmd.Name + "::" + c.Coll}
	}
	coll, ok := dopdb.LookupHttp(c.Coll)
	if !ok {
		return nil, nil, &httpError{http.StatusNotFound, "not_found", "collection not registered: " + c.Coll}
	}
	if coll.Kind() != cmd.Kind {
		return nil, nil, &httpError{http.StatusNotFound, "not_found",
			cmd.Name + " needs a " + cmd.Kind.String() + " collection; " + c.Coll + " is a " + coll.Kind().String() + " collection"}
	}
	if c.DB != "" && !dopdb.HasDatasource(c.DB) {
		return nil, nil, &httpError{http.StatusBadRequest, "validation", "unknown datasource: " + c.DB}
	}
	scope, ok := dopdb.OwnerScope(c.Coll, c.Claims)
	if !ok {
		return nil, nil, &httpError{http.StatusUnauthorized, "unauthorized", "authentication required for " + c.Coll}
	}
	if cmd.Key != dopdb.NoKey {
		if err := c.resolveKeys(); err != nil {
			return nil, nil, err
		}
		if c.Field() == "" {
			return nil, nil, &httpError{http.StatusBadRequest, "validation", cmd.Name + " requires ?f="}
		}
	}
	return coll, &dopdb.HttpReq{
		Cmd: cmd.Name, DS: c.DB, Keys: c.Fields, Scope: scope,
		Query: c.Queries, Body: c.Body, Context: c.context(r),
	}, nil
}

// serveAPI dispatches an api.Api endpoint.
func (h *Handler) serveAPI(w http.ResponseWriter, r *http.Request, c *ReqCtx) {
	c.Params = c.context(r)
	for k, v := range c.Queries {
		if len(k) > 0 && k[0] != '@' {
			c.Params[k] = v[0]
			if len(v) > 1 {
				c.Params[k] = v
			}
		}
	}
	if err := c.mergeBody(); err != nil {
		fail(w, r, err)
		return
	}
	if h.APIDispatch != nil {
		h.APIDispatch(w, r, c)
		return
	}
	ret, err := api.CallByName(r.Context(), c.Coll, c.Params, c.Body)
	switch {
	case errors.Is(err, api.ErrNotFound):
		writeErr(w, http.StatusNotFound, "not_found", err.Error())
	case err != nil:
		// An endpoint's own error is the application speaking to its client; unlike a
		// storage error it is passed on.
		status, code := classify(err)
		writeErr(w, status, code, err.Error())
	default:
		writeJSON(w, http.StatusOK, ret)
	}
}

// watchPing keeps proxies and load balancers from dropping an idle stream.
const watchPing = 25 * time.Second

func serveWatch(w http.ResponseWriter, r *http.Request, coll dopdb.HttpCollection, req *dopdb.HttpReq) {
	src, ok := coll.(dopdb.HttpWatcher)
	flusher, canFlush := w.(http.Flusher)
	if !ok || !canFlush {
		writeErr(w, http.StatusInternalServerError, "error", "streaming unsupported")
		return
	}
	// The server's ReadTimeout covers the whole request, and expiring it cancels the
	// request's context: without this a stream would end after one minute.
	_ = http.NewResponseController(w).SetReadDeadline(time.Time{})

	ctx, stop := context.WithCancel(r.Context())
	defer stop()
	var mu sync.Mutex // the ping writes from its own goroutine
	started := false
	send := func(s string) error {
		mu.Lock()
		defer mu.Unlock()
		if _, err := w.Write([]byte(s)); err != nil {
			return err
		}
		flusher.Flush()
		return nil
	}
	var pinger sync.WaitGroup
	// The response starts only once the subscription is live, so a client that has seen
	// the headers will see every change made after them. (They used to go out first,
	// and a write in between was lost.)
	ready := func() {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache, no-transform")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)
		started = true
		_ = send(": connected\n\n")
		pinger.Add(1)
		go func() {
			defer pinger.Done()
			t := time.NewTicker(watchPing)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					if send(": ping\n\n") != nil {
						stop()
						return
					}
				}
			}
		}()
	}
	err := src.HttpWatch(ctx, req, ready, func(op, id string, doc any) error {
		// `key` is canonical; `id` is the name v0.1 used.
		payload, err := json.Marshal(map[string]any{"type": op, "key": id, "id": id, "doc": doc})
		if err != nil {
			return err
		}
		return send("data: " + string(payload) + "\n\n")
	})
	switch {
	case !started && err != nil:
		fail(w, r, err)
	case err != nil && ctx.Err() == nil:
		// The headers are out, so say it in-band; the client reconnects.
		_ = send("event: error\ndata: {\"code\":\"watch_error\"}\n\n")
	}
	stop()
	pinger.Wait() // a late ping must not land in the next response on this connection
}

// ---- responses ----

// classify maps an error to its status and wire code.
func classify(err error) (int, string) {
	var he *httpError
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &he):
		return he.status, he.code
	case errors.As(err, &tooLarge):
		return http.StatusRequestEntityTooLarge, "payload_too_large"
	case errors.Is(err, dopdb.ErrNoDoc):
		return http.StatusNotFound, "not_found"
	case errors.Is(err, dopdb.ErrForbidden):
		return http.StatusForbidden, "forbidden"
	case errors.Is(err, dopdb.ErrInvalid), errors.Is(err, dopdb.ErrSQL):
		return http.StatusBadRequest, "validation"
	case errors.Is(err, dopdb.ErrFieldType), errors.Is(err, dopdb.ErrDuplicate):
		return http.StatusConflict, "conflict"
	}
	return http.StatusInternalServerError, "error"
}

func fail(w http.ResponseWriter, r *http.Request, err error) {
	status, code := classify(err)
	msg := err.Error()
	if status == http.StatusInternalServerError {
		if r.Context().Err() != nil {
			return // the client is gone; there is nobody to answer
		}
		// The text of an unexpected error names hosts, keys and types. It belongs in
		// the log, not in the response.
		log.Printf("dopdb: %s %s: %v", r.Method, r.URL.Path, err)
		msg = "internal error"
	}
	writeErr(w, status, code, msg)
}

func writeErr(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{"error": msg, "code": code})
}

// writeJSON encodes before it commits to a status, so a value that cannot be encoded is
// a 500 and not a 200 with half a body.
func writeJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		log.Printf("dopdb: encoding a response: %v", err)
		status, b = http.StatusInternalServerError, []byte(`{"code":"error","error":"internal error"}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_, _ = w.Write(append(b, '\n'))
}
