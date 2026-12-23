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

	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/internal/goid"
)

// msgFailed is the message of the entry that reports a call of the
// application's code that did not return normally.
const msgFailed = "callback did not return normally"

// goexit is the value a Failure reports for a call that called
// runtime.Goexit.
const goexit = "runtime.Goexit"

// unformatted is the value a Failure reports when formatting the value the
// call panicked with did not return normally either.
const unformatted = "a value that could not be formatted"

// Failure is a call of the application's code that did not return
// normally, kept to be logged by Report once the caller released its
// locks. It holds text only: the value of a panic is the application's
// too (its String or Error method is the application's code), so it is
// formatted on the goroutine of the call, inside the caller's bounded
// wait, and never on the goroutine of the service.
type Failure struct {
	name   string
	value  string
	goexit bool
	stack  string
}

// Error describes the call, for example
// "state handler did not return normally: no route".
func (f *Failure) Error() string {
	return f.name + " did not return normally: " + f.value
}

// Goexit reports whether the call ended its goroutine (runtime.Goexit)
// rather than panicking.
func (f *Failure) Goexit() bool { return f != nil && f.goexit }

// Report logs f to log: the name of the call, what it ended with and its
// stack. A nil f logs nothing.
func (f *Failure) Report(log *slog.Logger) {
	if f != nil {
		log.Error(msgFailed, "callback", f.name, "value", f.value, "stack", f.stack)
	}
}

// Caller is application code the library keeps in a value of its own, so
// that calling it through [TryCall] allocates nothing.
type Caller interface{ Call() }

// fn is a func as a Caller.
type fn func()

func (f fn) Call() { f() }

// Func returns f as a Caller.
func Func(f func()) Caller { return fn(f) }

// Try calls f, the application's code that name names ("state handler",
// "write hook", ...), on a goroutine of its own and waits for it. It
// returns nil when f returned normally, else the Failure, which the
// caller reports once it holds no lock. It never returns before f has:
// a callback that blocks blocks the caller.
func Try(name string, f func()) *Failure { return TryCall(name, fn(f)) }

// TryCall is Try for a Caller.
func TryCall(name string, c Caller) *Failure {
	done := make(chan *Failure, 1)
	go run(name, c, goid.ID(), done, nil)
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
	go run(name, c, goid.ID(), *done, nil)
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

// run is the goroutine of a call: it acts for owner while c runs (and
// while the value it panicked with is formatted) and reports on done how c
// ended; ended (when not nil) runs before that report.
func run(name string, c Caller, owner uint64, done chan<- *Failure, ended func()) {
	var self uint64
	if owner != 0 {
		self = goid.ActFor(owner)
	}
	returned := false
	var fail *Failure
	// Deferred apart from failed, so that the call is reported whatever
	// the formatting does (a runtime.Goexit in it runs this too).
	defer func() {
		goid.Done(self)
		if ended != nil {
			ended()
		}
		done <- fail
	}()
	defer func() {
		if !returned {
			failed(name, recover(), &fail)
		}
	}()
	c.Call()
	returned = true
}

// failed stores in *fail the Failure of a call that ended with r, the
// recovered value of its panic (nil: runtime.Goexit). Formatting r runs
// the application's code: *fail holds a complete Failure before it does.
func failed(name string, r any, fail **Failure) {
	*fail = &Failure{name: name, goexit: r == nil, stack: string(debug.Stack())}
	Describe(r, &(*fail).value)
}

// Describe returns the text of r, a value recovered from a panic of the
// application's code, and "runtime.Goexit" for nil. It stores the text in
// *text, which holds a complete text also when formatting r does not
// return normally.
func Describe(r any, text *string) {
	if r == nil {
		*text = goexit
		return
	}
	*text = unformatted
	*text = fmt.Sprint(r)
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
// reports. The value of the panic is formatted there too.
func Inline(name string, f func()) (fail *Failure) {
	defer func() {
		if r := recover(); r != nil {
			failed(name, r, &fail)
		}
	}()
	f()
	return nil
}

// Verdict is what a decision of the application ended with.
type Verdict struct {
	Err error // nil: allowed
	// App reports that Err is the error the decision itself returned,
	// not one of the library's (a decision that failed, was late or was
	// not asked).
	App    bool
	Result Result
}

// Decide runs a decision of the application (name names it) with ctx
// and returns what it decided: nil allows, an error refuses. A decision
// that does not return normally is logged and refuses with an error
// wrapping [canopen.ErrDecisionFailed]; one that allows after ctx ended
// refuses with an error wrapping [canopen.ErrLateDecision] and ctx's
// error. The wait ends with ctx: a decision still running then is
// abandoned (it goes on on its own goroutine, and its result is ignored)
// and refuses with an error wrapping [canopen.ErrLateDecision] and ctx's
// error; ended (when not nil) is called when it returns.
func Decide(ctx context.Context, log *slog.Logger, name string, decide func(context.Context) error, ended func()) Verdict {
	return decideWith(ctx, log, name, decide, func(c Caller) (*Failure, Result) { return CallCtx(ctx, 0, name, c, ended) })
}

// Decide is [Decide] in the slot: while the slot is full of abandoned
// decisions that still run, the next one is not asked and refuses with an
// error wrapping [canopen.ErrBusy].
func (s *Slot) Decide(ctx context.Context, log *slog.Logger, name string, decide func(context.Context) error) Verdict {
	return decideWith(ctx, log, name, decide, func(c Caller) (*Failure, Result) { return s.Call(ctx, 0, name, c) })
}

func decideWith(ctx context.Context, log *slog.Logger, name string, decide func(context.Context) error, call func(Caller) (*Failure, Result)) Verdict {
	err := canopen.ErrDecisionFailed
	fail, r := call(fn(func() { err = decide(ctx) }))
	switch {
	case r == Refused:
		return Verdict{Result: r, Err: fmt.Errorf("%w: earlier decisions still run", canopen.ErrBusy)}
	case r == Abandoned:
		return Verdict{Result: r, Err: fmt.Errorf("%w: no decision before: %w", canopen.ErrLateDecision, ctx.Err())}
	case fail != nil:
		fail.Report(log)
		return Verdict{Err: fmt.Errorf("%w: %v", canopen.ErrDecisionFailed, fail)}
	case err == nil && ctx.Err() != nil:
		return Verdict{Err: fmt.Errorf("%w: %w", canopen.ErrLateDecision, ctx.Err())}
	}
	return Verdict{Err: err, App: err != nil}
}
