package httpserve

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/doptime/dopdb"
	"github.com/doptime/dopdb/config"
)

// Each test here is a bug v0.2 had, reproduced against it before the fix.

type rgDoc struct {
	Owner string `json:"owner"`
	Text  string `json:"text"`
	N     int    `json:"n"`
}

func rgSetup(t *testing.T, coll string, scoped bool) (*Handler, *dopdb.Collection[string, rgDoc], func()) {
	var c *dopdb.Collection[string, rgDoc]
	h, done := setupKVHandler(t, nil, func() {
		c = dopdb.New[string, rgDoc](dopdb.WithCollection(coll))
		c.HttpOn()
		if scoped {
			dopdb.SetOwnerScope(coll, "owner", "uid")
		}
	})
	return h, c, done
}

// A malformed body answered 200 and replaced the stored document with an empty one.
func TestRegressionBadBodyKeepsTheDocument(t *testing.T) {
	h, c, done := rgSetup(t, "rg_body", false)
	defer done()
	if err := c.HSet("k", rgDoc{Text: "precious", N: 5}); err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{`{"text":`, `null`, `[]`, `"x"`, `{"n":"five"}`, `{} {}`, " "} {
		if rr := do(h, "POST", "/api/hset/rg_body?f=k", body, ""); rr.Code != 400 {
			t.Errorf("hset %q = %d want 400 (%s)", body, rr.Code, rr.Body)
		}
	}
	if d, err := c.HGet("k"); err != nil || d.Text != "precious" || d.N != 5 {
		t.Errorf("the document is now %+v, %v", d, err)
	}
}

// Under a scope HSETNX read, then wrote: in 40 races out of 40 several callers were told
// they had created the document.
func TestRegressionHSetNXHasOneWinner(t *testing.T) {
	h, _, done := rgSetup(t, "rg_nx", true)
	defer done()
	tok := tokenFor(t, "u1")
	for round := 0; round < 15; round++ {
		var wg sync.WaitGroup
		wins := make(chan bool, 16)
		for i := 0; i < 16; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				rr := do(h, "POST", fmt.Sprintf("/api/hsetnx/rg_nx?f=k%d", round), fmt.Sprintf(`{"n":%d}`, i), tok)
				if strings.Contains(rr.Body.String(), `"inserted":true`) {
					wins <- true
				}
			}(i)
		}
		wg.Wait()
		if len(wins) != 1 {
			t.Fatalf("round %d: %d callers inserted the same key", round, len(wins))
		}
	}
}

// A document without an owner belonged to whoever wrote to it first.
func TestRegressionUnownedDocumentIsNobodys(t *testing.T) {
	h, c, done := rgSetup(t, "rg_unowned", true)
	defer done()
	_ = c.HSet("sys", rgDoc{Text: "system"})
	tok := tokenFor(t, "mallory")
	for _, p := range []string{"hset/rg_unowned?f=sys", "hsetnx/rg_unowned?f=sys", "hdel/rg_unowned?f=sys", "hincrby/rg_unowned?f=sys&field=n&n=1"} {
		rr := do(h, "POST", "/api/"+p, `{"text":"mine"}`, tok)
		if rr.Code == 200 && !strings.Contains(rr.Body.String(), `"inserted":false`) {
			t.Errorf("%s = %d %s", p, rr.Code, rr.Body)
		}
	}
	if rr := do(h, "GET", "/api/hget/rg_unowned?f=sys", "", tok); rr.Code != 404 {
		t.Errorf("hget = %d want 404", rr.Code)
	}
	if d, _ := c.HGet("sys"); d.Text != "system" || d.Owner != "" {
		t.Errorf("the document is now %+v", d)
	}
}

// Any '@' made a key a binding tag, so an e-mail address could not be a key.
func TestRegressionEmailKeysAndNumericClaims(t *testing.T) {
	h, c, done := rgSetup(t, "rg_ids", true)
	defer done()
	tok, err := SignHS256(map[string]any{"uid": 1000000}, testSecret) // fmt.Sprint(float64) says 1e+06
	if err != nil {
		t.Fatal(err)
	}
	f := url.QueryEscape("ana@example.com")
	if rr := do(h, "POST", "/api/hset/rg_ids?f="+f, `{"text":"hi"}`, tok); rr.Code != 200 {
		t.Fatalf("hset = %d %s", rr.Code, rr.Body)
	}
	if d, err := c.HGet("ana@example.com"); err != nil || d.Owner != "1000000" {
		t.Errorf("stored %+v, %v", d, err)
	}
	if rr := do(h, "GET", "/api/hget/rg_ids?f="+f, "", tok); rr.Code != 200 {
		t.Errorf("hget = %d %s", rr.Code, rr.Body)
	}
}

// Bad queries were 500, or worse, 200 with nothing found.
func TestRegressionInvalidQueriesAre400(t *testing.T) {
	h, c, done := rgSetup(t, "rg_q", false)
	defer done()
	_ = c.HSet("a", rgDoc{Text: "x", N: 1})
	for _, body := range []string{`{"n":{"$mod":[0.5,0]}}`, `{"text":{"$regex":"("}}`, `{"$where":"1"}`, `{"n":{"$in":5}}`, `{"$or":{}}`} {
		if rr := do(h, "POST", "/api/find/rg_q", body, ""); rr.Code != 400 {
			t.Errorf("find %s = %d %s", body, rr.Code, rr.Body)
		}
	}
}

// An internal error told the client what Redis had said.
func TestRegressionInternalErrorsAreMasked(t *testing.T) {
	cl := kvOrSkip(t)
	ns := fmt.Sprintf("dopdb_it_%d", time.Now().UnixNano())
	defer dropNS(cl, ns)
	ds := dopdb.NewDatasources()
	ds.Add("default", cl, ns)
	dopdb.SetDatasources(ds)
	defer dopdb.SetDatasources(nil)
	dopdb.New[string, rgDoc](dopdb.WithCollection("rg_500")).HttpOn()
	if err := cl.HSet(context.Background(), ns+":m", "layout", "99").Err(); err != nil {
		t.Fatal(err)
	}
	rr := do(NewHandler(NewServer(testSecret), NewPermissions()), "GET", "/api/hlen/rg_500", "", "")
	if rr.Code != 500 || strings.Contains(rr.Body.String(), "layout") {
		t.Errorf("= %d %s", rr.Code, rr.Body)
	}
}

// openWatch connects a watcher and returns its events once the stream is live.
func openWatch(t *testing.T, base, coll string) <-chan map[string]any {
	t.Helper()
	res, err := http.Get(base + "/api/watch/" + coll)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != 200 || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") {
		b, _ := io.ReadAll(res.Body)
		t.Fatalf("watch = %d %s", res.StatusCode, b)
	}
	ch := make(chan map[string]any, 16)
	go func() {
		defer close(ch)
		defer res.Body.Close()
		sc := bufio.NewScanner(res.Body)
		for sc.Scan() {
			if data, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
				var ev map[string]any
				_ = json.Unmarshal([]byte(data), &ev)
				ch <- ev
			}
		}
	}()
	return ch
}

// http.Server.ReadTimeout is absolute, so Serve's own 60 s setting ended every watch.
func TestRegressionWatchOutlivesReadTimeout(t *testing.T) {
	h, c, done := rgSetup(t, "rg_watch", false)
	defer done()
	srv := httptest.NewUnstartedServer(h)
	srv.Config.ReadTimeout = 300 * time.Millisecond
	srv.Start()
	defer srv.CloseClientConnections()
	ch := openWatch(t, srv.URL, "rg_watch")
	time.Sleep(900 * time.Millisecond)
	_ = c.HSet("late", rgDoc{Text: "still here"})
	select {
	case ev, ok := <-ch:
		if !ok || ev["id"] != "late" {
			t.Errorf("event = %v (open=%v)", ev, ok)
		}
	case <-time.After(3 * time.Second):
		t.Error("no event: the stream did not survive ReadTimeout")
	}
}

// Shutdown waits for idle connections, and a watch is never idle.
func TestRegressionCloseEndsWatches(t *testing.T) {
	cl := kvOrSkip(t)
	defer cl.Close()
	ns := fmt.Sprintf("dopdb_it_%d", time.Now().UnixNano())
	defer dropNS(cl, ns)
	defer dopdb.SetDatasources(nil)
	addr := fmt.Sprintf("127.0.0.1:%d", freePort(t))
	cfg := &config.Config{
		HTTP:    config.HTTPConfig{Addr: addr, JWTSecret: testSecret},
		Kvrocks: []config.KvrocksSource{{Name: "default", URI: "redis://" + cl.Options().Addr, Namespace: ns}},
	}
	dopdb.New[string, rgDoc](dopdb.WithCollection("rg_close")).HttpOn()
	s, err := ServeWithHandle(cfg)
	if err != nil {
		t.Fatal(err)
	}
	// it is listening by the time ServeWithHandle returns
	ch := openWatch(t, "http://"+addr, "rg_close")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	if err := s.Close(ctx); err != nil {
		t.Errorf("Close: %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("Close took %v", d)
	}
	select {
	case _, open := <-ch:
		if open {
			t.Error("an event, not the end of the stream")
		}
	case <-time.After(time.Second):
		t.Error("the stream is still open")
	}
	// a port that is taken is an error, not a silent process
	hold := httptest.NewServer(http.NotFoundHandler())
	defer hold.Close()
	cfg.HTTP.Addr = strings.TrimPrefix(hold.URL, "http://")
	if _, err := ServeWithHandle(cfg); err == nil {
		t.Error("ServeWithHandle on a taken port returned no error")
	}
}
