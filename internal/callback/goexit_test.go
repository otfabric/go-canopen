// SPDX-License-Identifier: MIT

package callback

import (
	"context"
	"errors"
	"log/slog"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/internal/goid"
)

// TestGoexit: a call that ends its goroutine with runtime.Goexit is
// stopped like one that panics, and the caller goes on.
func TestGoexit(t *testing.T) {
	log, buf := recorded()
	fail := Try("state handler", runtime.Goexit)
	if fail == nil || !fail.Goexit() || !strings.Contains(fail.Error(), "runtime.Goexit") {
		t.Fatalf("Try(Goexit) = %v", fail)
	}
	if p := Try("state handler", func() { panic("x") }); p.Goexit() {
		t.Error("a panic reported as Goexit")
	}
	var none *Failure
	if none.Goexit() {
		t.Error("nil Failure reports Goexit")
	}
	if Do(log, "write hook", runtime.Goexit) {
		t.Error("Do(Goexit) = true")
	}
	if !strings.Contains(buf.String(), "callback=\"write hook\"") || !strings.Contains(buf.String(), "runtime.Goexit") {
		t.Errorf("log = %q", buf.String())
	}
}

type caller struct {
	f     func()
	calls int
}

func (c *caller) Call() { c.calls++; c.f() }

func TestGuard(t *testing.T) {
	log, _ := recorded()
	var g Guard
	ok := &caller{f: func() {}}
	for range 3 {
		if fail := g.Call("hook", ok); fail != nil {
			t.Fatal(fail)
		}
	}
	if !g.Do(log, "hook", ok) || ok.calls != 4 {
		t.Fatalf("calls %d", ok.calls)
	}
	if g.Do(log, "hook", &caller{f: runtime.Goexit}) {
		t.Error("Guard.Do(Goexit) = true")
	}
	if fail := g.Call("hook", &caller{f: func() { panic("x") }}); fail == nil || fail.Goexit() {
		t.Errorf("Guard.Call(panic) = %v", fail)
	}
	// The guard still works after the failures, and concurrently.
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if fail := g.Call("hook", &caller{f: func() {}}); fail != nil {
				t.Error(fail)
			}
		})
	}
	wg.Wait()
	if fail := TryCall("hook", ok); fail != nil {
		t.Fatal(fail)
	}
}

// The goroutine of a call reports the identifier of the goroutine that
// waits for it.
func TestActsForCaller(t *testing.T) {
	self := goid.ID()
	var in uint64
	if fail := Try("hook", func() { in = goid.ID() }); fail != nil {
		t.Fatal(fail)
	}
	var g Guard
	var inGuard uint64
	if fail := g.Call("hook", &caller{f: func() { inGuard = goid.ID() }}); fail != nil {
		t.Fatal(fail)
	}
	if in != self || inGuard != self {
		t.Fatalf("caller %d, in Try %d, in Guard %d", self, in, inGuard)
	}
	if goid.ID() != self {
		t.Fatal("identifier changed after the call")
	}
}

func TestInline(t *testing.T) {
	if fail := Inline("hook", func() {}); fail != nil {
		t.Fatal(fail)
	}
	fail := Inline("hook", func() { panic("inline") })
	if fail == nil || fail.Goexit() || !strings.Contains(fail.Error(), "inline") {
		t.Fatalf("Inline(panic) = %v", fail)
	}
	// Goexit inside Inline ends the goroutine Try runs it on.
	outer := Try("pdo", func() { _ = Inline("hook", runtime.Goexit) })
	if !outer.Goexit() {
		t.Fatalf("Try(Inline(Goexit)) = %v", outer)
	}
}

func TestDecide(t *testing.T) {
	log, _ := recorded()
	ctx := context.Background()
	no := errors.New("no")
	for _, tc := range []struct {
		name   string
		ctx    func() context.Context
		decide func(context.Context) error
		want   error
	}{
		{"allow", func() context.Context { return ctx }, func(context.Context) error { return nil }, nil},
		{"refuse", func() context.Context { return ctx }, func(context.Context) error { return no }, no},
		{"panic", func() context.Context { return ctx }, func(context.Context) error { panic("x") }, canopen.ErrDecisionFailed},
		{"goexit", func() context.Context { return ctx }, func(context.Context) error { runtime.Goexit(); return nil }, canopen.ErrDecisionFailed},
		{"late", func() context.Context {
			c, cancel := context.WithCancel(ctx)
			cancel()
			return c
		}, func(context.Context) error { return nil }, canopen.ErrLateDecision},
		{"refuse after end", func() context.Context {
			c, cancel := context.WithTimeout(ctx, time.Nanosecond)
			defer cancel()
			<-c.Done()
			return c
		}, func(context.Context) error { return no }, no},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := Decide(tc.ctx(), log, "authorizer", tc.decide)
			if tc.want == nil && err != nil || tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("Decide = %v, want %v", err, tc.want)
			}
		})
	}
	err := Decide(func() context.Context { c, cancel := context.WithCancel(ctx); cancel(); return c }(), log, "a",
		func(context.Context) error { return nil })
	if !errors.Is(err, context.Canceled) {
		t.Errorf("late decision %v does not wrap the context's error", err)
	}
}

// exiting is a handler whose methods call runtime.Goexit.
type exiting struct{ taken *int }

func (e exiting) Enabled(context.Context, slog.Level) bool { return true }
func (e exiting) Handle(_ context.Context, r slog.Record) error {
	if r.Message == msgFailed {
		*e.taken++
		return nil
	}
	runtime.Goexit()
	return nil
}
func (e exiting) WithAttrs([]slog.Attr) slog.Handler { runtime.Goexit(); return e }
func (e exiting) WithGroup(string) slog.Handler      { runtime.Goexit(); return e }

func TestLoggerGoexit(t *testing.T) {
	if l := slog.New(slog.DiscardHandler); Logger(l) != l {
		t.Error("Logger guards the discarding default")
	}
	taken := 0
	l := Logger(slog.New(exiting{&taken}))
	l.Info("lost")
	if taken != 1 {
		t.Fatalf("failure reports %d, want 1", taken)
	}
	h := l.Handler()
	if h.WithAttrs(nil) != h || h.WithGroup("g") != h {
		t.Error("WithAttrs or WithGroup replaced the handler")
	}
}
