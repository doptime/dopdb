package dopdb

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// Each test here is a bug v0.2 had, reproduced against it before the fix.

func testBackend(t *testing.T) *kvBackend {
	t.Helper()
	b, ok := registered.Load().get("")
	if !ok {
		t.Fatal("no backend")
	}
	return b
}

// Every read of a map-valued collection panicked: assignment to entry in nil map.
func TestRegressionMapValuedCollection(t *testing.T) {
	defer withTestDS(t)()
	c := New[string, map[string]any](WithCollection("free"))
	if err := c.HSet("x", map[string]any{"a": 1}); err != nil {
		t.Fatal(err)
	}
	if got, err := c.HGet("x"); err != nil || fmt.Sprint(got["a"]) != "1" {
		t.Errorf("HGet = %v, %v", got, err)
	}
	if all, err := c.HGetAll(); err != nil || len(all) != 1 {
		t.Errorf("HGetAll = %v, %v", all, err)
	}
}

// A date compared with an ISO string was compared as the text "2026-05-01 00:00:00 +0000
// UTC", so `>= 2026-06` matched a day in May.
func TestRegressionDateRange(t *testing.T) {
	defer withTestDS(t)()
	type ev struct {
		At time.Time `json:"at"`
	}
	c := New[string, ev](WithCollection("ev"))
	for m := time.January; m <= time.December; m++ {
		_ = c.HSet(m.String(), ev{At: time.Date(2026, m, 1, 0, 0, 0, 0, time.UTC)})
	}
	for from, want := range map[string]int64{"2026-06-01T00:00:00Z": 7, "2026-06-01": 7, "2026-12-01T00:00:01Z": 0} {
		if n, err := c.Count(M{"at": M{"$gte": from}}); err != nil || n != want {
			t.Errorf("at >= %s: %d, %v want %d", from, n, err, want)
		}
	}
}

// The unique tag only looked at documents written after it was added.
func TestRegressionIndexesCoverExistingData(t *testing.T) {
	defer withTestDS(t)()
	ctx := context.Background()
	b := testBackend(t)
	type plain struct {
		Owner string `json:"owner"`
		Mail  string `json:"mail"`
	}
	old := New[string, plain](WithCollection("people"))
	for i := 0; i < 1200; i++ { // more than one page
		if err := old.HSet(fmt.Sprint("p", i), plain{Owner: fmt.Sprint("o", i%3), Mail: fmt.Sprint("m", i)}); err != nil {
			t.Fatal(err)
		}
	}
	_ = old.HSet("dup", plain{Owner: "o0", Mail: "m7"}) // an existing duplicate must not block the build

	registerUniqueFields("people", []string{"mail"})
	SetOwnerScope("people", "owner", "uid")
	if err := old.HSet("late", plain{Owner: "o1", Mail: "m900"}); !errors.Is(err, ErrDuplicate) {
		t.Errorf("a value held by an old document was accepted: %v", err)
	}
	if ids, err := b.ids(ctx, "people", Scope{Field: "owner", Owner: "o0"}); err != nil || len(ids) != 401 {
		t.Errorf("owner index has %d ids, %v want 401", len(ids), err)
	}

	// A process that declares nothing still maintains what the namespace declares.
	uniqueFieldsMu.Lock()
	delete(uniqueFields, "people")
	uniqueFieldsMu.Unlock()
	stranger := newBackend(b.rdb, b.ns)
	raw, _ := encodeCBOR(map[string]any{"owner": "o9", "mail": "m900"})
	if err := stranger.put(ctx, "people", "s", string(raw), Scope{}); !errors.Is(err, ErrDuplicate) {
		t.Errorf("a process without the tag ignored the index: %v", err)
	}
	// ... until told to drop it
	if err := old.RebuildIndexes(ctx); err != nil {
		t.Fatal(err)
	}
	if err := old.HSet("late", plain{Owner: "o1", Mail: "m900"}); err != nil {
		t.Errorf("after RebuildIndexes without the tag: %v", err)
	}
	if ids, err := b.ids(ctx, "people", Scope{Field: "owner", Owner: "o1"}); err != nil || len(ids) != 401 {
		t.Errorf("owner index after rebuild has %d ids, %v want 401", len(ids), err)
	}
}

// A filter that names its ids reads those documents, not the collection.
func TestFindByIDDoesNotScan(t *testing.T) {
	defer withTestDS(t)()
	ctx := context.Background()
	b := testBackend(t)
	c := New[string, itUser](WithCollection("byid"))
	kv := map[string]itUser{}
	for i := 0; i < 3000; i++ {
		kv[fmt.Sprint("d", i)] = itUser{Email: fmt.Sprint(i), Age: i}
	}
	if err := c.HMSet(kv); err != nil {
		t.Fatal(err)
	}
	scans := func() string {
		info, _ := b.rdb.Do(ctx, "INFO", "commandstats").Result()
		_, line, _ := strings.Cut(fmt.Sprint(info), "cmdstat_hscan:")
		line, _, _ = strings.Cut(line, ",")
		return line
	}
	before := scans()
	got, err := c.Find(M{"_id": M{"$in": []any{"d7", "d9", "nope", "d7"}}, "age": M{"$gt": 7}}, FindOpt{})
	if err != nil || len(got) != 1 || got[0].Age != 9 {
		t.Errorf("Find = %v, %v", got, err)
	}
	if n, err := c.Count(M{"$and": []any{M{"_id": "d5"}, M{"age": 5}}}); err != nil || n != 1 {
		t.Errorf("Count = %d, %v", n, err)
	}
	if after := scans(); after != before {
		t.Errorf("HSCAN %s, was %s", after, before)
	}
}

// WATCH guards a key and a collection is one key, so writers of different documents
// aborted each other. They must neither fail nor retry now.
func TestRegressionConcurrentWritersOfDifferentDocuments(t *testing.T) {
	defer withTestDS(t)()
	c := New[string, itUser](WithCollection("cc"))
	var wg sync.WaitGroup
	errs := make(chan error, 64*20)
	for w := 0; w < 64; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				id := fmt.Sprintf("%d-%d", w, i)
				if err := c.HSet(id, itUser{Email: id}); err != nil {
					errs <- err
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if n, _ := c.HLen(); n != 1280 {
		t.Errorf("HLen = %d want 1280", n)
	}
}

// v0.2 opened a Redis connection per watcher.
func TestRegressionWatchersShareOneSubscription(t *testing.T) {
	defer withTestDS(t)()
	b := testBackend(t)
	c := New[string, itUser](WithCollection("shared"))
	ctx, cancel := context.WithCancel(context.Background())
	const watchers = 50
	var ready, got, done sync.WaitGroup
	ready.Add(watchers)
	got.Add(watchers)
	done.Add(watchers)
	for i := 0; i < watchers; i++ {
		go func() {
			defer done.Done()
			_ = b.watch(ctx, "shared", Scope{}, ready.Done, func(changeEvent) error { got.Done(); return nil })
		}()
	}
	ready.Wait()
	subs := func() int64 {
		v, err := b.rdb.Do(ctx, "PUBSUB", "NUMSUB", b.key.events("shared")).Slice()
		if err != nil || len(v) != 2 {
			t.Fatalf("NUMSUB: %v %v", v, err)
		}
		return v[1].(int64)
	}
	if n := subs(); n != 1 {
		t.Errorf("%d subscriptions for %d watchers", n, watchers)
	}
	_ = c.HSet("a", itUser{Email: "a"})
	got.Wait()
	cancel()
	done.Wait()
	ctx = context.Background()
	for i := 0; i < 100 && subs() > 0; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if n := subs(); n != 0 {
		t.Errorf("%d subscriptions left behind", n)
	}
}

// Lazy field picking is the hot path of every scan. It must agree with a full decode on
// anything the encoder can produce, and never panic on anything else.
func TestPickFieldsAgreesWithFullDecode(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	var value func(depth int) any
	value = func(depth int) any {
		n := 11
		if depth == 0 {
			n = 9
		}
		switch r.Intn(n) {
		case 0:
			return nil
		case 1:
			return r.Intn(2) == 0
		case 2:
			return int64(r.Uint64() >> uint(r.Intn(63)+1))
		case 3:
			return -int64(r.Uint64() >> uint(r.Intn(63)+1))
		case 4:
			return r.NormFloat64()
		case 5:
			return strings.Repeat("字x", r.Intn(200))
		case 6:
			return time.Unix(r.Int63n(4e9), r.Int63n(1e9)).UTC()
		case 7:
			return float64(r.Intn(100)) / 4
		case 8:
			return ""
		case 9:
			l := make([]any, r.Intn(30))
			for i := range l {
				l[i] = value(depth - 1)
			}
			return l
		}
		m := map[string]any{}
		for i := r.Intn(30); i > 0; i-- {
			m[fmt.Sprint("k", r.Intn(300))] = value(depth - 1)
		}
		return m
	}
	for i := 0; i < 2000; i++ {
		doc := map[string]any{}
		for j := r.Intn(12); j > 0; j-- {
			doc[fmt.Sprint("f", r.Intn(12))] = value(3)
		}
		raw, err := encodeValue(doc)
		if err != nil {
			t.Fatal(err)
		}
		full, err := decodeDoc(raw)
		if err != nil {
			t.Fatal(err)
		}
		want := []string{fmt.Sprint("f", r.Intn(12)), fmt.Sprint("f", r.Intn(12)), "missing"}
		got, err := pickFields(string(raw), want)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range want {
			if !reflect.DeepEqual(got[f], full[f]) {
				t.Fatalf("doc %d field %s: %v want %v", i, f, got[f], full[f])
			}
		}
		// damaged input: any answer, no panic, no endless loop
		bad := slices.Clone(raw)
		for k := 0; k < 3 && len(bad) > 0; k++ {
			bad[r.Intn(len(bad))] = byte(r.Intn(256))
		}
		_, _ = pickFields(string(bad), want)
		_, _ = pickFields(string(raw[:r.Intn(len(raw)+1)]), want)
	}
}

// ---- migration ----------------------------------------------------------------

// v1Namespace writes what dopdb v0.2 would have, both engines' encodings included.
func v1Namespace(t *testing.T, cl *redis.Client, ns string) {
	t.Helper()
	ctx := context.Background()
	raw := func(v any) []byte {
		b, err := encodeCBOR(v)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	do := func(args ...any) {
		if err := cl.Do(ctx, args...).Err(); err != nil {
			t.Fatalf("%v: %v", args[:2], err)
		}
	}
	for i := 0; i < 1100; i++ {
		do("HSET", ns+":notes", fmt.Sprint("n", i), raw(map[string]any{"owner": fmt.Sprint("u", i%2), "n": i}))
	}
	do("HSET", ns+":notes", "ts", "\xa1\x62ms\xfb\x42\x79\xb7\x6d\xaa\x80\x00\x00") // {ms: float64(1767225600000)}, as v0.2 TS wrote it
	do("HSET", ns+":notes:__uniq:code", "x", "n1")
	do("HSET", ns+":old:name", "a", raw(map[string]any{"v": 1}))
	do("RPUSH", ns+":queues:work", raw(1.0), raw("1"), raw(map[string]any{"b": 1, "a": 2}))
	do("RPUSH", ns+":queues:stray", raw("x"))
	do("HSET", ns+":queues:__owner", "work", "ana@x.io\x1f1767225600000", "gone", "bob\x1f1767225600000")
	do("SADD", ns+":tags:t:1", raw(1.0), raw(int64(1)), raw("z")) // one member, spelled two ways
	do("ZADD", ns+":board:top", 1.5, "ann", 3, "bob")
	do("SET", ns+":cfg:k", raw([]any{1.0, 2.5}), "PX", 90_000)
}

func TestIntegrationMigrateV1(t *testing.T) {
	cl := connectOrSkip(t)
	defer cl.Close()
	from, to := testNamespace("mig1"), testNamespace("mig2")
	defer dropNamespace(cl, from)
	defer dropNamespace(cl, to)
	v1Namespace(t, cl, from)
	ctx := context.Background()

	// v0.3 refuses to serve the old namespace, and says what to do
	if err := newBackend(cl, from).open(ctx); !errors.Is(err, ErrLayout) || !strings.Contains(err.Error(), "dopdb-migrate") {
		t.Fatalf("open(v1) = %v", err)
	}

	opt := MigrateOptions{From: from, To: to, Apply: true}
	rep, err := MigrateV1(ctx, cl, opt)
	if err != nil || rep.Applied || len(rep.Problems) != 1 || !strings.Contains(rep.Problems[0], "old:name") {
		t.Fatalf("an illegal name must stop the copy: %v\n%v", err, rep)
	}
	if n, _ := cl.Exists(ctx, to+":h:notes").Result(); n != 0 {
		t.Fatal("something was written in spite of a problem")
	}
	opt.Rename = map[string]string{"old:name": "oldname"}
	rep, err = MigrateV1(ctx, cl, opt)
	if err != nil || !rep.Applied || len(rep.Problems) != 0 {
		t.Fatalf("migrate: %v\n%v", err, rep)
	}
	t.Logf("report:\n%s", rep)
	if len(rep.Notes) != 1 || !strings.Contains(rep.Notes[0], "stray") {
		t.Errorf("notes = %q", rep.Notes)
	}

	ds := NewDatasources()
	ds.Add("default", cl, to)
	SetDatasources(ds)
	defer SetDatasources(nil)
	type note struct {
		Owner string `json:"owner"`
		N     int    `json:"n"`
		MS    int64  `json:"ms"`
	}
	notes := New[string, note](WithCollection("notes"))
	if n, err := notes.HLen(); err != nil || n != 1101 {
		t.Errorf("notes = %d, %v", n, err)
	}
	if d, err := notes.HGet("ts"); err != nil || d.MS != 1767225600000 {
		t.Errorf("a timestamp written by v0.2 TypeScript = %+v, %v", d, err)
	}
	if n, _ := New[string, note](WithCollection("oldname")).HLen(); n != 1 {
		t.Errorf("renamed collection has %d documents", n)
	}
	queues := NewList[string, any](WithCollection("queues"))
	if got, err := queues.As("ana@x.io").LRange("work", 0, -1); err != nil || len(got) != 3 || fmt.Sprint(got[0]) != "1" {
		t.Errorf("ana's list = %v, %v", got, err)
	}
	if n, _ := queues.LLen("stray"); n != 1 {
		t.Errorf("the unowned list was lost")
	}
	if n, _ := NewSet[string](WithCollection("tags")).SCard("t:1"); n != 2 {
		t.Errorf("tags = %d members want 2 (1 and z)", n)
	}
	if v, err := NewZSet[string](WithCollection("board")).ZScore("top", "bob"); err != nil || v != 3 {
		t.Errorf("zscore = %v, %v", v, err)
	}
	if ttl, err := cl.Do(ctx, "PTTL", to+":s:cfg:k").Int64(); err != nil || ttl <= 0 || ttl > 90_000 {
		t.Errorf("ttl = %d, %v", ttl, err)
	}
	if n, _ := cl.HLen(ctx, from+":notes").Result(); n != 1101 {
		t.Errorf("the old namespace changed: %d", n)
	}
	if _, err := MigrateV1(ctx, cl, opt); err == nil {
		t.Error("migrated into a namespace that is not empty")
	}
}
