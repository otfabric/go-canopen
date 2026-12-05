// SPDX-License-Identifier: MIT

package nmt

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/internal/testbus"
)

// holdGate blocks the first call made after it is armed until released.
type holdGate struct {
	armed   atomic.Bool
	entered chan struct{}
	release chan struct{}
}

func newHoldGate() *holdGate {
	return &holdGate{entered: make(chan struct{}), release: make(chan struct{})}
}

func (g *holdGate) block() {
	if g.armed.CompareAndSwap(true, false) {
		close(g.entered)
		<-g.release
	}
}

// TestHeartbeatSupervisionWhileHandlerBlocks (C1): the heartbeat handler
// blocks on node 2's event; node 3 stops sending and its timeout (100 ms)
// is still detected.
func TestHeartbeatSupervisionWhileHandlerBlocks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := testbus.Pair(t)
		g := newHoldGate()
		c, err := NewHeartbeatConsumer(a, WithHeartbeatHandler(func(e HeartbeatEvent) {
			if e.Node == 2 {
				g.block()
			}
		}))
		if err != nil {
			t.Fatal(err)
		}
		_ = c.Monitor(2, 100*time.Millisecond)
		_ = c.Monitor(3, 100*time.Millisecond)
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		send(t, b, ErrorControlFrame(3, canopen.StatePreOperational, false))
		synctest.Wait()
		g.armed.Store(true)
		send(t, b, ErrorControlFrame(2, canopen.StatePreOperational, false))
		<-g.entered
		time.Sleep(time.Second)
		synctest.Wait()
		if got := c.State(3); got != canopen.StateUnknown || c.Stats().Timeouts == 0 {
			t.Errorf("node 3 silent for 1 s (timeout 100 ms) while the handler blocked on node 2: state %s, want lost (unknown); timeouts %d",
				got, c.Stats().Timeouts)
		}
		close(g.release)
		synctest.Wait()
		_ = c.Close()
	})
}

// holdLogHandler is a slog handler that is enabled for every level and
// blocks the first record whose message contains match once armed.
type holdLogHandler struct {
	match string
	g     *holdGate
}

func (h holdLogHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h holdLogHandler) Handle(_ context.Context, r slog.Record) error {
	if strings.Contains(r.Message, h.match) {
		h.g.block()
	}
	return nil
}
func (h holdLogHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h holdLogHandler) WithGroup(string) slog.Handler      { return h }

// TestHeartbeatSupervisionWhileLogBlocks (C1): a log handler that blocks
// on the record of a heartbeat event does not delay the supervision.
func TestHeartbeatSupervisionWhileLogBlocks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := testbus.Pair(t)
		g := newHoldGate()
		c, err := NewHeartbeatConsumer(a, WithLogger(slog.New(holdLogHandler{match: "heartbeat event", g: g})))
		if err != nil {
			t.Fatal(err)
		}
		_ = c.Monitor(2, 100*time.Millisecond)
		_ = c.Monitor(3, 100*time.Millisecond)
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		send(t, b, ErrorControlFrame(3, canopen.StatePreOperational, false))
		synctest.Wait()
		g.armed.Store(true)
		send(t, b, ErrorControlFrame(2, canopen.StatePreOperational, false))
		<-g.entered
		time.Sleep(time.Second)
		synctest.Wait()
		if got := c.State(3); got != canopen.StateUnknown {
			t.Errorf("node 3 silent for 1 s (timeout 100 ms) while a log record blocked: state %s, want lost", got)
		}
		close(g.release)
		synctest.Wait()
		_ = c.Close()
	})
}

// TestGuardRequestsWhileHandlerBlocks (C1): the guard handler blocks on
// node 2's state change; the guard requests to the guarded nodes go on.
func TestGuardRequestsWhileHandlerBlocks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := testbus.Pair(t)
		reqs := subscribe(t, b)
		g := newHoldGate()
		m := NewGuardMaster(a, WithGuardHandler(func(e GuardEvent) {
			if e.Node == 2 && e.Kind == GuardStateChange {
				g.block()
			}
		}))
		_ = m.Guard(2, 50*time.Millisecond, 3)
		_ = m.Guard(3, 50*time.Millisecond, 3)
		if err := m.Start(); err != nil {
			t.Fatal(err)
		}
		// Answer node 2's first request: its state change blocks the handler.
		g.armed.Store(true)
		for {
			f := recv(t, reqs, nil)
			if f.ID == canopen.FuncHeartbeat+2 {
				resp := ErrorControlFrame(2, canopen.StateOperational, false)
				send(t, b, resp)
				break
			}
		}
		<-g.entered
		synctest.Wait()
		before := m.Stats().Requests
		time.Sleep(500 * time.Millisecond)
		synctest.Wait()
		if got := m.Stats().Requests - before; got == 0 {
			t.Errorf("no guard request sent to any node in 500 ms (guard time 50 ms) while the handler blocked on node 2")
		}
		close(g.release)
		synctest.Wait()
		_ = m.Close()
	})
}

// TestCommandsWhileStateHandlerBlocks (C1, C8): the state handler blocks
// on the start; the NMT stop that follows is executed.
func TestCommandsWhileStateHandlerBlocks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := testbus.Pair(t)
		g := newHoldGate()
		s, err := NewSlave(a, 5, WithStateHandler(func(sc StateChange) {
			if sc.To == canopen.StateOperational {
				g.block()
			}
		}))
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Start(); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		g.armed.Store(true)
		m := NewMaster(b)
		_ = m.Send(context.Background(), 5, canopen.NMTStart)
		<-g.entered
		_ = m.Send(context.Background(), 5, canopen.NMTStop)
		time.Sleep(time.Second)
		synctest.Wait()
		if st := s.State(); st != canopen.StateStopped {
			t.Errorf("state 1 s after an NMT stop while the start's state handler blocks: %s, want stopped", st)
		}
		close(g.release)
		synctest.Wait()
		_ = s.Close()
	})
}

// TestResetHonoursContext (C1): while another reset's handler blocks,
// Reset(ctx) returns when its context ends.
func TestResetHonoursContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, _ := testbus.Pair(t)
		g := newHoldGate()
		s, err := NewSlave(a, 5, WithResetHandler(func(ResetKind) { g.block() }))
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Start(); err != nil {
			t.Fatal(err)
		}
		g.armed.Store(true)
		go func() { _ = s.Reset(context.Background(), ResetCommunication) }()
		<-g.entered
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- s.Reset(ctx, ResetCommunication) }()
		time.Sleep(time.Second)
		synctest.Wait()
		select {
		case err := <-done:
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("Reset = %v, want its context's error", err)
			}
		default:
			t.Errorf("Reset(ctx 100 ms) has not returned after 1 s while another reset's handler blocks")
		}
		close(g.release)
		synctest.Wait()
		_ = s.Close()
	})
}

// TestSlaveCloseWhileHandlerBlocks (C11): Close returns while a state
// handler blocks.
func TestSlaveCloseWhileHandlerBlocks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := testbus.Pair(t)
		g := newHoldGate()
		s, err := NewSlave(a, 5, WithStateHandler(func(sc StateChange) {
			if sc.To == canopen.StateOperational {
				g.block()
			}
		}))
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Start(); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		g.armed.Store(true)
		_ = NewMaster(b).Send(context.Background(), 5, canopen.NMTStart)
		<-g.entered
		done := make(chan struct{})
		go func() { _ = s.Close(); close(done) }()
		time.Sleep(10 * time.Second)
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Errorf("Slave.Close has not returned after 10 s while a state handler blocks")
		}
		close(g.release)
		<-done
	})
}

// TestSetStateFromTransitionHandler (C2): a state change from the
// transition handler fails at once with canopen.ErrBusy. Real time: a
// sync.Mutex wait is not durable in a synctest bubble.
func TestSetStateFromTransitionHandler(t *testing.T) {
	a, _ := testbus.Pair(t)
	var s *Slave
	var arm atomic.Bool
	inner := make(chan error, 1)
	s, err := NewSlave(a, 5, WithTransitionHandler(func(sc StateChange) {
		if arm.CompareAndSwap(true, false) {
			inner <- s.SetState(canopen.StateStopped)
		}
	}))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	arm.Store(true)
	outer := make(chan error, 1)
	go func() { outer <- s.SetState(canopen.StateOperational) }()
	select {
	case err := <-inner:
		if !errors.Is(err, canopen.ErrBusy) {
			t.Errorf("SetState from the transition handler = %v, want ErrBusy", err)
		}
	case <-time.After(time.Second):
		t.Fatal("SetState from the transition handler has not returned after 1 s")
	}
	if err := <-outer; err != nil {
		t.Errorf("SetState = %v", err)
	}
	_ = s.Close()
}

// TestSlaveHandlerTimeouts (C1, C5): a reset handler that does not return
// within the handler timeout is left running and counted, the reset goes
// on, and while it runs the next reset does not call it again (counted).
// An Authorizer that does not decide in time refuses the command with
// ErrLateDecision; while it still runs, the next command is refused at
// once with ErrBusy.
func TestSlaveHandlerTimeouts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := testbus.Pair(t)
		hold := make(chan struct{})
		var events []CommandEvent
		s, err := NewSlave(a, 5, WithHandlerTimeout(10*time.Millisecond),
			WithResetHandler(func(ResetKind) { <-hold }),
			WithAuthorizer(func(ctx context.Context, req CommandRequest) error {
				if req.Command == canopen.NMTStart {
					<-hold
				}
				return nil
			}),
			WithCommandHandler(func(e CommandEvent) { events = append(events, e) }))
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Start(); err != nil {
			t.Fatal(err)
		}
		if err := s.Reset(context.Background(), ResetCommunication); err != nil {
			t.Fatalf("Reset with a blocked reset handler: %v", err)
		}
		if err := s.Reset(context.Background(), ResetCommunication); err != nil {
			t.Fatalf("second Reset: %v", err)
		}
		m := NewMaster(b)
		_ = m.Send(context.Background(), 5, canopen.NMTStart)
		time.Sleep(time.Second)
		_ = m.Send(context.Background(), 5, canopen.NMTStart)
		time.Sleep(time.Second)
		synctest.Wait()
		st := s.Stats()
		if st.HandlerTimeouts != 2 || st.HandlersSkipped != 2 {
			t.Errorf("timeouts %d, skipped %d: want 2 and 2", st.HandlerTimeouts, st.HandlersSkipped)
		}
		if len(events) != 2 || !errors.Is(events[0].Err, canopen.ErrLateDecision) || !errors.Is(events[1].Err, canopen.ErrBusy) {
			t.Errorf("command events %+v: want a late decision, then busy", events)
		}
		if s.State() != canopen.StatePreOperational {
			t.Errorf("state %s after refused starts", s.State())
		}
		close(hold)
		synctest.Wait()
		_ = s.Close()
	})
}

// TestResetFromTransitionHandler (C2): a reset from the transition
// handler fails at once with ErrBusy.
func TestResetFromTransitionHandler(t *testing.T) {
	a, _ := testbus.Pair(t)
	var s *Slave
	inner := make(chan error, 1)
	s, err := NewSlave(a, 5, WithTransitionHandler(func(sc StateChange) {
		if sc.To == canopen.StateOperational {
			inner <- s.Reset(context.Background(), ResetCommunication)
		}
	}))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	if err := s.SetState(canopen.StateOperational); err != nil {
		t.Fatal(err)
	}
	if err := <-inner; !errors.Is(err, canopen.ErrBusy) {
		t.Errorf("Reset from the transition handler = %v, want ErrBusy", err)
	}
	_ = s.Close()
}

// TestAuthorizerAbandonedAtClose (C11): Close abandons an Authorizer
// that is still deciding; the command is refused as closed.
func TestAuthorizerAbandonedAtClose(t *testing.T) {
	a, _ := testbus.Pair(t)
	entered, hold := make(chan struct{}), make(chan struct{})
	defer close(hold)
	s, err := NewSlave(a, 5, WithHandlerTimeout(time.Hour), WithAuthorizer(func(context.Context, CommandRequest) error {
		close(entered)
		<-hold
		return nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.decideBounded(s.cfg.authorize, CommandRequest{Command: canopen.NMTStart, Node: 5}) }()
	<-entered
	_ = s.Close()
	if err := <-done; !errors.Is(err, canopen.ErrLateDecision) || !errors.Is(err, canopen.ErrClosed) {
		t.Errorf("decision at Close: %v, want ErrLateDecision and ErrClosed", err)
	}
}

// TestAuthorizerLateAllow (C7): an Authorizer that allows after its
// context ended refuses with ErrLateDecision.
func TestAuthorizerLateAllow(t *testing.T) {
	a, _ := testbus.Pair(t)
	s, err := NewSlave(a, 5, WithHandlerTimeout(10*time.Millisecond), WithAuthorizer(func(ctx context.Context, _ CommandRequest) error {
		<-ctx.Done()
		return nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.decideBounded(s.cfg.authorize, CommandRequest{Command: canopen.NMTStart, Node: 5}); !errors.Is(err, canopen.ErrLateDecision) {
		t.Errorf("late allow: %v, want ErrLateDecision", err)
	}
}
