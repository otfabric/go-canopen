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
	// Refused: the code was not called, because the [Slot] was full of
	// calls still running, or the [Fate] of the
	// call was revoked first.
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

// wasAbandoned reports whether the call was abandoned before it ended.
func (c *call) wasAbandoned() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.abandoned
}

// abandon marks the call abandoned; false when it ended meanwhile.
func (c *call) abandon() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ended {
		return false
	}
	if !c.abandoned && c.raw != 0 {
		register(c.raw)
	}
	c.abandoned = true
	return true
}

// Fate tells a call whose result may stop applying while it runs (the
// transfer it belongs to was aborted, replaced, or its server stopped):
// [Fate.Revoke] abandons the call from another goroutine, at once.
type Fate struct {
	mu      sync.Mutex
	cl      *call
	revoked bool
	cancel  context.CancelFunc
}

// NewFate returns the fate of one call and the context for it, which ends
// with ctx and at Revoke. Release frees it.
func NewFate(ctx context.Context) (context.Context, *Fate) {
	ctx, cancel := context.WithCancel(ctx)
	return ctx, &Fate{cancel: cancel}
}

// Revoke abandons the call: when it returns, a change of the dictionary
// the call made is complete, and the call makes no other. A call not made
// yet is refused.
func (f *Fate) Revoke() {
	f.mu.Lock()
	f.revoked = true
	cl := f.cl
	f.mu.Unlock()
	if cl != nil {
		cl.abandon()
	}
	f.cancel()
}

// Revoked reports whether Revoke was called.
func (f *Fate) Revoked() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.revoked
}

// Release ends the context of a call that returned.
func (f *Fate) Release() { f.cancel() }

// Call is [CallCtx] of the call f belongs to, with no bound but ctx: it is
// Refused when f was revoked before, and Abandoned when f is revoked while
// c runs.
func (f *Fate) Call(ctx context.Context, name string, c Caller, ended func()) (*Failure, Result) {
	cl := &call{}
	f.mu.Lock()
	if f.revoked {
		f.mu.Unlock()
		return nil, Refused
	}
	f.cl = cl
	f.mu.Unlock()
	return callCtx(ctx, 0, name, c, ended, cl)
}

// Inline runs c on the calling goroutine as the call f belongs to: c runs
// none of the application's code, but Revoke refuses its changes as it does
// those of Call. It is Refused when f was revoked before.
func (f *Fate) Inline(name string, c Caller) (*Failure, Result) {
	cl := &call{}
	f.mu.Lock()
	if f.revoked {
		f.mu.Unlock()
		return nil, Refused
	}
	f.cl = cl
	f.mu.Unlock()
	cl.start()
	defer cl.end()
	return Inline(name, c.Call), Returned
}

// Term is the period in which a server serves: [Term.End] ends it (the
// server was disabled) and with it the access in progress, and a new one
// starts. A transfer belongs to the term it started in ([Term.Gen]): an
// access it makes in a later one is not made. The zero value is ready. It
// is for a server that makes one access at a time, always from the same
// goroutine.
type Term struct {
	mu   sync.Mutex
	gen  uint64
	fate *Fate  // the access in progress on a goroutine of its own
	cl   *call  // the access in progress on the server's goroutine
	own  call   // cl's, kept so that such an access allocates nothing
	raw  uint64 // the server's goroutine
}

// Gen identifies the current term.
func (t *Term) Gen() uint64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.gen
}

// End ends the term: when it returns, a change of the dictionary the
// access in progress made is complete, and no access of the term makes
// another.
func (t *Term) End() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.gen++
	if t.fate != nil {
		t.fate.Revoke()
	}
	if t.cl != nil {
		t.cl.abandon()
	}
}

// Inline runs c, which runs none of the application's code, on the
// calling goroutine, as an access of term gen: Refused when that ended.
func (t *Term) Inline(gen uint64, name string, c Caller) (*Failure, Result) {
	if t.raw == 0 {
		t.raw = goid.Raw()
	}
	t.mu.Lock()
	if t.gen != gen {
		t.mu.Unlock()
		return nil, Refused
	}
	t.own.raw, t.own.abandoned, t.own.ended = t.raw, false, false
	t.cl = &t.own
	t.mu.Unlock()
	defer func() {
		t.mu.Lock()
		t.cl = nil
		t.own.end()
		t.mu.Unlock()
	}()
	return Inline(name, c.Call), Returned
}

// Call runs c, the application's code, in the slot s with no bound but
// ctx and the end of term gen: Abandoned when that ended, before c was
// called or while it ran.
func (t *Term) Call(ctx context.Context, gen uint64, s *Slot, name string, c Caller) (*Failure, Result) {
	ctx, fate := NewFate(ctx)
	defer fate.Release()
	t.mu.Lock()
	if t.gen != gen {
		t.mu.Unlock()
		return nil, Abandoned
	}
	t.fate = fate
	t.mu.Unlock()
	defer func() {
		t.mu.Lock()
		t.fate = nil
		t.mu.Unlock()
	}()
	fail, r := s.call(func(ended func()) (*Failure, Result) {
		fail, r := fate.Call(ctx, name, c, ended)
		if r == Refused { // the term ended before c was called
			ended()
			r = Abandoned
		}
		return fail, r
	})
	return fail, r
}

// commits orders the end of a call's right to change the dictionary (its
// abandonment) with the changes: a change in progress is complete before
// the call counts as abandoned, and one that starts later is refused. It
// is held for the assignment of one value and never while code of the
// application runs.
var commits sync.RWMutex

// BeginCommit starts a change of the dictionary on the calling goroutine,
// to be ended with [EndCommit]. It reports false, with nothing to end,
// when the goroutine runs an abandoned call ([IsAbandoned]): the change is
// late and must not be made. Once a call was abandoned ([Fate.Revoke],
// the end of its context) no change of it follows.
func BeginCommit() bool {
	commits.RLock()
	if IsAbandoned() {
		commits.RUnlock()
		return false
	}
	return true
}

// EndCommit ends a change [BeginCommit] allowed.
func EndCommit() { commits.RUnlock() }

func register(raw uint64) {
	commits.Lock()
	defer commits.Unlock()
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
	return callCtx(ctx, bound, name, c, ended, &call{})
}

func callCtx(ctx context.Context, bound time.Duration, name string, c Caller, ended func(), cl *call) (*Failure, Result) {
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
		if cl.wasAbandoned() {
			return nil, Abandoned // revoked (Fate), and returned since
		}
		return f, Returned
	case <-ctx.Done():
	case <-timeout:
	}
	// The call is marked ended before its result is reported: when it
	// cannot be abandoned any more, the result follows.
	if cl.abandon() {
		return nil, Abandoned
	}
	f := <-done
	if cl.wasAbandoned() {
		return nil, Abandoned // revoked (Fate) before it ended: ended ran
	}
	return f, Returned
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
// authorizer, a handler) with a bounded wait and a bounded number of them,
// so that calls that do not return in time cost Max goroutines and no
// more: a call made while Max others, abandoned ones included, still run is
// refused without calling the code. The zero value is ready and runs one
// call at a time.
type Slot struct {
	Max int32 // calls running at once, abandoned ones included; 0: 1

	running   atomic.Int32
	abandoned atomic.Uint64
	refused   atomic.Uint64
}

// Call is CallCtx in the slot: Refused when the slot is full.
func (s *Slot) Call(ctx context.Context, bound time.Duration, name string, c Caller) (*Failure, Result) {
	return s.call(func(ended func()) (*Failure, Result) {
		return CallCtx(ctx, bound, name, c, ended)
	})
}

func (s *Slot) call(f func(ended func()) (*Failure, Result)) (*Failure, Result) {
	if s.running.Add(1) > max(s.Max, 1) {
		s.running.Add(-1)
		s.refused.Add(1)
		return nil, Refused
	}
	fail, r := f(func() { s.running.Add(-1) })
	if r == Abandoned {
		s.abandoned.Add(1)
	} else {
		s.running.Add(-1)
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
