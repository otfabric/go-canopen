// SPDX-License-Identifier: MIT

package callback

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-canopen"
)

// TestFate: Revoke abandons a call that runs, at once for the changes it
// makes, also when the call returns before its caller looks; a call after
// Revoke is refused, and one that returned first is not affected.
func TestFate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, f := NewFate(context.Background())
		entered, hold := make(chan struct{}), make(chan struct{})
		var committed, ended atomic.Bool
		res := make(chan Result, 1)
		go func() {
			_, r := f.Call(ctx, "cb", Func(func() {
				close(entered)
				<-hold
				if BeginCommit() {
					committed.Store(true)
					EndCommit()
				}
			}), func() { ended.Store(true) })
			res <- r
		}()
		<-entered
		f.Revoke()
		if r := <-res; r != Abandoned || !f.Revoked() {
			t.Errorf("revoked call: %v", r)
		}
		close(hold)
		synctest.Wait()
		if committed.Load() || !ended.Load() {
			t.Errorf("committed %v, ended %v: want a refused change and the end reported", committed.Load(), ended.Load())
		}
		if _, r := f.Call(ctx, "cb", Func(func() { t.Error("called") }), nil); r != Refused {
			t.Errorf("call after Revoke: %v, want Refused", r)
		}

		// Revoked while it runs, and returned at once.
		_, f = NewFate(context.Background())
		if _, r := f.Call(context.Background(), "cb", Func(f.Revoke), nil); r != Abandoned {
			t.Errorf("call revoked before it returned: %v, want Abandoned", r)
		}
		ctx, f = NewFate(context.Background())
		if _, r := f.Call(ctx, "cb", Func(func() {}), nil); r != Returned {
			t.Errorf("call: %v, want Returned", r)
		}
		f.Release()
		f.Revoke()
	})
}

// TestSlotMax: a slot runs Max calls, abandoned ones included, refuses the
// next, and is free again when one returns.
func TestSlotMax(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := Slot{Max: 2}
		log := slog.New(slog.DiscardHandler)
		hold := make(chan struct{})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		block := func(context.Context) error { <-hold; return nil }
		if v := s.Decide(ctx, log, "a", block); v.Result != Abandoned || !errors.Is(v.Err, canopen.ErrLateDecision) || v.App {
			t.Errorf("first decision %+v", v)
		}
		if _, r := s.Call(ctx, 0, "b", Func(func() { <-hold })); r != Abandoned {
			t.Errorf("second call %v", r)
		}
		if v := s.Decide(context.Background(), log, "a", block); v.Result != Refused || !errors.Is(v.Err, canopen.ErrBusy) || v.App {
			t.Errorf("decision in a full slot %+v", v)
		}
		if s.Abandoned() != 2 || s.Refused() != 1 {
			t.Errorf("abandoned %d, refused %d", s.Abandoned(), s.Refused())
		}
		close(hold)
		synctest.Wait()
		no := errors.New("no")
		if v := s.Decide(context.Background(), log, "a", func(context.Context) error { return no }); v.Err != no || !v.App {
			t.Errorf("decision after the calls returned %+v", v)
		}
	})
}

// TestRevokedCallReportedOnce: a call revoked while it runs is Abandoned
// also when it ended before the waiter saw its context end: ended ran, and
// a result besides would release its place twice.
func TestRevokedCallReportedOnce(t *testing.T) {
	hook := func(string) { time.Sleep(20 * time.Millisecond) } // the waiter sees the context first
	testHookEnded.Store(&hook)
	defer testHookEnded.Store(nil)
	ctx, f := NewFate(context.Background())
	var ended atomic.Int32
	_, r := f.Call(ctx, "cb", Func(f.Revoke), func() { ended.Add(1) })
	if r != Abandoned || ended.Load() != 1 {
		t.Errorf("result %v, ended ran %d times, want Abandoned and once", r, ended.Load())
	}
}

// TestInlineRevoked: an access on the server's own goroutine changes
// nothing once its transfer was revoked or its term ended, and the
// goroutine is free again afterwards.
func TestInlineRevoked(t *testing.T) {
	commit := func() bool {
		ok := BeginCommit()
		if ok {
			EndCommit()
		}
		return ok
	}
	_, f := NewFate(context.Background())
	if _, r := f.Inline("a", Func(func() {
		f.Revoke()
		if commit() {
			t.Error("a revoked access changed the dictionary")
		}
	})); r != Returned {
		t.Errorf("Inline: %v", r)
	}
	if _, r := f.Inline("a", Func(func() { t.Error("called") })); r != Refused {
		t.Errorf("Inline after Revoke: %v, want Refused", r)
	}
	var term Term
	gen := term.Gen()
	if _, r := term.Inline(gen, "a", Func(func() {
		if !commit() {
			t.Error("an access of the current term was refused")
		}
		term.End()
		if commit() {
			t.Error("an access changed the dictionary after its term")
		}
	})); r != Returned {
		t.Errorf("Term.Inline: %v", r)
	}
	if !commit() {
		t.Error("the goroutine counts as abandoned after the access")
	}
	if _, r := term.Inline(gen, "a", Func(func() { t.Error("called") })); r != Refused {
		t.Errorf("Term.Inline of an earlier term: %v, want Refused", r)
	}
	var s Slot
	if _, r := term.Call(context.Background(), gen, &s, "a", Func(func() { t.Error("called") })); r != Abandoned {
		t.Errorf("Term.Call of an earlier term: %v, want Abandoned", r)
	}
	if fail, r := term.Inline(term.Gen(), "a", Func(func() { panic("x") })); r != Returned || fail == nil {
		t.Errorf("Term.Inline of a panic: %v, %v", fail, r)
	}
}
