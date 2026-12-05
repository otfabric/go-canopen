// SPDX-License-Identifier: MIT

package nmt

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/internal/testbus"
)

// gate is a transition handler that blocks the transitions to one state
// until released, and records every transition it was called for.
type gate struct {
	block   canopen.NMTState
	entered chan StateChange
	release chan struct{}

	mu    sync.Mutex
	calls []StateChange
}

func newGate(block canopen.NMTState) *gate {
	return &gate{block: block, entered: make(chan StateChange, 8), release: make(chan struct{})}
}

func (g *gate) handle(sc StateChange) {
	g.mu.Lock()
	g.calls = append(g.calls, sc)
	g.mu.Unlock()
	if sc.To == g.block {
		g.entered <- sc
		<-g.release
	}
}

func (g *gate) transitions() []canopen.NMTState {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []canopen.NMTState
	for _, sc := range g.calls {
		out = append(out, sc.To)
	}
	return out
}

// startGated starts a slave of node 5 with a transition handler g and a
// state handler recording into ev; it waits for Pre-operational.
func startGated(t *testing.T, g *gate, ev *events[StateChange]) (*Slave, *Master) {
	t.Helper()
	a, b := testbus.Pair(t)
	s, err := NewSlave(a, 5, WithTransitionHandler(g.handle), WithStateHandler(ev.add))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if s.State() != canopen.StatePreOperational {
		t.Fatalf("state %v after Start", s.State())
	}
	return s, NewMaster(b)
}

// TestTransitionHandlerBeforeState: the transition handler runs before
// the slave takes the new state: while it runs, State and an error
// control service report the state the slave leaves and the state
// handler has not run; once it returned, the slave reports the new state
// and the state handler sees the same change.
func TestTransitionHandlerBeforeState(t *testing.T) {
	g := newGate(canopen.StateOperational)
	ev := newEvents[StateChange]()
	s, m := startGated(t, g, ev)
	ev.wait(t, time.Second, func(c StateChange) bool { return c.To == canopen.StatePreOperational })
	if got := g.transitions(); len(got) != 1 || got[0] != canopen.StatePreOperational {
		t.Fatalf("transitions at boot-up %v", got)
	}
	if err := m.Send(context.Background(), 5, canopen.NMTStart); err != nil {
		t.Fatal(err)
	}
	sc := <-g.entered
	if sc.From != canopen.StatePreOperational || sc.To != canopen.StateOperational || sc.Command != canopen.NMTStart || sc.Node != 5 {
		t.Fatalf("transition %+v", sc)
	}
	time.Sleep(20 * time.Millisecond)
	if st := s.State(); st != canopen.StatePreOperational {
		t.Fatalf("state %v while the transition handler runs", st)
	}
	ev.none(t, 20*time.Millisecond, func(StateChange) bool { return true })
	close(g.release)
	got := ev.wait(t, time.Second, func(StateChange) bool { return true })
	if got != sc || s.State() != canopen.StateOperational {
		t.Fatalf("state handler %+v (transition %+v), state %v", got, sc, s.State())
	}
}

// TestTransitionsSerialised: a state change by another goroutine waits
// until the running transition took its state; the transition handler
// calls come in that order, each state handler call follows its
// transition, and the last state holds.
func TestTransitionsSerialised(t *testing.T) {
	g := newGate(canopen.StateOperational)
	ev := newEvents[StateChange]()
	s, m := startGated(t, g, ev)
	ev.wait(t, time.Second, func(c StateChange) bool { return c.To == canopen.StatePreOperational })
	if err := m.Send(context.Background(), 5, canopen.NMTStart); err != nil {
		t.Fatal(err)
	}
	<-g.entered
	done := make(chan error, 1)
	go func() { done <- s.SetState(canopen.StateStopped) }()
	select {
	case err := <-done:
		t.Fatalf("SetState returned (%v) while a transition runs", err)
	case <-time.After(50 * time.Millisecond):
	}
	if got := g.transitions(); len(got) != 2 {
		t.Fatalf("transitions %v while the first runs", got)
	}
	close(g.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	want := []canopen.NMTState{canopen.StatePreOperational, canopen.StateOperational, canopen.StateStopped}
	got := g.transitions()
	if len(got) != len(want) || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("transitions %v, want %v", got, want)
	}
	// The state handlers run once each transition took its state, on the
	// goroutine that made it (the slave's, the SetState caller's): they
	// may run concurrently and in either order (WithStateHandler).
	seen := map[[2]canopen.NMTState]bool{}
	for range 2 {
		sc := ev.wait(t, time.Second, func(StateChange) bool { return true })
		seen[[2]canopen.NMTState{sc.From, sc.To}] = true
	}
	if !seen[[2]canopen.NMTState{canopen.StatePreOperational, canopen.StateOperational}] ||
		!seen[[2]canopen.NMTState{canopen.StateOperational, canopen.StateStopped}] {
		t.Fatalf("state handler calls %v", seen)
	}
	if s.State() != canopen.StateStopped {
		t.Fatalf("state %v", s.State())
	}
}

// TestTransitionHandlerFails: a transition handler that does not return
// normally is logged and the slave takes the new state all the same.
func TestTransitionHandlerFails(t *testing.T) {
	a, _ := testbus.Pair(t)
	s, err := NewSlave(a, 5, WithTransitionHandler(func(sc StateChange) {
		if sc.To == canopen.StateStopped {
			panic("transition")
		}
	}))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if err := s.SetState(canopen.StateStopped); err != nil {
		t.Fatal(err)
	}
	if s.State() != canopen.StateStopped {
		t.Fatalf("state %v", s.State())
	}
	if err := s.SetState(canopen.StateOperational); err != nil || s.State() != canopen.StateOperational {
		t.Fatalf("after a failed handler: %v, state %v", err, s.State())
	}
}

// TestCloseDuringTransition: Close does not wait for the transition
// handler of a transition an NMT command started: it abandons it, the
// transition completes, and nothing changes the state afterwards.
func TestCloseDuringTransition(t *testing.T) {
	g := newGate(canopen.StateStopped)
	ev := newEvents[StateChange]()
	s, m := startGated(t, g, ev)
	if err := m.Send(context.Background(), 0, canopen.NMTStop); err != nil {
		t.Fatal(err)
	}
	<-g.entered
	closed := make(chan struct{})
	go func() { _ = s.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close waits for the transition handler")
	}
	close(g.release)
	if n := s.Stats().HandlerTimeouts; n != 1 {
		t.Errorf("%d handlers abandoned, want 1", n)
	}
	if s.State() != canopen.StateStopped {
		t.Fatalf("state %v after the transition", s.State())
	}
	if err := s.SetState(canopen.StateOperational); err == nil || s.State() != canopen.StateStopped {
		t.Fatalf("SetState after Close: %v, state %v", err, s.State())
	}
}
