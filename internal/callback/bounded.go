// SPDX-License-Identifier: MIT

package callback

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/otfabric/go-canopen/internal/goid"
)

// Result is how a bounded call ended.
type Result uint8

// The results of a bounded call.
const (
	// Returned: the application's code returned (normally or not: see
	// the Failure).
	Returned Result = iota
	// Abandoned: the wait ended first (the context, the bound); the code
	// goes on on its own goroutine, and what it does from then on that
	// the library would apply is discarded ([Abandoned]).
	Abandoned
	// Refused: the code was not called, because an earlier call of the
	// same Slot was abandoned and still runs.
	Refused
)

// abandoned holds the raw goroutine identifiers of the calls that were
// abandoned and still run; count is their number, so that the check
// costs nothing while there is none.
var abandoned struct {
	count atomic.Int64
	sync.Mutex
	m map[uint64]struct{}
}

// IsAbandoned reports whether the calling goroutine runs a call of the
// application's code that the library abandoned: a dictionary access it
// makes then must not change the dictionary (its result is late).
func IsAbandoned() bool {
	if abandoned.count.Load() == 0 {
		return false
	}
	id := goid.Raw()
	abandoned.Lock()
	_, ok := abandoned.m[id]
	abandoned.Unlock()
	return ok
}

// call is one bounded call: the goroutine that runs it and whether it was
// abandoned.
type call struct {
	mu        sync.Mutex
	raw       uint64 // the goroutine running it; 0 until known
	abandoned bool
	ended     bool
}

func (c *call) start() {
	raw := goid.Raw()
	c.mu.Lock()
	c.raw = raw
	if c.abandoned {
		register(raw)
	}
	c.mu.Unlock()
}

// end marks the call ended and reports whether it had been abandoned.
func (c *call) end() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ended = true
	if c.abandoned && c.raw != 0 {
		unregister(c.raw)
	}
	return c.abandoned
}

// abandon marks the call abandoned; false when it ended meanwhile.
func (c *call) abandon() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ended {
		return false
	}
	c.abandoned = true
	if c.raw != 0 {
		register(c.raw)
	}
	return true
}

func register(raw uint64) {
	abandoned.Lock()
	if abandoned.m == nil {
		abandoned.m = map[uint64]struct{}{}
	}
	abandoned.m[raw] = struct{}{}
	abandoned.Unlock()
	abandoned.count.Add(1)
}

func unregister(raw uint64) {
	abandoned.Lock()
	delete(abandoned.m, raw)
	abandoned.Unlock()
	abandoned.count.Add(-1)
}

// testHookEnded, when set (tests only), runs on the goroutine of a
// bounded call once the call is marked ended, before its result is
// reported, with the call's name. Atomic: abandoned calls of other
// tests may still end meanwhile.
var testHookEnded atomic.Pointer[func(name string)]

// endCall marks cl ended and calls ended when cl was abandoned.
func endCall(name string, cl *call, ended func()) func() {
	return func() {
		if cl.end() && ended != nil {
			ended()
		}
		if h := testHookEnded.Load(); h != nil {
			(*h)(name)
		}
	}
}

// CallCtx runs c, the application's code that name names, on a goroutine
// of its own that acts for the caller, and waits until it returns, ctx
// ends or bound (when positive) has passed. It returns how the wait
// ended and, when c returned, the Failure of a c that did not return
// normally. An abandoned call goes on on its goroutine, which ends when c
// returns; ended (when not nil) is called then, from that goroutine.
func CallCtx(ctx context.Context, bound time.Duration, name string, c Caller, ended func()) (*Failure, Result) {
	cl := &call{}
	done := make(chan *Failure, 1)
	owner := goid.ID()
	go func() {
		cl.start()
		run(name, c, owner, done, endCall(name, cl, ended))
	}()
	var timeout <-chan time.Time
	if bound > 0 {
		t := time.NewTimer(bound)
		defer t.Stop()
		timeout = t.C
	}
	select {
	case f := <-done:
		return f, Returned
	case <-ctx.Done():
	case <-timeout:
	}
	// The call is marked ended before its result is reported: when it
	// cannot be abandoned any more, the result follows.
	if cl.abandon() {
		return nil, Abandoned
	}
	return <-done, Returned
}

// CallCtx is [CallCtx] on g's channel, with no bound but ctx: a call
// that returns before ctx ends allocates only its record. An abandoned
// call keeps the channel, so that the next call takes a new one.
func (g *Guard) CallCtx(ctx context.Context, name string, c Caller) (*Failure, Result) {
	if ctx.Done() == nil {
		return g.Call(name, c), Returned
	}
	done := g.done.Swap(nil)
	if done == nil {
		ch := make(chan *Failure, 1)
		done = &ch
	}
	cl := &call{}
	owner := goid.ID()
	go func() {
		cl.start()
		run(name, c, owner, *done, endCall(name, cl, nil))
	}()
	select {
	case f := <-*done:
		g.done.Store(done)
		return f, Returned
	case <-ctx.Done():
	}
	if cl.abandon() {
		return nil, Abandoned
	}
	f := <-*done
	g.done.Store(done)
	return f, Returned
}

// Slot runs the calls of one piece of the application's code (an
// authorizer, a handler) one at a time with a bounded wait, so that a
// call that does not return in time costs one goroutine and no more: a
// call made while an abandoned one still runs is refused without calling
// the code. The zero value is ready.
type Slot struct {
	busy      atomic.Bool
	abandoned atomic.Uint64
	refused   atomic.Uint64
}

// Call is CallCtx in the slot: Refused when an abandoned call still runs.
func (s *Slot) Call(ctx context.Context, bound time.Duration, name string, c Caller) (*Failure, Result) {
	if !s.busy.CompareAndSwap(false, true) {
		s.refused.Add(1)
		return nil, Refused
	}
	fail, r := CallCtx(ctx, bound, name, c, func() { s.busy.Store(false) })
	if r == Abandoned {
		s.abandoned.Add(1)
	} else {
		s.busy.Store(false)
	}
	return fail, r
}

// Abandoned returns how many calls were abandoned.
func (s *Slot) Abandoned() uint64 { return s.abandoned.Load() }

// Refused returns how many calls were refused.
func (s *Slot) Refused() uint64 { return s.refused.Load() }

// DoCtx is CallCtx for a func, with the failure logged: it reports
// whether f returned normally.
func DoCtx(ctx context.Context, log *slog.Logger, name string, f func()) (ok bool, r Result) {
	fail, r := CallCtx(ctx, 0, name, fn(f), nil)
	fail.Report(log)
	return fail == nil && r == Returned, r
}
