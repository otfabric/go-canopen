// SPDX-License-Identifier: MIT

package sdo

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/internal/testbus"
	"github.com/otfabric/go-canopen/od"
)

// TestAbandonedDecisionsBounded (C1, C6): decisions that do not return
// cost at most four goroutines, however many transfers a client starts,
// and the server decides again once they returned.
func TestAbandonedDecisionsBounded(t *testing.T) {
	hold := make(chan struct{})
	var running, most atomic.Int64
	var free atomic.Bool
	c, _, d := setup(t, []ServerOption{WithTimeout(20 * time.Millisecond), WithAuthorizer(func(context.Context, Request) error {
		if free.Load() {
			return nil
		}
		most.Store(max(most.Load(), running.Add(1)))
		defer running.Add(-1)
		<-hold
		return nil
	})})
	ctx := ctxT(t)
	for range 30 {
		if err := c.WriteUint8(ctx, idxU8, 0, 9); err == nil {
			t.Fatal("a download without a decision succeeded")
		}
	}
	if n := most.Load(); n > 4 {
		t.Errorf("%d decisions ran at once, want at most 4", n)
	}
	free.Store(true)
	close(hold)
	eventually(t, func() bool { return running.Load() == 0 })
	eventually(t, func() bool { return c.WriteUint8(ctx, idxU8, 0, 5) == nil })
	if v, _ := d.GetUint(idxU8, 0); v != 5 {
		t.Errorf("value %d, want 5", v)
	}
}

// TestBlockedEventHandlerDelaysNothing (C1): an event handler that does
// not return changes no transfer.
func TestBlockedEventHandlerDelaysNothing(t *testing.T) {
	hold := make(chan struct{})
	c, _, d := setup(t, []ServerOption{
		WithAuthorizer(func(context.Context, Request) error { return nil }),
		WithEvents(func(Event) { <-hold }),
	}, WithTimeout(500*time.Millisecond))
	defer close(hold)
	ctx := ctxT(t)
	for i := range 3 {
		if err := c.WriteUint8(ctx, idxU8, 0, uint8(i+1)); err != nil {
			t.Fatalf("download %d while the event handler blocks: %v", i, err)
		}
	}
	if v, _ := d.GetUint(idxU8, 0); v != 3 {
		t.Errorf("value %d, want 3", v)
	}
}

// TestDecisionAfterDisable: a decision that allows once the server was
// disabled writes nothing.
func TestDecisionAfterDisable(t *testing.T) {
	entered, hold := make(chan struct{}), make(chan struct{})
	c, s, d := setup(t, []ServerOption{WithAuthorizer(func(context.Context, Request) error {
		close(entered)
		<-hold
		return nil
	})})
	before, _ := d.GetUint(idxU8, 0)
	done := make(chan error, 1)
	go func() { done <- c.WriteUint8(ctxT(t), idxU8, 0, 0x5A) }()
	<-entered
	s.SetEnabled(false)
	close(hold)
	if err := <-done; err == nil {
		t.Error("the download of a disabled server succeeded")
	}
	if v, _ := d.GetUint(idxU8, 0); v != before {
		t.Errorf("value 0x%X written after the server was disabled", v)
	}
}

// heldError blocks when its chain is inspected.
type heldError struct{ hold chan struct{} }

func (heldError) Error() string { return "held" }
func (e heldError) Unwrap() error {
	<-e.hold
	return canopen.AbortReadOnly
}

// TestErrorInspectedInCall (C1, C2): the chain of an error the
// application returned is inspected within the bounded call: one that
// blocks does not hold the server or its Close.
func TestErrorInspectedInCall(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts func(error) []ServerOption
		hook bool
	}{
		{"authorizer", func(err error) []ServerOption {
			return []ServerOption{WithAuthorizer(func(context.Context, Request) error { return err })}
		}, false},
		{"hook", func(error) []ServerOption { return nil }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := heldError{make(chan struct{})}
			c, s, d := setup(t, tc.opts(e), WithTimeout(100*time.Millisecond))
			if tc.hook {
				d.OnWrite(idxU8, 0, func(*od.Variable, []byte) error { return e })
			}
			if err := c.WriteUint8(ctxT(t), idxU8, 0, 1); err == nil {
				t.Error("a refused download succeeded")
			}
			done := make(chan struct{})
			go func() { _ = s.Close(); close(done) }()
			select {
			case <-done:
				close(e.hold)
			case <-time.After(3 * time.Second):
				close(e.hold)
				<-done
				t.Error("Close waits for the application's error")
			}
		})
	}
}

// TestEventLoss (C6): a flood of events a handler does not take keeps the
// newest 256, counts the others apart and reports the gap; Close waits at
// most one second and counts what is left.
func TestEventLoss(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hold := make(chan struct{})
		got := make(chan Event, 600)
		c, s, _ := setup(t, []ServerOption{WithEvents(func(ev Event) { <-hold; got <- ev })})
		if err := c.WriteUint8(ctxT(t), idxU8, 0, 1); err != nil {
			t.Fatal(err)
		}
		synctest.Wait() // the handler holds the first event
		const flood = eventQueue + 40
		for range flood {
			if err := c.WriteUint8(ctxT(t), idxU8, 0, 1); err != nil {
				t.Fatal(err)
			}
		}
		synctest.Wait()
		if n := s.Stats().EventsDropped; n != flood-eventQueue {
			t.Errorf("%d events dropped, want %d", n, flood-eventQueue)
		}
		hold <- struct{}{}
		hold <- struct{}{}
		synctest.Wait()
		if first, second := <-got, <-got; first.LostBefore != 0 || second.LostBefore != flood-eventQueue {
			t.Errorf("LostBefore %d, %d, want 0, %d", first.LostBefore, second.LostBefore, flood-eventQueue)
		}
		start := time.Now()
		_ = s.Close()
		if d := time.Since(start); d > time.Second {
			t.Errorf("Close took %v", d)
		}
		// Two taken, one abandoned in the handler.
		if st := s.Stats(); st.HandlerAbandoned != 1 || st.EventsDropped != flood+1-3 {
			t.Errorf("abandoned %d, dropped %d", st.HandlerAbandoned, st.EventsDropped)
		}
		close(hold)
	})
}

// TestServerBusy: the transfers refused while four decisions still run
// are answered with AbortLocalControl, reported and counted.
func TestServerBusy(t *testing.T) {
	hold := make(chan struct{})
	busy := make(chan Event, 16)
	c, s, _ := setup(t, []ServerOption{
		WithTimeout(20 * time.Millisecond),
		WithAuthorizer(func(context.Context, Request) error { <-hold; return nil }),
		WithEvents(func(ev Event) {
			if ev.Kind == EventDecided && errors.Is(ev.Err, canopen.ErrBusy) {
				busy <- ev
			}
		}),
	})
	defer close(hold)
	for range 4 {
		wantAbort(t, c.WriteUint8(ctxT(t), idxU8, 0, 1), canopen.AbortTimeout, true)
	}
	for range 3 {
		wantAbort(t, c.WriteUint8(ctxT(t), idxU8, 0, 1), canopen.AbortLocalControl, true)
	}
	if ev := <-busy; ev.Code != canopen.AbortLocalControl {
		t.Errorf("event %+v", ev)
	}
	if st := s.Stats(); st.HandlerAbandoned != 4 || st.Busy != 3 {
		t.Errorf("abandoned %d, busy %d, want 4 and 3", st.HandlerAbandoned, st.Busy)
	}
}

// TestDisableEndsTransfer: a transfer open when the server is disabled has
// ended: neither its next message nor a hook or decision that still runs
// writes, also when the server was enabled again meanwhile, and nothing is
// sent for it.
func TestDisableEndsTransfer(t *testing.T) {
	toggle := func(s *Server) { s.SetEnabled(false); s.SetEnabled(true) }
	for _, stage := range []string{"decision", "hook"} {
		t.Run(stage, func(t *testing.T) {
			entered, hold := make(chan struct{}), make(chan struct{})
			block := func() { close(entered); <-hold }
			var opts []ServerOption
			if stage == "decision" {
				opts = append(opts, WithAuthorizer(func(context.Context, Request) error { block(); return nil }))
			}
			c, s, d := setup(t, opts, WithTimeout(300*time.Millisecond))
			if stage == "hook" {
				d.OnWrite(idxU8, 0, func(*od.Variable, []byte) error { block(); return nil })
			}
			before, _ := d.GetUint(idxU8, 0)
			done := make(chan error, 1)
			go func() { done <- c.WriteUint8(ctxT(t), idxU8, 0, 0x5A) }()
			<-entered
			toggle(s)
			close(hold)
			if err := <-done; !errors.Is(err, canopen.ErrTimeout) {
				t.Errorf("download: %v, want no answer", err)
			}
			if v, _ := d.GetUint(idxU8, 0); v != before || s.Stats().Downloads != 0 {
				t.Errorf("value 0x%X written after the server was disabled", v)
			}
		})
	}
	t.Run("segment", func(t *testing.T) {
		a, b := testbus.Pair(t)
		d := testDict(t)
		s, err := NewServer(a, d, WithCOBIDs(0x605, 0x585))
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Start(); err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		sub, err := b.Subscribe()
		if err != nil {
			t.Fatal(err)
		}
		before, _ := d.GetUint(idxU8, 0)
		send := func(data ...byte) frame {
			t.Helper()
			var f frame
			copy(f[:], data)
			cf := canFrame(0x605, f)
			if err := b.Send(ctxT(t), &cf); err != nil {
				t.Fatal(err)
			}
			for {
				got, err := sub.Receive(ctxT(t))
				if err != nil {
					t.Fatal(err)
				}
				if r, ok := payload(&got); ok && got.ID == 0x585 {
					return r
				}
			}
		}
		send(ccsInitiateDownload<<5|1, byte(idxU8&0xFF), byte(idxU8>>8), 0, 1) // segmented, 1 byte
		toggle(s)
		if r := send(6<<1|1, 0x5A); r[0] != abortByte { // the last segment
			t.Errorf("answer % X, want an abort", r)
		}
		if v, _ := d.GetUint(idxU8, 0); v != before {
			t.Errorf("value 0x%X written after the server was disabled", v)
		}
	})
}

// TestPollingKeepsRefusals (OBS-R03): the events of ordinary uploads
// displace no refusal and are counted apart.
func TestPollingKeepsRefusals(t *testing.T) {
	hold := make(chan struct{})
	got := make(chan Event, 4*eventQueue)
	c, s, _ := setup(t, []ServerOption{WithAuthorizer(func(_ context.Context, r Request) error {
		if r.Op == OpDownload {
			return canopen.AbortReadOnly
		}
		return nil
	}), WithEvents(func(ev Event) { <-hold; got <- ev })})
	ctx := ctxT(t)
	wantAbort(t, c.WriteUint8(ctx, idxU8, 0, 1), canopen.AbortReadOnly, true)
	for range eventQueue + 50 {
		if _, err := c.Upload(ctx, idxU8, 0); err != nil {
			t.Fatal(err)
		}
	}
	if st := s.Stats(); st.EventsDropped != 0 || st.UploadEventsDropped == 0 {
		t.Errorf("events dropped %d, of uploads %d", st.EventsDropped, st.UploadEventsDropped)
	}
	close(hold)
	first, second := <-got, <-got
	if first.Kind != EventDecided || first.Code != canopen.AbortReadOnly || second.Kind != EventAbortSent {
		t.Errorf("first events %+v, %+v, want the refusal", first, second)
	}
}
