// SPDX-License-Identifier: MIT

package master

import (
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/internal/testbus"
	"github.com/otfabric/go-canopen/lss"
)

// refusal is the event of a device that is not the expected one.
func refusal(id canopen.NodeID) Event {
	return Event{Kind: EventBootFailed, Node: id, Err: &BootError{Node: id, Status: BootVendorID, Err: fmt.Errorf("%w: test", ErrIdentity)}}
}

// TestSecurityHandlerIndependent (OBS-R03): an event handler that does not
// return and a flood of other events keep no security fact from the
// security handler, and its losses are counted apart.
func TestSecurityHandlerIndependent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hold := make(chan struct{})
		facts := make(chan Event, 16)
		m, err := New(testbus.Ports(t, 1)[0], WithEventQueue(2), WithEventHandler(func(Event) { <-hold }),
			WithSecurityHandler(func(ev Event) { facts <- ev }))
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Start(); err != nil {
			t.Fatal(err)
		}
		m.report(refusal(9))
		for i := range 50 {
			m.report(Event{Kind: EventHeartbeatLost, Node: canopen.NodeID(i + 1)})
			m.report(Event{Kind: EventEMCY, Node: 3})
			m.report(Event{Kind: EventBootFailed, Node: 4, Err: errors.New("no answer")})
		}
		m.report(Event{Kind: EventLSSAssigned, Node: 8, LSS: &lss.Assignment{NodeID: 8}})
		m.report(Event{Kind: EventNetworkBootFailed, Node: 9, Err: refusal(9).Err})
		synctest.Wait()
		want := []EventKind{EventBootFailed, EventLSSAssigned, EventNetworkBootFailed}
		if len(facts) != len(want) {
			t.Fatalf("%d facts delivered, want %d", len(facts), len(want))
		}
		for _, k := range want {
			if ev := <-facts; ev.Kind != k || ev.Time.IsZero() || ev.LostBefore != 0 {
				t.Errorf("fact %+v, want %v", ev, k)
			}
		}
		if st := m.Stats(); st.SecurityEventsDropped != 0 || st.EventsDropped == 0 {
			t.Errorf("security events dropped %d, events dropped %d", st.SecurityEventsDropped, st.EventsDropped)
		}
		start := time.Now()
		_ = m.Close()
		if d := time.Since(start); d > time.Second {
			t.Errorf("Close took %v", d)
		}
		close(hold)
	})
}

// TestSecurityHandlerBounded (C6): a security handler that does not return
// holds at most securityQueue facts, the others are counted and announced,
// and Close waits at most one second.
func TestSecurityHandlerBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hold := make(chan struct{})
		got := make(chan Event, 2*securityQueue)
		m, err := New(testbus.Ports(t, 1)[0], WithSecurityHandler(func(ev Event) { <-hold; got <- ev }))
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Start(); err != nil {
			t.Fatal(err)
		}
		m.report(refusal(1))
		synctest.Wait()
		for range securityQueue + 5 {
			m.report(refusal(2))
		}
		if n := m.Stats().SecurityEventsDropped; n != 5 {
			t.Errorf("%d facts dropped, want 5", n)
		}
		hold <- struct{}{}
		hold <- struct{}{}
		synctest.Wait()
		if <-got; (<-got).LostBefore != 5 {
			t.Error("the gap is not announced")
		}
		start := time.Now()
		_ = m.Close()
		if d := time.Since(start); d > time.Second {
			t.Errorf("Close took %v", d)
		}
		if st := m.Stats(); st.HandlerAbandoned != 1 || st.SecurityEventsDropped != 5+securityQueue-2 {
			t.Errorf("abandoned %d, dropped %d", st.HandlerAbandoned, st.SecurityEventsDropped)
		}
		close(hold)
	})
}

// TestSecurityHandlerClosesMaster: the security handler may close the
// master, which does not wait for it.
func TestSecurityHandlerClosesMaster(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var m *Master
		var closed atomic.Bool
		m, err := New(testbus.Ports(t, 1)[0], WithSecurityHandler(func(Event) {
			_ = m.Close()
			closed.Store(true)
		}))
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Start(); err != nil {
			t.Fatal(err)
		}
		m.report(refusal(1))
		synctest.Wait()
		if !closed.Load() {
			t.Error("Close from the security handler did not return")
		}
		_ = m.Close()
	})
}

// TestEventLostBefore: the event handler's next event tells how many were
// dropped before it.
func TestEventLostBefore(t *testing.T) {
	d, got, entered, release := gatedDispatcher(t, 2)
	d.push(Event{Kind: EventBootDone, Node: 1})
	<-entered
	for i := range 5 {
		d.push(Event{Kind: EventEMCY, Node: canopen.NodeID(i + 1)})
	}
	release()
	d.close()
	if evs := got(); len(evs) != 3 || evs[0].LostBefore != 0 || evs[1].LostBefore != 3 || evs[2].LostBefore != 0 {
		t.Errorf("events %+v", evs)
	}
}
