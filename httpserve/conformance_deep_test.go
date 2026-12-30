package httpserve

import (
	"fmt"
	"math/rand"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"
)

// confRich mirrors ts/conformance/server.ts Rich: every kind of value a document can hold.
// Pointers, so that "" and 0 are stored as such and not dropped by omitempty.
type confRich struct {
	S    *string    `json:"s,omitempty"`
	N    *int64     `json:"n,omitempty"`
	F    *float64   `json:"f,omitempty"`
	B    *bool      `json:"b,omitempty"`
	At   *time.Time `json:"at,omitempty"`
	Tags []string   `json:"tags,omitempty"`
	Sub  any        `json:"sub,omitempty"`
	Code *string    `json:"code,omitempty" index:"unique"`
}

// comparableBody strips what may legitimately differ between two answers: the wording of an
// error, and the spelling of an instant (…:00Z and …:00.000Z).
func comparableBody(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, x := range t {
			if k == "error" || k == "fields" {
				continue
			}
			out[k] = comparableBody(x)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, x := range t {
			out[i] = comparableBody(x)
		}
		return out
	case string:
		if at, err := time.Parse(time.RFC3339Nano, t); err == nil {
			return at.UTC().Format(time.RFC3339Nano)
		}
	}
	return v
}

type step struct{ method, path, body, who string }

// runBoth sends every step to both engines and compares status and body.
func runBoth(t *testing.T, c *tsConformance, steps []step) {
	t.Helper()
	bad := 0
	for i, s := range steps {
		tok := ""
		if s.who != "" {
			tok = tokenFor(t, s.who)
		}
		gs, gb := httpCall(t, c.goBase, s.method, s.path, tok, s.body)
		ts, tb := httpCall(t, c.tsBase, s.method, s.path, tok, s.body)
		if gs != ts || !reflect.DeepEqual(comparableBody(gb), comparableBody(tb)) {
			t.Errorf("step %d [%s] %s %s %s\n  Go %d %v\n  TS %d %v", i, s.who, s.method, s.path, s.body, gs, gb, ts, tb)
			if bad++; bad > 12 {
				t.Fatal("too many differences")
			}
		}
	}
}

func q(s string) string { return url.QueryEscape(s) }

// Everything a client can get wrong, and every shape of answer: the two engines must agree
// on the status, the code and the whole body.
func TestConformanceContract(t *testing.T) {
	c := setupConformance(t)
	defer c.close()
	post, get := "POST", "GET"
	runBoth(t, c, []step{
		// writes and their answers
		{post, "/api/hset/rich?f=a", `{"s":"x","n":5,"f":1.5,"b":true,"at":"2026-05-01T00:00:00Z","tags":["p","q"],"sub":{"k":[1,2.5,null]},"code":"A"}`, "u"},
		{get, "/api/hget/rich?f=a", "", "u"},
		{post, "/api/hset/rich?f=b", `{"s":"汉字😀","n":7,"code":"B"}`, "u"},
		{post, "/api/hset/rich?f=ana@example.com", `{"s":"e"}`, "u"},
		{get, "/api/hget/rich?f=ana@example.com", "", "u"},
		{post, "/api/hset/rich?f=@uid", `{"s":"me"}`, "zed"},
		{get, "/api/hget/rich?f=zed", "", "u"},
		{post, "/api/hset/rich?f=@uid", `{"s":"me"}`, ""},
		// refused bodies leave the document alone
		{post, "/api/hset/rich?f=a", `{"s":`, "u"}, {post, "/api/hset/rich?f=a", `null`, "u"}, {post, "/api/hset/rich?f=a", `[1]`, "u"},
		{post, "/api/hset/rich?f=a", ``, "u"}, {post, "/api/hset/rich?f=a", `{"n":"five"}`, "u"}, {post, "/api/hset/rich?f=a", `{"at":"yesterday"}`, "u"},
		{post, "/api/hmset/rich", `{"a":{"s":"y"},"c":5}`, "u"}, {post, "/api/hmset/rich", `{}`, "u"},
		{get, "/api/hget/rich?f=a", "", "u"},
		// unique
		{post, "/api/hset/rich?f=c", `{"code":"A"}`, "u"}, {post, "/api/hsetnx/rich?f=c", `{"code":"A"}`, "u"},
		{post, "/api/hmset/rich", `{"c":{"code":"C"},"d":{"code":"C"}}`, "u"}, {get, "/api/hexists/rich?f=c", "", "u"},
		{post, "/api/hmset/rich", `{"a":{"code":"B"},"b":{"code":"A"}}`, "u"}, // a swap
		{get, "/api/hmget/rich?f=a&f=nope&f=b", "", "u"},
		{post, "/api/hsetnx/rich?f=a", `{"s":"no"}`, "u"}, {post, "/api/hsetnx/rich?f=nx", `{"s":"yes"}`, "u"},
		// increments
		{post, "/api/hincrby/rich?f=b&field=n&n=3", "", "u"}, {post, "/api/hincrbyfloat/rich?f=b&field=f&n=0.5", "", "u"},
		{post, "/api/hincrby/rich?f=b&field=sub.deep.x&n=2", "", "u"}, {post, "/api/hincrby/rich?f=b&field=code&n=1", "", "u"},
		{post, "/api/hincrby/rich?f=b&field=n&n=1.5", "", "u"}, {post, "/api/hincrby/rich?f=b&field=n", "", "u"}, {post, "/api/hincrby/rich?f=b&n=1", "", "u"},
		{post, "/api/hincrby/rich?f=b&field=code.x&n=1", "", "u"}, {post, "/api/hincrby/rich?f=b&field=_id&n=1", "", "u"},
		{post, "/api/hincrby/rich?f=new&field=n&n=4", "", "u"},
		{get, "/api/hgetall/rich", "", "u"}, {get, "/api/hvals/rich", "", "u"}, {get, "/api/hkeys/rich", "", "u"}, {get, "/api/hlen/rich", "", "u"},
		// queries
		{post, "/api/find/rich?s=" + q(`{"n":-1}`), `{}`, "u"}, {post, "/api/find/rich?s=" + q(`{"n":-1}`) + "&limit=2&skip=1", `{}`, "u"},
		{post, "/api/find/rich?s=" + q(`{"s":1}`), `{"s":{"$exists":true}}`, "u"}, {post, "/api/find/rich?p=" + q(`{"n":1}`), `{}`, "u"},
		{post, "/api/find/rich?p=" + q(`{"n":0,"_id":0}`), `{"n":{"$gt":1}}`, "u"}, {post, "/api/find/rich?limit=2", ``, "u"},
		{get, "/api/find/rich?q=" + q(`{"n":{"$gte":5}}`), "", "u"}, {post, "/api/find/rich", `{"at":{"$gte":"2026-06-01T00:00:00Z"}}`, "u"},
		{post, "/api/find/rich", `{"at":{"$gte":"2026-01-01"}}`, "u"}, {post, "/api/find/rich", `{"s":{"$regex":"^汉"}}`, "u"},
		{post, "/api/count/rich", `{"n":{"$mod":[2,1]}}`, "u"}, {post, "/api/findone/rich", `{"n":1000}`, "u"}, {post, "/api/findone/rich", `{"code":"A"}`, "u"},
		{post, "/api/find/rich", `{"n":{"$mod":[0.5,0]}}`, "u"}, {post, "/api/find/rich", `{"s":{"$regex":"("}}`, "u"}, {post, "/api/find/rich", `{"$where":"1"}`, "u"},
		{post, "/api/find/rich", `[]`, "u"}, {post, "/api/find/rich", `{`, "u"}, {post, "/api/find/rich?limit=abc", `{}`, "u"},
		{post, "/api/find/rich?s=" + q(`{"n":"down"}`), `{}`, "u"}, {post, "/api/find/rich?s=5", `{}`, "u"},
		{post, "/api/sql/rich", `SELECT * FROM rich WHERE s LIKE '%x%' ORDER BY n DESC LIMIT 5`, "u"}, {post, "/api/sql/rich", `{"sql":"SELECT COUNT(*) FROM rich WHERE n >= 1"}`, "u"},
		{post, "/api/sql/rich", `SELECT s, n FROM rich ORDER BY _id`, "u"}, {post, "/api/sql/rich", `SELECT * FROM notes`, "u"}, {post, "/api/sql/rich", ``, "u"},
		{get, "/api/hscan/rich?count=1000", "", "u"}, {get, "/api/hscan/rich?count=x", "", "u"}, {get, "/api/hscannovalues/rich?match=a*&count=1000", "", "u"},
		// routing, methods, permissions
		{get, "/api/hget/rich", "", "u"}, {get, "/api/hmget/rich", "", "u"}, {post, "/api/del/rich", "", "u"}, {get, "/api/del/rich?f=a", "", "u"},
		{"PUT", "/api/hget/rich?f=a", "{}", "u"}, {get, "/api/nope/rich", "", "u"}, {get, "/api/hget/unknown?f=a", "", "u"}, {get, "/api/hget/rich/extra?f=a", "", "u"},
		{get, "/api/", "", "u"}, {get, "/api/hlen/rich?ds=typo", "", "u"}, {get, "/api/ghost", "", "u"}, {get, "/api/hgetall/notes", "", ""},
		{post, "/api/del/rich?f=a&f=nope&f=a", "", "u"}, {post, "/api/hdel/rich?f=nope", "", "u"},
		// entries: answers and refusals
		{post, "/api/strset/strvals?f=k", `{"v":{"a":[1,2.5]}}`, ""}, {get, "/api/strget/strvals?f=k", "", ""}, {get, "/api/strget/strvals?f=nope", "", ""},
		{post, "/api/strset/strvals?f=k", `{}`, ""}, {post, "/api/strset/strvals?f=k", `{"v":null}`, ""}, {post, "/api/strset/strvals?f=k&expiration=-1", `{"v":1}`, ""},
		{post, "/api/strset/strvals?f=k&expiration=soon", `{"v":1}`, ""}, {post, "/api/strsetall/strvals", `{"a":1,"b:c":"two"}`, ""}, {post, "/api/strsetall/strvals", `[]`, ""},
		{get, "/api/strgetall/strvals", "", ""}, {get, "/api/strgetall/strvals?match=b*", "", ""}, {post, "/api/strdel/strvals?f=a&f=nope", "", ""},
		{post, "/api/rpush/listvals?f=l", `{"items":[1,"1",1.5,{"a":1},null]}`, ""}, {post, "/api/lpush/listvals?f=l", `{"items":["x","y"]}`, ""}, {get, "/api/lrange/listvals?f=l", "", ""},
		{get, "/api/lrange/listvals?f=l&start=1&stop=-2", "", ""}, {get, "/api/lrange/listvals?f=l&start=x", "", ""}, {get, "/api/lindex/listvals?f=l&index=99", "", ""},
		{get, "/api/lindex/listvals?f=l&index=-1", "", ""}, {get, "/api/lindex/listvals?f=l&index=abc", "", ""}, {post, "/api/lset/listvals?f=l&index=0", `{"item":9}`, ""},
		{post, "/api/lset/listvals?f=l&index=99", `{"item":9}`, ""}, {post, "/api/lrem/listvals?f=l&count=0", `{"item":1}`, ""}, {post, "/api/lrem/listvals?f=l&count=x", `{"item":1}`, ""},
		{post, "/api/linsertbefore/listvals?f=l", `{"pivot":9,"item":8}`, ""}, {post, "/api/linsertafter/listvals?f=l", `{"pivot":"none","item":8}`, ""}, {post, "/api/ltrim/listvals?f=l&start=0&stop=1", "", ""},
		{post, "/api/lpop/listvals?f=l", "", ""}, {post, "/api/rpop/listvals?f=l", "", ""}, {post, "/api/rpop/listvals?f=l", "", ""}, {get, "/api/llen/listvals?f=l", "", ""},
		{post, "/api/rpush/listvals?f=l", `{"items":"x"}`, ""}, {post, "/api/rpush/listvals?f=l", `{}`, ""},
		{post, "/api/sadd/setvals?f=s", `{"members":[1,1.0,"1",2.5,{"b":1,"a":2},{"a":2,"b":1}]}`, ""}, {get, "/api/smembers/setvals?f=s", "", ""}, {get, "/api/scard/setvals?f=s", "", ""},
		{get, "/api/sismember/setvals?f=s&member=1", "", ""}, {post, "/api/sismember/setvals?f=s", `{"member":1}`, ""}, {post, "/api/sismember/setvals?f=s", `{"member":3}`, ""},
		{post, "/api/srem/setvals?f=s", `{"members":[1,7]}`, ""},
		{post, "/api/zadd/zsetvals?f=z", `{"a":1,"b":2.5,"c":-1}`, ""}, {post, "/api/zadd/zsetvals?f=z", `{"a":"x"}`, ""}, {get, "/api/zrange/zsetvals?f=z&withscores=1", "", ""}, {get, "/api/zrevrange/zsetvals?f=z&start=0&stop=1", "", ""},
		{get, "/api/zrangebyscore/zsetvals?f=z&min=0&max=inf", "", ""}, {get, "/api/zrangebyscore/zsetvals?f=z&min=low", "", ""}, {get, "/api/zrevrangebyscore/zsetvals?f=z&max=2.5&withscores=true", "", ""},
		{get, "/api/zscore/zsetvals?f=z&member=b", "", ""}, {get, "/api/zscore/zsetvals?f=z&member=no", "", ""}, {get, "/api/zscore/zsetvals?f=z", "", ""}, {get, "/api/zrank/zsetvals?f=z&member=b", "", ""}, {get, "/api/zrevrank/zsetvals?f=z&member=no", "", ""},
		{post, "/api/zincrby/zsetvals?f=z&member=a&n=1.5", "", ""}, {post, "/api/zincrby/zsetvals?f=z&member=a", "", ""}, {get, "/api/zcount/zsetvals?f=z&min=2", "", ""}, {get, "/api/zcard/zsetvals?f=z", "", ""},
		{post, "/api/zrem/zsetvals?f=z", `{"members":["c",1]}`, ""}, {post, "/api/zrem/zsetvals?f=z", `{"members":["c"]}`, ""}, {post, "/api/zpopmin/zsetvals?f=z", "", ""}, {post, "/api/zpopmax/zsetvals?f=z&count=5", "", ""},
		{post, "/api/zremrangebyscore/zsetvals?f=z", "", ""}, {post, "/api/zremrangebyrank/zsetvals?f=z", "", ""},
	})
}

// A long random walk over a small key space, so that operations keep colliding. The seed is
// logged; a difference found once can be replayed.
func TestConformanceRandomWalk(t *testing.T) {
	c := setupConformance(t)
	defer c.close()
	seed := time.Now().UnixNano()
	t.Logf("seed %d", seed)
	r := rand.New(rand.NewSource(seed))
	pick := func(xs ...string) string { return xs[r.Intn(len(xs))] }
	key := func() string { return pick("k1", "k2", "k3", "k4", "a:b", "@uid") }
	who := func() string { return pick("alice", "bob") }
	val := func() string {
		return pick(`1`, `1.0`, `2.5`, `"x"`, `"1"`, `true`, `[1,{"a":2}]`, `{"b":1,"aa":2}`, `-7`, `1767225600000`)
	}
	rich := func() string {
		return fmt.Sprintf(`{"s":%q,"n":%d,"f":%v,"sub":%s,"code":%q}`, pick("", "a", "B", "汉"), r.Intn(9)-4, float64(r.Intn(9))/2, val(), pick("", "A", "B", "C"))
	}
	filter := func() string {
		return pick(`{}`, `{"n":{"$gt":0}}`, `{"s":"a"}`, `{"$or":[{"code":"A"},{"n":{"$lt":0}}]}`, `{"f":{"$gte":1.5}}`, `{"sub":1}`, `{"sub.aa":2}`, `{"_id":{"$regex":"^k"}}`, `{"_id":"k1"}`, `{"_id":{"$in":["k3","k1","k1",7,"zz"]},"n":{"$lt":3}}`, `{"$and":[{"_id":{"$eq":"k2"}},{"n":{"$exists":true}}]}`, `{"_id":{"$ne":"k1"}}`, `{"$or":[{"_id":"k1"},{"_id":"k2"}]}`, `{"code":{"$ne":"A"}}`, `{"s":{"$nin":["a","B"]}}`)
	}
	sortBy := func() string { return q(pick(`{"n":1}`, `{"n":-1}`, `{"s":1,"n":-1}`, `{"f":-1}`, `{"sub":1}`)) }
	var steps []step
	for i := 0; i < 700; i++ {
		k, w := q(key()), who()
		switch r.Intn(22) {
		case 0, 1, 2:
			steps = append(steps, step{"POST", "/api/hset/rich?f=" + k, rich(), w})
		case 3:
			steps = append(steps, step{"POST", "/api/hsetnx/rich?f=" + k, rich(), w})
		case 4:
			steps = append(steps, step{"POST", "/api/hmset/rich", fmt.Sprintf(`{"k1":%s,"k3":%s}`, rich(), rich()), w})
		case 5:
			steps = append(steps, step{"POST", "/api/hdel/rich?f=" + k + "&f=k2", "", w})
		case 6:
			steps = append(steps, step{"POST", "/api/hincrby/rich?f=" + k + "&field=" + pick("n", "sub.c", "s", "sub") + "&n=" + pick("1", "-3"), "", w})
		case 7:
			steps = append(steps, step{"POST", "/api/hincrbyfloat/rich?f=" + k + "&field=f&n=" + pick("0.5", "-1", "0.1"), "", w})
		case 8, 9:
			steps = append(steps, step{"POST", fmt.Sprintf("/api/find/rich?s=%s&limit=%d&skip=%d", sortBy(), 1+r.Intn(4), r.Intn(3)), filter(), w})
		case 10:
			steps = append(steps, step{"POST", "/api/count/rich", filter(), w})
		case 11:
			steps = append(steps, step{"GET", pick("/api/hgetall/rich", "/api/hkeys/rich", "/api/hlen/rich", "/api/hvals/rich"), "", w})
		case 12, 13:
			steps = append(steps, step{"POST", "/api/" + pick("hset", "hsetnx") + "/notes?f=" + k, `{"text":"t"}`, w})
		case 14:
			steps = append(steps, step{"POST", "/api/hdel/notes?f=" + k, "", w})
		case 15, 16:
			steps = append(steps, step{"GET", pick("/api/hgetall/notes", "/api/hkeys/notes", "/api/hlen/notes", "/api/find/notes?limit=2", "/api/find/notes?q="+q(`{"_id":{"$in":["k1","k2","k3"]}}`), "/api/hget/notes?f="+k), "", w})
		case 17:
			steps = append(steps, step{"POST", "/api/" + pick("lpush", "rpush") + "/mylists?f=" + k, `{"items":[` + val() + `,` + val() + `]}`, w})
		case 18:
			steps = append(steps, step{"POST", "/api/" + pick("lpop", "rpop") + "/mylists?f=" + k, "", w})
		case 19:
			steps = append(steps, step{"POST", "/api/lrem/mylists?f=" + k + "&count=" + pick("0", "1", "-1"), `{"item":` + val() + `}`, w})
		case 20:
			steps = append(steps, step{"GET", pick("/api/lrange/mylists?f="+k, "/api/strgetall/mystrs", "/api/strget/mystrs?f="+k), "", w})
		case 21:
			steps = append(steps, step{"POST", "/api/strset/mystrs?f=" + k, `{"v":` + val() + `}`, w})
		}
	}
	runBoth(t, c, steps)
}

// One namespace, two engines. This is what "the same storage format" has to mean: either
// engine can take over the other's data, indexes and all, while both are running.
func TestConformanceSharedNamespace(t *testing.T) {
	c := setupConformance(t)
	defer c.close()
	alice, bob := tokenFor(t, "alice"), tokenFor(t, "bob")
	type eng struct{ name, base, ds string }
	engines := []eng{{"TS", c.tsBase, ""}, {"Go", c.goBase, "&ds=ts"}} // both on the TS namespace
	call := func(e eng, method, path, body, tok string) (int, any) {
		if !strings.Contains(path, "?") {
			path += "?"
		}
		return httpCall(t, e.base, method, path+e.ds, tok, body)
	}
	for i, w := range engines {
		r := engines[1-i]
		what := w.name + " writes, " + r.name + " reads: "
		id := "x" + w.name
		doc := fmt.Sprintf(`{"s":"é","n":1767225600000,"f":2.25,"at":"2026-05-01T00:00:00Z","sub":{"zz":1,"a":[1,2.5]},"code":"%s"}`, w.name)
		if st, b := call(w, "POST", "/api/hset/rich?f="+id, doc, alice); st != 200 {
			t.Fatalf("%s hset = %d %v", what, st, b)
		}
		st, got := call(r, "GET", "/api/hget/rich?f="+id, "", alice)
		_, own := call(w, "GET", "/api/hget/rich?f="+id, "", alice)
		if st != 200 || !reflect.DeepEqual(comparableBody(got), comparableBody(own)) {
			t.Errorf("%s hget = %d %v, want %v", what, st, got, own)
		}
		for _, f := range []string{`{"at":{"$gt":"2026-04-30"},"code":"` + w.name + `"}`, `{"n":1767225600000,"code":"` + w.name + `"}`} {
			if st, b := call(r, "POST", "/api/count/rich", f, alice); st != 200 || bodyField(t, b, "count") != 1.0 {
				t.Errorf("%s count %s = %d %v", what, f, st, b)
			}
		}
		// a unique value taken by one engine is taken for the other
		if st, _ := call(r, "POST", "/api/hset/rich?f=other", `{"code":"`+w.name+`"}`, alice); st != 409 {
			t.Errorf("%s duplicate unique value = %d want 409", what, st)
		}
		// so is a set member, whatever its type
		call(w, "POST", "/api/sadd/setvals?f=s"+w.name, `{"members":[1,2.5,{"b":1,"aa":2}]}`, "")
		if _, b := call(r, "POST", "/api/sadd/setvals?f=s"+w.name, `{"members":[{"aa":2,"b":1},2.5,1.0]}`, ""); bodyField(t, b, "added") != 0.0 {
			t.Errorf("%s set members are not recognised: %v", what, b)
		}
		// and the owner index
		call(w, "POST", "/api/hset/notes?f=n"+w.name, `{"text":"t"}`, alice)
		if _, b := call(r, "GET", "/api/hkeys/notes", "", alice); !strings.Contains(fmt.Sprint(b), "n"+w.name) {
			t.Errorf("%s hkeys = %v", what, b)
		}
		if _, b := call(r, "GET", "/api/hkeys/notes", "", bob); len(b.([]any)) != 0 {
			t.Errorf("%s bob sees %v", what, b)
		}
		if st, _ := call(r, "POST", "/api/hset/notes?f=n"+w.name, `{"text":"mine"}`, bob); st != 403 {
			t.Errorf("%s bob overwrites alice = %d", what, st)
		}
		call(w, "POST", "/api/strset/mystrs?f=k"+w.name, `{"v":[1,"a"]}`, bob)
		if _, b := call(r, "GET", "/api/strget/mystrs?f=k"+w.name, "", bob); !reflect.DeepEqual(b, []any{1.0, "a"}) {
			t.Errorf("%s strget = %v", what, b)
		}
	}
	// both engines incrementing one document at once lose nothing
	done := make(chan int, 2)
	for _, e := range engines {
		go func(e eng) {
			bad := 0
			for i := 0; i < 60; i++ {
				if st, _ := call(e, "POST", "/api/hincrby/rich?f=ctr&field=n&n=1", "", alice); st != 200 {
					bad++
				}
			}
			done <- bad
		}(e)
	}
	if bad := <-done + <-done; bad > 0 {
		t.Errorf("%d increments failed", bad)
	}
	if _, b := call(engines[0], "GET", "/api/hget/rich?f=ctr", "", alice); bodyField(t, b, "n") != 120.0 {
		t.Errorf("n = %v want 120", bodyField(t, b, "n"))
	}
}
