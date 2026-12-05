// SPDX-License-Identifier: MIT

package callback

import (
	"context"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"
)

// TestCallCtx: a bounded call returns the callback's result, or is
// abandoned when its context ends or its bound passes; an abandoned call
// is marked (IsAbandoned) on its goroutine and ended runs when it
// returns.
func TestCallCtx(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		if fail, r := CallCtx(context.Background(), 0, "cb", Func(func() {}), nil); fail != nil || r != Returned {
			t.Errorf("returning call: %v %v", fail, r)
		}
		if fail, r := CallCtx(context.Background(), 0, "cb", Func(func() { panic("x") }), nil); fail == nil || r != Returned {
			t.Errorf("panicking call: %v %v", fail, r)
		}

		release := make(chan struct{})
		marked := make(chan bool, 1)
		ended := make(chan struct{})
		ctx, cancel := context.WithCancel(context.Background())
		go func() { time.Sleep(time.Second); cancel() }()
		_, r := CallCtx(ctx, 0, "cb", Func(func() {
			<-release
			marked <- IsAbandoned()
		}), func() { close(ended) })
		if r != Abandoned {
			t.Fatalf("call blocked past its context: %v, want Abandoned", r)
		}
		close(release)
		if !<-marked {
			t.Error("IsAbandoned false on the abandoned call's goroutine")
		}
		<-ended
		if IsAbandoned() {
			t.Error("IsAbandoned true outside an abandoned call")
		}

		hold := make(chan struct{})
		if _, r := CallCtx(context.Background(), time.Second, "cb", Func(func() { <-hold }), nil); r != Abandoned {
			t.Errorf("call blocked past its bound: %v, want Abandoned", r)
		}
		close(hold)
		synctest.Wait()
	})
}

// TestCallEndsAtContextEnd: a call that ends while its context ends is
// not abandoned: its result is returned.
func TestCallEndsAtContextEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		hook := func(name string) {
			if name != "cb-end" {
				return // a call of another test
			}
			cancel()
			synctest.Wait() // the caller sees the context end first
		}
		testHookEnded.Store(&hook)
		defer testHookEnded.Store(nil)
		if fail, r := CallCtx(ctx, 0, "cb-end", Func(func() {}), nil); fail != nil || r != Returned {
			t.Errorf("CallCtx: %v %v, want Returned", fail, r)
		}
		ctx2, cancel2 := context.WithCancel(context.Background())
		defer cancel2()
		hook2 := func(name string) {
			if name != "cb-end" {
				return
			}
			cancel2()
			synctest.Wait()
		}
		testHookEnded.Store(&hook2)
		var g Guard
		if fail, r := g.CallCtx(ctx2, "cb-end", Func(func() {})); fail != nil || r != Returned {
			t.Errorf("Guard.CallCtx: %v %v, want Returned", fail, r)
		}
	})
}

// TestGuardCallCtx: without a context that can end, the guarded call
// waits; with one, it is abandoned at its end, and the next call takes a
// new channel.
func TestGuardCallCtx(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var g Guard
		if fail, r := g.CallCtx(context.Background(), "cb", Func(func() {})); fail != nil || r != Returned {
			t.Errorf("call without a context end: %v %v", fail, r)
		}
		ctx, cancel := context.WithCancel(context.Background())
		hold := make(chan struct{})
		go func() { time.Sleep(time.Second); cancel() }()
		if _, r := g.CallCtx(ctx, "cb", Func(func() { <-hold })); r != Abandoned {
			t.Errorf("blocked call: %v, want Abandoned", r)
		}
		ctx2, cancel2 := context.WithCancel(context.Background())
		defer cancel2()
		if fail, r := g.CallCtx(ctx2, "cb", Func(func() {})); fail != nil || r != Returned {
			t.Errorf("call after an abandoned one: %v %v", fail, r)
		}
		close(hold)
		synctest.Wait()
	})
}

// TestSlot: a slot refuses a call while one it abandoned still runs, and
// counts both.
func TestSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var s Slot
		hold := make(chan struct{})
		if _, r := s.Call(context.Background(), time.Millisecond, "cb", Func(func() { <-hold })); r != Abandoned {
			t.Fatalf("blocked call: %v, want Abandoned", r)
		}
		if _, r := s.Call(context.Background(), time.Millisecond, "cb", Func(func() {})); r != Refused {
			t.Errorf("call while the abandoned one runs: %v, want Refused", r)
		}
		if s.Abandoned() != 1 || s.Refused() != 1 {
			t.Errorf("abandoned %d, refused %d, want 1 and 1", s.Abandoned(), s.Refused())
		}
		close(hold)
		synctest.Wait()
		if fail, r := s.Call(context.Background(), time.Millisecond, "cb", Func(func() {})); fail != nil || r != Returned {
			t.Errorf("call after the abandoned one returned: %v %v", fail, r)
		}
	})
}

// TestLoggerEdges: WithAttrs and WithGroup without effect return the
// handler itself; SettleLogs reports false while a record waits for a
// handler that does not take it.
func TestLoggerEdges(t *testing.T) {
	h := newGated(slog.LevelDebug)
	h.gate = make(chan struct{})
	l := Logger(slog.New(h))
	g := l.Handler()
	if g.WithAttrs(nil) != g || g.WithGroup("") != g {
		t.Error("WithAttrs(nil) or WithGroup(\"\") made a new handler")
	}
	l.Info("held")
	if SettleLogs(10 * time.Millisecond) {
		t.Error("SettleLogs true while the handler holds a record")
	}
	close(h.gate)
	settle(t)
}
