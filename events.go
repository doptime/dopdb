package dopdb

import (
	"context"
	"errors"
	"sync"

	"github.com/redis/go-redis/v9"
)

// ----------------------------------------------------------------------------
// Change events (WATCH).
//
// The commit script publishes one event per changed document on <ns>:e:<coll>. That
// needs no server configuration, and has two limits worth stating: only writes made
// through dopdb are seen, and pub/sub does not replay.
//
// An event names the document's owner, so a scoped watcher is filtered without
// decoding anything — and finally receives its own deletes, which v0.2 had to
// swallow because a delete carries no document to test.
//
// Watchers share one subscription per collection. v0.2 opened a Redis connection per
// watcher, so a thousand open browser tabs were a thousand connections.
// ----------------------------------------------------------------------------

// changeEvent is one decoded notification.
type changeEvent struct{ op, id, owner, doc string }

var opNames = map[byte]string{'i': "insert", 'r': "replace", 'u': "update", 'd': "delete"}

// errLagged ends a watch whose consumer cannot keep up. Dropping the stream makes
// the client reconnect and re-read; dropping events silently would not.
var errLagged = errors.New("dopdb: watcher fell behind")

const watchBuffer = 256

type hub struct {
	b      *kvBackend
	mu     sync.Mutex
	topics map[string]*topic
}

type topic struct {
	ps   *redis.PubSub
	subs map[*subscriber]struct{}
}

type subscriber struct {
	ch  chan changeEvent
	err error // why ch was closed; read only after it is
}

func (h *hub) subscribe(ctx context.Context, coll string) (*subscriber, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	t := h.topics[coll]
	if t == nil {
		ps := h.b.rdb.Subscribe(ctx, h.b.key.events(coll))
		if _, err := ps.Receive(ctx); err != nil { // wait for the confirmation
			_ = ps.Close()
			return nil, err
		}
		t = &topic{ps: ps, subs: map[*subscriber]struct{}{}}
		if h.topics == nil {
			h.topics = map[string]*topic{}
		}
		h.topics[coll] = t
		go h.pump(coll, t)
	}
	s := &subscriber{ch: make(chan changeEvent, watchBuffer)}
	t.subs[s] = struct{}{}
	return s, nil
}

// drop removes a subscriber; the last one out closes the subscription. Call it with
// h.mu held.
func (h *hub) drop(coll string, t *topic, s *subscriber, why error) {
	if _, ok := t.subs[s]; !ok {
		return
	}
	delete(t.subs, s)
	s.err = why
	close(s.ch)
	if len(t.subs) == 0 && h.topics[coll] == t {
		delete(h.topics, coll)
		_ = t.ps.Close()
	}
}

func (h *hub) pump(coll string, t *topic) {
	for msg := range t.ps.Channel() {
		op, id, owner, doc, ok := parseEvent(msg.Payload)
		if !ok || opNames[op] == "" {
			continue
		}
		ev := changeEvent{op: opNames[op], id: id, owner: owner, doc: doc}
		h.mu.Lock()
		for s := range t.subs {
			select {
			case s.ch <- ev:
			default:
				h.drop(coll, t, s, errLagged)
			}
		}
		h.mu.Unlock()
	}
	h.mu.Lock()
	for s := range t.subs {
		h.drop(coll, t, s, errors.New("dopdb: subscription closed"))
	}
	h.mu.Unlock()
}

// close ends every watch.
func (h *hub) close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for coll, t := range h.topics {
		for s := range t.subs {
			h.drop(coll, t, s, nil)
		}
	}
}

// watch calls emit for every change in scope until ctx ends or emit fails.
func (b *kvBackend) watch(ctx context.Context, coll string, s Scope, ready func(), emit func(changeEvent) error) error {
	if err := b.open(ctx); err != nil {
		return err
	}
	if s.On() { // the owner in an event is only as good as the declaration
		if d, err := b.indexes(ctx, coll); err != nil {
			return err
		} else if d.Owner != s.Field {
			return invalid("collection %q is not owner-scoped by %q", coll, s.Field)
		}
	}
	sub, err := b.hub.subscribe(ctx, coll)
	if err != nil {
		return err
	}
	defer func() {
		b.hub.mu.Lock()
		if t := b.hub.topics[coll]; t != nil {
			b.hub.drop(coll, t, sub, nil)
		}
		b.hub.mu.Unlock()
	}()
	if ready != nil {
		ready()
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case ev, ok := <-sub.ch:
			if !ok {
				return sub.err
			}
			if s.On() && ev.owner != s.Owner {
				continue
			}
			if err := emit(ev); err != nil {
				return err // the consumer is gone
			}
		}
	}
}

// publishAll is the fallback for a server that refuses PUBLISH inside a script. A
// lost event must never fail the write that caused it.
func (b *kvBackend) publishAll(ctx context.Context, coll string, d indexDecl, ops []docOp, existed []bool) {
	pipe := b.rdb.Pipeline()
	for i, o := range ops {
		op, src := byte('i'), o.doc
		switch {
		case o.act == 'd' && !existed[i], o.act == 'n':
			continue
		case o.act == 'd':
			op, src = 'd', o.expect
		case o.event == 'u':
			op = 'u'
		case existed[i]:
			op = 'r'
		}
		owner, _ := ownerOf(src, d.Owner)
		pipe.Do(ctx, "PUBLISH", b.key.events(coll), eventFrame(op, o.id, owner, o.doc))
	}
	_, _ = pipe.Exec(ctx)
}
