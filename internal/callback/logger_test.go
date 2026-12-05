// SPDX-License-Identifier: MIT

package callback

import (
	"context"
	"log/slog"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"
)

// gatedHandler is an application slog.Handler: its methods block while
// the gate is closed, and it records what it took.
type gatedHandler struct {
	mu      *sync.Mutex
	taken   *[]string
	attrs   []string
	gate    chan struct{} // nil: open
	entered chan struct{} // receives a value when a method blocks
	level   slog.Level
	fail    func(msg string) // panics or calls runtime.Goexit for some messages
}

func newGated(level slog.Level) gatedHandler {
	return gatedHandler{mu: &sync.Mutex{}, taken: &[]string{}, level: level, entered: make(chan struct{}, 16)}
}

func (h gatedHandler) wait() {
	if h.gate == nil {
		return
	}
	select {
	case <-h.gate:
		return
	default:
	}
	select {
	case h.entered <- struct{}{}:
	default:
	}
	<-h.gate
}

func (h gatedHandler) Enabled(_ context.Context, l slog.Level) bool { h.wait(); return l >= h.level }

func (h gatedHandler) Handle(_ context.Context, r slog.Record) error {
	h.wait()
	if h.fail != nil {
		h.fail(r.Message)
	}
	msg := r.Message
	for _, a := range h.attrs {
		msg += " " + a
	}
	r.Attrs(func(a slog.Attr) bool { msg += " " + a.String(); return true })
	h.mu.Lock()
	*h.taken = append(*h.taken, msg)
	h.mu.Unlock()
	return nil
}

func (h gatedHandler) WithAttrs(as []slog.Attr) slog.Handler {
	h.wait()
	for _, a := range as {
		h.attrs = append(slices.Clip(h.attrs), a.String())
	}
	return h
}

func (h gatedHandler) WithGroup(g string) slog.Handler {
	h.wait()
	h.attrs = append(slices.Clip(h.attrs), "group="+g)
	return h
}

func (h gatedHandler) got() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(*h.taken)
}

func settle(t *testing.T) {
	t.Helper()
	if !SettleLogs(5 * time.Second) {
		t.Fatal("log records still queued after 5 s")
	}
}

func TestLoggerDelivers(t *testing.T) {
	if Logger(nil) != nil {
		t.Error("Logger(nil) is not nil")
	}
	if l := slog.New(slog.DiscardHandler); Logger(l) != l {
		t.Error("Logger guards the discarding default")
	}
	h := newGated(slog.LevelInfo)
	l := Logger(slog.New(h))
	if Logger(l) != l {
		t.Error("Logger guards a guarded logger again")
	}
	settle(t)
	l.Debug("below the level")
	l.Info("first")
	l.With("k", 1).WithGroup("g").Info("second", "x", 2)
	settle(t)
	want := []string{"first", "second k=1 group=g x=2"}
	if got := h.got(); !slices.Equal(got, want) {
		t.Errorf("taken %q, want %q", got, want)
	}
	if l.Enabled(context.Background(), slog.LevelDebug) {
		t.Error("Debug enabled for a handler at Info")
	}
	if LogDropped(l) != 0 || LogDropped(nil) != 0 || LogDropped(slog.Default()) != 0 {
		t.Error("drops counted")
	}
}

// TestLoggerIsolation: a handler that blocks in Enabled, Handle,
// WithAttrs or WithGroup stalls none of the calls that log; records that
// do not fit the queue are dropped, counted and reported once the handler
// takes records again.
func TestLoggerIsolation(t *testing.T) {
	h := newGated(slog.LevelDebug)
	h.gate = make(chan struct{})
	l := Logger(slog.New(h))
	<-h.entered // the goroutine reads the levels: blocked
	done := make(chan struct{})
	go func() {
		defer close(done)
		l.With("a", 1).WithGroup("g").Info("x")
		_ = l.Enabled(context.Background(), slog.LevelDebug)
		for range LogQueue + 10 {
			l.Debug("flood")
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("logging waits for a blocked handler")
	}
	if got := LogDropped(l); got != 11 {
		t.Errorf("%d records dropped, want 11", got)
	}
	close(h.gate)
	settle(t)
	got := h.got()
	if len(got) != LogQueue+1 || got[0] != "log records dropped dropped=11" {
		t.Errorf("%d records taken, first %q; want %d and the report of the drops first", len(got), got[0], LogQueue+1)
	}
}

// TestLoggerOwnership: a queued record keeps its own copy of the values.
func TestLoggerOwnership(t *testing.T) {
	h := newGated(slog.LevelInfo)
	h.gate = make(chan struct{})
	l := Logger(slog.New(h))
	<-h.entered
	b := []byte("before")
	l.Info("m", "v", string(b))
	b[0] = 'X'
	close(h.gate)
	settle(t)
	if got := h.got(); len(got) != 1 || got[0] != "m v=before" {
		t.Errorf("taken %q", got)
	}
}

// TestLoggerFailures: a handler that panics or calls runtime.Goexit loses
// its record, which is counted; the records after it are delivered.
func TestLoggerFailures(t *testing.T) {
	h := newGated(slog.LevelInfo)
	h.fail = func(msg string) {
		switch msg {
		case "panic":
			panic("handler")
		case "goexit":
			runtime.Goexit()
		}
	}
	l := Logger(slog.New(h))
	l.Info("a")
	l.Info("panic")
	l.Info("b")
	l.Info("goexit")
	l.Info("c")
	settle(t)
	if got := h.got(); !slices.Equal(got, []string{"a", "b", "c"}) {
		t.Errorf("taken %q", got)
	}
	if LogDropped(l) != 2 {
		t.Errorf("%d dropped, want 2", LogDropped(l))
	}
}
