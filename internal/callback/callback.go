// SPDX-License-Identifier: MIT

// Package callback is how the library calls the application's code: a
// handler, a decision, a dictionary hook or a logger runs on a goroutine
// of its own while the caller waits. One that does not return normally,
// because it panicked or called runtime.Goexit (which t.FailNow and
// log-and-exit helpers call too), is stopped there and logged at Error
// level with what it ended with and its stack; the service that called
// it goes on, and a decision it was to make refuses.
//
// recover sees a panic but not runtime.Goexit, which runs the deferred
// calls of its goroutine and ends it: called on the service's goroutine,
// such a callback would end the service. The goroutine that runs the call
// acts for the caller (goid.ActFor), so a callback that closes the
// service it runs in is seen as running on the service's goroutine.
package callback

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync/atomic"
	"time"

	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/internal/goid"
)

// msgFailed is the message of the entry that reports a call of the
// application's code that did not return normally.
const msgFailed = "callback did not return normally"

// goexit is the value a Failure reports for a call that called
// runtime.Goexit.
const goexit = "runtime.Goexit"

// Failure is a call of the application's code that did not return
// normally, kept to be logged by Report once the caller released its
// locks.
type Failure struct {
	name  string
	value any
	stack string
}

// Error describes the call, for example
// "state handler did not return normally: no route".
func (f *Failure) Error() string {
	return fmt.Sprintf("%s did not return normally: %v", f.name, f.value)
}

// Goexit reports whether the call ended its goroutine (runtime.Goexit)
// rather than panicking.
func (f *Failure) Goexit() bool { return f != nil && f.value == goexit }

// Report logs f to log: the name of the call, what it ended with and its
// stack. A nil f logs nothing.
func (f *Failure) Report(log *slog.Logger) {
	if f != nil {
		log.Error(msgFailed, "callback", f.name, "value", fmt.Sprint(f.value), "stack", f.stack)
	}
}

// Caller is application code the library keeps in a value of its own, so
// that calling it through [TryCall] allocates nothing.
type Caller interface{ Call() }

// fn is a func as a Caller.
type fn func()

func (f fn) Call() { f() }

// Try calls f, the application's code that name names ("state handler",
// "write hook", ...), on a goroutine of its own and waits for it. It
// returns nil when f returned normally, else the Failure, which the
// caller reports once it holds no lock. It never returns before f has:
// a callback that blocks blocks the caller.
func Try(name string, f func()) *Failure { return TryCall(name, fn(f)) }

// TryCall is Try for a Caller.
func TryCall(name string, c Caller) *Failure {
	done := make(chan *Failure, 1)
	go run(name, c, goid.ID(), done)
	return <-done
}

// Guard runs the calls of one service (a PDO, an SDO server's machine)
// with a channel it keeps, so that a call through [Guard.Call] allocates
// nothing. The zero value is ready; it is safe for concurrent use (a
// concurrent call takes a channel of its own).
type Guard struct{ done atomic.Pointer[chan *Failure] }

// Call is [TryCall] on g's channel.
func (g *Guard) Call(name string, c Caller) *Failure {
	done := g.done.Swap(nil)
	if done == nil {
		ch := make(chan *Failure, 1)
		done = &ch
	}
	go run(name, c, goid.ID(), *done)
	fail := <-*done
	g.done.Store(done)
	return fail
}

// Do is [DoCall] on g's channel.
func (g *Guard) Do(log *slog.Logger, name string, c Caller) bool {
	fail := g.Call(name, c)
	fail.Report(log)
	return fail == nil
}

// run is the goroutine of a call: it acts for owner while c runs and
// reports on done how c ended.
func run(name string, c Caller, owner uint64, done chan<- *Failure) {
	var self uint64
	if owner != 0 {
		self = goid.ActFor(owner)
	}
	returned := false
	defer func() {
		goid.Done(self)
		if returned {
			done <- nil
			return
		}
		var v any = goexit
		if r := recover(); r != nil {
			v = r
		}
		done <- &Failure{name: name, value: v, stack: string(debug.Stack())}
	}()
	c.Call()
	returned = true
}

// tryPlain is Try without acting for the caller: for the calls of a log
// handler, which do not call the library's services, and are made often
// enough that looking up the goroutine's identifier would cost.
func tryPlain(f func()) *Failure {
	done := make(chan *Failure, 1)
	go run("log handler", fn(f), 0, done)
	return <-done
}

// Do is Try for a caller that holds no lock: a call that does not return
// normally is logged to log at once. It reports whether f returned
// normally.
func Do(log *slog.Logger, name string, f func()) bool { return DoCall(log, name, fn(f)) }

// DoCall is Do for a Caller.
func DoCall(log *slog.Logger, name string, c Caller) bool {
	fail := TryCall(name, c)
	fail.Report(log)
	return fail == nil
}

// Inline calls f on the calling goroutine and returns the Failure of a
// panic. It is for a call inside one that [Try] already runs on a
// goroutine of its own (one guarded call per PDO, an inline call per
// mapped object): a runtime.Goexit in f ends that goroutine, which Try
// reports.
func Inline(name string, f func()) (fail *Failure) {
	defer func() {
		if r := recover(); r != nil {
			fail = &Failure{name: name, value: r, stack: string(debug.Stack())}
		}
	}()
	f()
	return nil
}

// Decide runs a decision of the application (name names it) with ctx
// and returns what it decided: nil allows, an error refuses. A decision
// that does not return normally is logged and refuses with an error
// wrapping [canopen.ErrDecisionFailed]; one that allows after ctx ended
// refuses with an error wrapping [canopen.ErrLateDecision] and ctx's
// error.
func Decide(ctx context.Context, log *slog.Logger, name string, decide func(context.Context) error) error {
	err := canopen.ErrDecisionFailed
	if fail := Try(name, func() { err = decide(ctx) }); fail != nil {
		fail.Report(log)
		return fmt.Errorf("%w: %v", canopen.ErrDecisionFailed, fail)
	}
	if err == nil && ctx.Err() != nil {
		return fmt.Errorf("%w: %w", canopen.ErrLateDecision, ctx.Err())
	}
	return err
}

// Logger returns l with its handler guarded: an entry whose handler does
// not return normally is lost, the failure is reported once more through
// the handler, and the caller goes on. A nil l stays nil, and so does a
// logger with [slog.DiscardHandler], the library's default.
func Logger(l *slog.Logger) *slog.Logger {
	if l == nil {
		return nil
	}
	h := l.Handler()
	if _, ok := h.(guard); ok || h == slog.DiscardHandler {
		return l
	}
	return slog.New(guard{h})
}

// guard is a slog.Handler that stops the calls of h that do not return
// normally.
type guard struct{ h slog.Handler }

// Enabled is false when the handler's Enabled does not return normally.
func (g guard) Enabled(ctx context.Context, level slog.Level) bool {
	on := false
	if tryPlain(func() { on = g.h.Enabled(ctx, level) }) != nil {
		return false
	}
	return on
}

func (g guard) Handle(ctx context.Context, r slog.Record) error {
	var err error
	if fail := tryPlain(func() { err = g.h.Handle(ctx, r) }); fail != nil {
		return g.failed(ctx, fail)
	}
	return err
}

// failed reports a Handle that did not return normally through the
// handler itself, which may take another entry; when that does not return
// normally either, the report is dropped.
func (g guard) failed(ctx context.Context, fail *Failure) error {
	r := slog.NewRecord(time.Now(), slog.LevelError, msgFailed, 0)
	r.AddAttrs(slog.String("callback", fail.name), slog.String("value", fmt.Sprint(fail.value)), slog.String("stack", fail.stack))
	_ = tryPlain(func() { _ = g.h.Handle(ctx, r) })
	return fail
}

// WithAttrs keeps the handler as it is when its WithAttrs does not
// return normally: the attributes are lost.
func (g guard) WithAttrs(attrs []slog.Attr) slog.Handler {
	var h slog.Handler
	if tryPlain(func() { h = g.h.WithAttrs(attrs) }) != nil {
		return g
	}
	return guard{h}
}

// WithGroup keeps the handler as it is when its WithGroup does not return
// normally: the group is lost.
func (g guard) WithGroup(name string) slog.Handler {
	var h slog.Handler
	if tryPlain(func() { h = g.h.WithGroup(name) }) != nil {
		return g
	}
	return guard{h}
}
