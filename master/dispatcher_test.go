// SPDX-License-Identifier: MIT

package master

import (
	"log/slog"
	"sync"
	"testing"

	"github.com/otfabric/go-canopen"
)

// gatedDispatcher returns a dispatcher whose handler records the events
// and holds the first one until release is called; entered is closed when
// the handler holds it.
func gatedDispatcher(t *testing.T, max int) (d *dispatcher, got func() []Event, entered <-chan struct{}, release func()) {
	t.Helper()
	in, held := make(chan struct{}), make(chan struct{})
	var once, first sync.Once
	var mu sync.Mutex
	var events []Event
	d = newDispatcher(func(ev Event) {
		first.Do(func() { close(in); <-held })
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}, max, slog.New(slog.DiscardHandler))
	go d.run()
	release = func() { once.Do(func() { close(held) }) }
	t.Cleanup(func() { release(); d.close() })
	return d, func() []Event {
		mu.Lock()
		defer mu.Unlock()
		return append([]Event(nil), events...)
	}, in, release
}

// TestSupervisionEventsCoalesced (C6): while the handler is held, a
// node's heartbeat changes 10 000 times. One heartbeat event of that node
// waits, the latest; the others are counted as dropped. Guarding and node
// error events of the node, and the heartbeat of another node, are kept
// apart. Delivered in order once the handler goes on.
func TestSupervisionEventsCoalesced(t *testing.T) {
	d, got, entered, release := gatedDispatcher(t, 64)
	d.push(Event{Kind: EventBootDone, Node: 9})
	<-entered
	const changes = 10_000
	for i := range changes {
		k := EventHeartbeatLost
		if i%2 == 1 {
			k = EventHeartbeatResumed
		}
		d.push(Event{Kind: k, Node: 9})
	}
	d.push(Event{Kind: EventGuardingLost, Node: 9})
	d.push(Event{Kind: EventNodeError, Node: 9})
	d.push(Event{Kind: EventHeartbeatLost, Node: 10})
	d.push(Event{Kind: EventGuardingResumed, Node: 9})
	d.mu.Lock()
	waiting, queued := len(d.waiting), len(d.q)
	d.mu.Unlock()
	if queued != 4 || waiting != 4 {
		t.Fatalf("%d events queued, %d supervision keys waiting; want 4 and 4", queued, waiting)
	}
	if n := d.droppedEvents(); n != changes-1+1 {
		t.Fatalf("%d dropped, want %d", n, changes)
	}
	release()
	d.close()
	want := []struct {
		k EventKind
		n canopen.NodeID
	}{{EventBootDone, 9}, {EventHeartbeatResumed, 9}, {EventNodeError, 9}, {EventHeartbeatLost, 10}, {EventGuardingResumed, 9}}
	evs := got()
	if len(evs) != len(want) {
		t.Fatalf("delivered %v", evs)
	}
	for i, w := range want {
		if evs[i].Kind != w.k || evs[i].Node != w.n {
			t.Errorf("event %d: %v, want %v of node %d", i, evs[i], w.k, w.n)
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.waiting) != 0 {
		t.Errorf("%d supervision keys left after delivery", len(d.waiting))
	}
}

// TestEventQueueBoundsEveryKind (C6, L12): events that are not bus-driven
// are bounded too. While the handler is held, 100 results of the master's
// processes leave the newest 4 queued and 96 counted; Close delivers those
// 4 and returns.
func TestEventQueueBoundsEveryKind(t *testing.T) {
	const bound, n = 4, 100
	d, got, entered, release := gatedDispatcher(t, bound)
	d.push(Event{Kind: EventBootDone, Node: 1})
	<-entered
	for i := range n {
		d.push(Event{Kind: EventBootFailed, Node: canopen.NodeID(i%127 + 1)})
		d.push(Event{Kind: EventEMCY, Node: 2})
	}
	d.mu.Lock()
	q, lq := len(d.q), len(d.lq)
	d.mu.Unlock()
	if q != bound || lq != bound {
		t.Fatalf("queues %d and %d, want %d each", q, lq, bound)
	}
	if dropped := d.droppedEvents(); dropped != 2*(n-bound) {
		t.Fatalf("%d dropped, want %d", dropped, 2*(n-bound))
	}
	release()
	d.close()
	evs := got()
	if len(evs) != 1+2*bound {
		t.Fatalf("%d events delivered, want %d", len(evs), 1+2*bound)
	}
	failed := 0
	for _, e := range evs[1:] {
		if e.Kind == EventBootFailed {
			if want := canopen.NodeID((n-bound+failed)%127 + 1); e.Node != want {
				t.Errorf("boot failure of node %d delivered, want the newest (%d)", e.Node, want)
			}
			failed++
		}
	}
	if failed != bound {
		t.Errorf("%d boot failures delivered, want %d", failed, bound)
	}
}

// TestEventQueueBoundDropsWaitingSupervision: a supervision event that
// leaves a full queue as its oldest is no longer waiting, so the next one
// of the same node and kind is queued, not coalesced into it.
func TestEventQueueBoundDropsWaitingSupervision(t *testing.T) {
	d, got, entered, release := gatedDispatcher(t, 2)
	d.push(Event{Kind: EventBootDone, Node: 1})
	<-entered
	d.push(Event{Kind: EventHeartbeatLost, Node: 5})
	d.push(Event{Kind: EventBootDone, Node: 2})
	d.push(Event{Kind: EventBootDone, Node: 3}) // drops the heartbeat loss
	d.push(Event{Kind: EventHeartbeatResumed, Node: 5})
	if n := d.droppedEvents(); n != 2 {
		t.Fatalf("%d dropped, want 2", n)
	}
	release()
	d.close()
	evs := got()
	if len(evs) != 3 || evs[1].Node != 3 || evs[2].Kind != EventHeartbeatResumed {
		t.Fatalf("delivered %v", evs)
	}
}
