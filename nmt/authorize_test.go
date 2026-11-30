// SPDX-License-Identifier: MIT

package nmt

import (
	"context"
	"errors"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/internal/testbus"
)

var allCommands = []canopen.NMTCommand{
	canopen.NMTStart,
	canopen.NMTStop,
	canopen.NMTEnterPreOperational,
	canopen.NMTResetNode,
	canopen.NMTResetCommunication,
}

// authSlave starts a slave of node 5 with opts and returns it, the
// master's bus, a subscription on that bus, and the count of resets.
func authSlave(t *testing.T, opts ...Option) (*Slave, *canbus.Bus, *canbus.Subscription, *atomic.Int32) {
	t.Helper()
	a, b := testbus.Pair(t)
	var resets atomic.Int32
	opts = append([]Option{WithDictionary(newDict(t, 5)), WithResetHandler(func(ResetKind) { resets.Add(1) })}, opts...)
	s, err := NewSlave(a, 5, opts...)
	if err != nil {
		t.Fatal(err)
	}
	sub := subscribe(t, b)
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	recv(t, sub, isBootUp(5))
	return s, b, sub, &resets
}

func TestAuthorizeRefusesEveryCommand(t *testing.T) {
	var asked atomic.Int32
	cmds := newEvents[CommandEvent]()
	states := newEvents[StateChange]()
	s, b, sub, resets := authSlave(t,
		WithAuthorizer(func(context.Context, CommandRequest) error { asked.Add(1); return errors.New("no") }),
		WithCommandHandler(cmds.add), WithStateHandler(states.add))
	states.wait(t, time.Second, func(c StateChange) bool { return c.To == canopen.StatePreOperational })
	m := NewMaster(b)
	n := 0
	for _, node := range []canopen.NodeID{5, 0} {
		for _, cmd := range allCommands {
			if err := m.Send(ctxT(t), node, cmd); err != nil {
				t.Fatal(err)
			}
			n++
			ev := cmds.wait(t, time.Second, func(CommandEvent) bool { return true })
			if !ev.Refused || ev.Err == nil || ev.Command != cmd || ev.Node != node || ev.ID == 0 {
				t.Fatalf("%v to %d: event %+v", cmd, node, ev)
			}
		}
	}
	// A command for another node is not asked about.
	if err := m.Send(ctxT(t), 6, canopen.NMTStart); err != nil {
		t.Fatal(err)
	}
	eventually(t, time.Second, func() bool { return s.Stats().Ignored == 1 })
	states.none(t, 50*time.Millisecond, func(StateChange) bool { return true })
	if s.State() != canopen.StatePreOperational || resets.Load() != 0 {
		t.Fatalf("state %v, resets %d", s.State(), resets.Load())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	for {
		f, err := sub.Receive(ctx)
		if err != nil {
			break
		}
		if isBootUp(5)(&f) {
			t.Fatal("boot-up after a refused reset")
		}
	}
	st := s.Stats()
	if int(asked.Load()) != n || st.Refused != uint64(n) || st.Commands != uint64(n) {
		t.Fatalf("asked %d, stats %+v, want %d", asked.Load(), st, n)
	}
}

func TestAuthorizeAllows(t *testing.T) {
	reqs := make(chan CommandRequest, 4)
	cmds := newEvents[CommandEvent]()
	s, b, _, _ := authSlave(t,
		WithAuthorizer(func(_ context.Context, r CommandRequest) error { reqs <- r; return nil }),
		WithCommandHandler(cmds.add))
	if err := NewMaster(b).Send(ctxT(t), 0, canopen.NMTStart); err != nil {
		t.Fatal(err)
	}
	r := <-reqs
	ev := cmds.wait(t, time.Second, func(CommandEvent) bool { return true })
	if ev.Refused || ev.Err != nil || ev.CommandRequest != r || r.Command != canopen.NMTStart || r.Node != 0 {
		t.Fatalf("request %+v, event %+v", r, ev)
	}
	eventually(t, time.Second, func() bool { return s.State() == canopen.StateOperational })
	if s.Stats().Refused != 0 {
		t.Fatal(s.Stats())
	}
}

func TestCommandHandlerWithoutAuthorizer(t *testing.T) {
	cmds := newEvents[CommandEvent]()
	s, b, _, _ := authSlave(t, WithCommandHandler(cmds.add))
	if err := NewMaster(b).Send(ctxT(t), 5, canopen.NMTStop); err != nil {
		t.Fatal(err)
	}
	ev := cmds.wait(t, time.Second, func(CommandEvent) bool { return true })
	if ev.Refused || ev.Command != canopen.NMTStop {
		t.Fatal(ev)
	}
	eventually(t, time.Second, func() bool { return s.State() == canopen.StateStopped })
}

func TestAuthorizerFailures(t *testing.T) {
	for _, tc := range []struct {
		name   string
		decide func(context.Context) error
	}{
		{"panic", func(context.Context) error { panic("boom") }},
		{"goexit", func(context.Context) error { runtime.Goexit(); return nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			cmds := newEvents[CommandEvent]()
			s, b, _, _ := authSlave(t, WithCommandHandler(cmds.add), WithAuthorizer(func(ctx context.Context, r CommandRequest) error {
				if calls.Add(1) == 1 {
					return tc.decide(ctx)
				}
				return nil
			}))
			m := NewMaster(b)
			if err := m.Send(ctxT(t), 5, canopen.NMTStop); err != nil {
				t.Fatal(err)
			}
			ev := cmds.wait(t, time.Second, func(CommandEvent) bool { return true })
			if !ev.Refused || !errors.Is(ev.Err, canopen.ErrDecisionFailed) {
				t.Fatal(ev)
			}
			// The slave goes on: the next command is decided and executed.
			if err := m.Send(ctxT(t), 5, canopen.NMTStart); err != nil {
				t.Fatal(err)
			}
			eventually(t, time.Second, func() bool { return s.State() == canopen.StateOperational })
		})
	}
}

func TestAuthorizerLateAfterClose(t *testing.T) {
	entered := make(chan struct{})
	cmds := newEvents[CommandEvent]()
	s, b, _, _ := authSlave(t, WithCommandHandler(cmds.add), WithAuthorizer(func(ctx context.Context, _ CommandRequest) error {
		close(entered)
		<-ctx.Done()
		return nil // allows, after the context ended
	}))
	if err := NewMaster(b).Send(ctxT(t), 5, canopen.NMTStart); err != nil {
		t.Fatal(err)
	}
	<-entered
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	ev := cmds.wait(t, time.Second, func(CommandEvent) bool { return true })
	if !ev.Refused || !errors.Is(ev.Err, canopen.ErrLateDecision) {
		t.Fatal(ev)
	}
	if s.State() == canopen.StateOperational {
		t.Fatal("late allow executed")
	}
}

func TestAuthorizerClosesSlave(t *testing.T) {
	var s *Slave
	done := make(chan error, 1)
	s, b, _, _ := authSlave(t, WithAuthorizer(func(context.Context, CommandRequest) error {
		done <- s.Close()
		return nil
	}))
	if err := NewMaster(b).Send(ctxT(t), 5, canopen.NMTStart); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close from the authorizer did not return")
	}
}

func TestCommandHandlerFailureChangesNothing(t *testing.T) {
	for _, fail := range []func(){func() { panic("boom") }, runtime.Goexit} {
		s, b, _, _ := authSlave(t, WithCommandHandler(func(CommandEvent) { fail() }))
		if err := NewMaster(b).Send(ctxT(t), 5, canopen.NMTStart); err != nil {
			t.Fatal(err)
		}
		eventually(t, time.Second, func() bool { return s.State() == canopen.StateOperational })
	}
}

// A state handler that calls runtime.Goexit does not stop the slave.
func TestStateHandlerGoexitKeepsSlave(t *testing.T) {
	var calls atomic.Int32
	s, b, _, _ := authSlave(t, WithStateHandler(func(StateChange) {
		if calls.Add(1) == 2 {
			runtime.Goexit()
		}
	}))
	m := NewMaster(b)
	if err := m.Send(ctxT(t), 5, canopen.NMTStart); err != nil {
		t.Fatal(err)
	}
	eventually(t, time.Second, func() bool { return s.State() == canopen.StateOperational })
	if err := m.Send(ctxT(t), 5, canopen.NMTStop); err != nil {
		t.Fatal(err)
	}
	eventually(t, time.Second, func() bool { return s.State() == canopen.StateStopped })
}

func TestSlaveOnlyOptions(t *testing.T) {
	a, _ := testbus.Pair(t)
	for _, opt := range []Option{
		WithAuthorizer(func(context.Context, CommandRequest) error { return nil }),
		WithCommandHandler(func(CommandEvent) {}),
	} {
		if _, err := NewHeartbeatProducer(a, 5, preOp, opt); !errors.Is(err, errSlaveOnly) {
			t.Fatalf("producer: %v", err)
		}
		if _, err := NewHeartbeatConsumer(a, opt); !errors.Is(err, errSlaveOnly) {
			t.Fatalf("consumer: %v", err)
		}
		if _, err := NewGuardResponder(a, 5, preOp, opt); !errors.Is(err, errSlaveOnly) {
			t.Fatalf("responder: %v", err)
		}
		// Master and GuardMaster execute no command and ignore it.
		_ = NewMaster(a, opt)
		_ = NewGuardMaster(a, opt).Close()
	}
}
