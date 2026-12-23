// SPDX-License-Identifier: MIT

package nmt

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/internal/testbus"
)

// heldValue is a panic value whose String blocks until it is closed.
type heldValue chan struct{}

func (v heldValue) String() string { <-v; return "held" }

// TestPanicValueBounded (C1, C2): an Authorizer that panics with a value
// whose String blocks holds neither the next command nor Close.
func TestPanicValueBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := testbus.Ports(t, 2)
		hold := make(heldValue)
		s, err := NewSlave(p[0], 5, WithHandlerTimeout(100*time.Millisecond), WithAuthorizer(func(context.Context, CommandRequest) error { panic(hold) }))
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Start(); err != nil {
			t.Fatal(err)
		}
		m := NewMaster(p[1])
		for range 2 {
			if err := m.Send(context.Background(), 5, canopen.NMTStart); err != nil {
				t.Fatal(err)
			}
		}
		time.Sleep(time.Second)
		if st := s.Stats(); st.Refused != 2 || s.State() != canopen.StatePreOperational {
			t.Errorf("refused %d, state %v, want both commands refused", st.Refused, s.State())
		}
		closed := make(chan struct{})
		go func() { _ = s.Close(); close(closed) }()
		time.Sleep(10 * time.Second)
		select {
		case <-closed:
		default:
			t.Error("Close waits for the String of the panic's value")
		}
		close(hold)
		<-closed
	})
}

// TestCommandEventsCountedApart: the losses of the state handler and of
// the command handler have a counter each.
func TestCommandEventsCountedApart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := testbus.Ports(t, 2)
		hold := make(chan struct{})
		s, err := NewSlave(p[0], 5, WithEventQueue(2), WithStateHandler(func(StateChange) { <-hold }), WithCommandHandler(func(CommandEvent) { <-hold }))
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Start(); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		for range 5 {
			_ = s.SetState(canopen.StateOperational)
			_ = s.SetState(canopen.StatePreOperational)
		}
		if st := s.Stats(); st.EventsDropped != 8 || st.CommandEventsDropped != 0 {
			t.Errorf("state losses: %d, %d, want 8, 0", st.EventsDropped, st.CommandEventsDropped)
		}
		m := NewMaster(p[1])
		for range 7 {
			if err := m.Send(context.Background(), 5, canopen.NMTEnterPreOperational); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
		}
		if st := s.Stats(); st.EventsDropped != 8 || st.CommandEventsDropped != 4 {
			t.Errorf("command losses: %d, %d, want 8, 4", st.EventsDropped, st.CommandEventsDropped)
		}
		close(hold)
		_ = s.Close()
	})
}
