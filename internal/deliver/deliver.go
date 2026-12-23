// SPDX-License-Identifier: MIT

// Package deliver hands values to the application's code on a goroutine
// of the library's own, so that the goroutine that produced them (a
// service receiving frames, a supervision timer) never runs or waits for
// that code.
//
// A Queue keeps at most its capacity of values, in order. A value that
// does not fit replaces the oldest one waiting, which is counted as
// dropped and reported to the handler with the next value it gets
// (lostBefore), so that a gap is always visible to the application; a
// counter alone is not the only evidence. The delivery goroutine is
// started when a value arrives and ends when none is waiting: an idle
// queue has no goroutine, and Push allocates nothing.
//
// A queue made by [NewLanes] has a second lane with a capacity and loss
// counters of its own ([Queue.PushLow]), so that a flood of ordinary
// values displaces none of the others. The values of both lanes are
// delivered in the order they were pushed, by the same goroutine.
//
// A handler that panics or calls runtime.Goexit is logged and counted;
// delivery goes on (after a Goexit, on a goroutine started in place of
// the one that ended). Close drains what is queued within a bound; past
// it, a handler still running is abandoned and counted, the values still
// queued are discarded and counted, and only the goroutine that runs the
// abandoned handler is left, ending when the handler returns. Close from
// the handler itself returns at once and discards what is still queued.
package deliver

import (
	"context"
	"log/slog"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/otfabric/go-canopen/internal/callback"
	"github.com/otfabric/go-canopen/internal/goid"
)

// DefaultCloseTimeout is how long Close waits for the queued values to be
// delivered before it abandons the handler and discards them.
const DefaultCloseTimeout = time.Second

// Stats are the counters of a Queue.
type Stats struct {
	Delivered uint64 // values the handler was called with
	Dropped   uint64 // values replaced by newer ones while the queue was full
	Discarded uint64 // values still queued when Close gave up or was called from the handler
	Abandoned uint64 // handlers still running when Close returned
	Failed    uint64 // handlers that panicked or called runtime.Goexit
	LowLost   uint64 // values of the low lane dropped or discarded (not in Dropped, Discarded)
}

// item is a value and its place in the order of both lanes.
type item[T any] struct {
	v   T
	seq uint64
}

// lane is a ring of values.
type lane[T any] struct {
	buf     []item[T]
	head, n int
	lost    uint64 // dropped since the last value delivered
}

// push adds it and reports whether it replaced the oldest value.
func (l *lane[T]) push(it item[T]) (dropped bool) {
	if l.n == len(l.buf) {
		l.pop()
		l.lost++
		dropped = true
	}
	l.buf[(l.head+l.n)%len(l.buf)] = it
	l.n++
	return dropped
}

func (l *lane[T]) pop() T {
	it := l.buf[l.head]
	l.buf[l.head] = item[T]{}
	l.head = (l.head + 1) % len(l.buf)
	l.n--
	return it.v
}

// clear empties the lane and returns how many values it held.
func (l *lane[T]) clear() uint64 {
	n := uint64(l.n)
	clear(l.buf)
	l.head, l.n = 0, 0
	return n
}

// Queue delivers values of type T to a handler, in order, on a goroutine
// of its own. Its zero value is not usable: see New.
type Queue[T any] struct {
	name string
	log  *slog.Logger
	h    func(v T, lostBefore uint64)

	mu                                                        sync.Mutex
	lane, low                                                 lane[T]
	seq                                                       uint64
	running                                                   bool // a delivery goroutine exists
	exited                                                    chan struct{}
	worker                                                    atomic.Uint64 // raw identifier of the delivery goroutine
	closed                                                    bool
	cut                                                       bool // deliver nothing more: Close gave up or came from the handler
	calling                                                   bool // the handler runs
	delivered, dropped, discarded, abandoned, failed, lowLost atomic.Uint64
}

// New returns a queue of capacity values (at least 1) that calls h. name
// names the handler in the log entry of a failure; log is the library's
// (guarded) logger.
func New[T any](name string, capacity int, log *slog.Logger, h func(v T, lostBefore uint64)) *Queue[T] {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Queue[T]{name: name, log: log, h: h, lane: lane[T]{buf: make([]item[T], max(capacity, 1))}}
}

// NewLanes is New with a second lane of low values.
func NewLanes[T any](name string, capacity, low int, log *slog.Logger, h func(v T, lostBefore uint64)) *Queue[T] {
	q := New(name, capacity, log, h)
	q.low.buf = make([]item[T], max(low, 1))
	return q
}

// Push queues v for the handler and returns at once. A full queue drops
// its oldest value (counted, and announced to the handler with the next
// value). After Close, v is discarded and counted.
func (q *Queue[T]) Push(v T) { q.push(&q.lane, v, &q.dropped, &q.discarded) }

// PushLow is Push on the low lane of a queue made by [NewLanes]: it drops
// the oldest value of that lane, counted in Stats.LowLost and announced
// with the next value of that lane.
func (q *Queue[T]) PushLow(v T) { q.push(&q.low, v, &q.lowLost, &q.lowLost) }

func (q *Queue[T]) push(l *lane[T], v T, dropped, discarded *atomic.Uint64) {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		discarded.Add(1)
		return
	}
	q.seq++
	if l.push(item[T]{v, q.seq}) {
		dropped.Add(1)
	}
	start := !q.running
	if start {
		q.running = true
		q.exited = make(chan struct{})
	}
	q.mu.Unlock()
	if start {
		go q.work()
	}
}

// next takes the oldest value, or ends the goroutine when there is none
// (or the queue was cut).
func (q *Queue[T]) next() (v T, lost uint64, ok bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.lane.n+q.low.n == 0 || q.cut {
		q.running = false
		close(q.exited)
		return v, 0, false
	}
	l := &q.lane
	if l.n == 0 || q.low.n > 0 && q.low.buf[q.low.head].seq < l.buf[l.head].seq {
		l = &q.low
	}
	v = l.pop()
	lost, l.lost = l.lost, 0
	q.calling = true
	return v, lost, true
}

func (q *Queue[T]) work() {
	q.worker.Store(goid.Raw())
	for {
		v, lost, ok := q.next()
		if !ok {
			return
		}
		q.call(v, lost)
	}
}

// call runs the handler. When it calls runtime.Goexit, the deferred
// function starts the goroutine that takes over the delivery and then
// reports the failure on the ending one. The value of a panic is the
// application's: formatting it is part of the call (Close abandons it as
// it does the handler), and a runtime.Goexit in it ends the goroutine too.
func (q *Queue[T]) call(v T, lost uint64) {
	returned, ending := false, true
	why, stack := "", ""
	defer func() {
		q.mu.Lock()
		q.calling = false
		q.mu.Unlock()
		if returned {
			q.delivered.Add(1)
			return
		}
		q.failed.Add(1)
		if ending {
			go q.work() // this goroutine ends: another takes over
		}
		q.log.Error("callback did not return normally", "callback", q.name, "value", why, "stack", stack)
	}()
	defer func() {
		if !returned {
			r := recover()
			stack = string(debug.Stack())
			callback.Describe(r, &why)
			ending = r == nil
		}
	}()
	q.h(v, lost)
	returned = true
}

// Close stops the queue: later values are discarded and counted. It waits
// at most bound (DefaultCloseTimeout when bound is not positive) for the
// queued values to be delivered; past it, a handler still running is
// abandoned and counted, and the values left are discarded and counted.
// Called from the handler, it returns at once and discards what is still
// queued. It is safe to call more than once and from several goroutines.
func (q *Queue[T]) Close(bound time.Duration) {
	if bound <= 0 {
		bound = DefaultCloseTimeout
	}
	t := time.NewTimer(bound)
	defer t.Stop()
	closeUntil(q, t.C)
}

// CloseCtx is Close with a wait bounded by ctx only.
func (q *Queue[T]) CloseCtx(ctx context.Context) { closeUntil(q, ctx.Done()) }

func closeUntil[T, E any](q *Queue[T], end <-chan E) {
	q.mu.Lock()
	q.closed = true
	running, exited := q.running, q.exited
	self := running && q.worker.Load() == goid.Raw()
	if self {
		q.cutLocked()
	}
	q.mu.Unlock()
	if !running || self {
		return
	}
	select {
	case <-exited:
		return
	case <-end:
	}
	q.mu.Lock()
	if q.running && !q.cut {
		if q.calling {
			q.abandoned.Add(1)
		}
		q.cutLocked()
	}
	q.mu.Unlock()
}

// cutLocked discards what is queued; the delivery goroutine ends after
// the handler it runs, if any, returns.
func (q *Queue[T]) cutLocked() {
	q.cut = true
	q.discarded.Add(q.lane.clear())
	q.lowLost.Add(q.low.clear())
}

// Finish stops the queue without waiting: later values are discarded and
// counted, the ones queued are still delivered. Close may follow.
func (q *Queue[T]) Finish() {
	q.mu.Lock()
	q.closed = true
	q.mu.Unlock()
}

// Stats returns the counters (zero for a nil queue).
func (q *Queue[T]) Stats() Stats {
	if q == nil {
		return Stats{}
	}
	return Stats{Delivered: q.delivered.Load(), Dropped: q.dropped.Load(), Discarded: q.discarded.Load(),
		Abandoned: q.abandoned.Load(), Failed: q.failed.Load(), LowLost: q.lowLost.Load()}
}

// Idle reports whether no value is queued and no handler runs.
func (q *Queue[T]) Idle() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.lane.n+q.low.n == 0 && !q.calling
}

// Over reports whether the queue was closed ([Queue.Close],
// [Queue.Finish]) and its goroutine, if any, ended.
func (q *Queue[T]) Over() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.closed && !q.running
}

// Owns reports whether the calling goroutine is the queue's delivery
// goroutine (a handler of the queue is calling).
func (q *Queue[T]) Owns() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.running && q.worker.Load() == goid.Raw()
}

// Closer is a Queue of any type, for CloseAll.
type Closer interface {
	Close(bound time.Duration)
	Owns() bool
}

// CloseAll closes the queues (nil ones are skipped): the one whose
// handler calls it at once, the others in parallel, so that it waits at
// most bound (DefaultCloseTimeout when not positive) in all.
func CloseAll(bound time.Duration, qs ...Closer) {
	var wg sync.WaitGroup
	for _, q := range qs {
		if q == nil || isNil(q) {
			continue
		}
		if q.Owns() {
			q.Close(bound)
			continue
		}
		wg.Go(func() { q.Close(bound) })
	}
	wg.Wait()
}

// isNil reports whether c holds a nil queue pointer.
func isNil(c Closer) bool {
	type nilable interface{ isNilQueue() bool }
	n, ok := c.(nilable)
	return ok && n.isNilQueue()
}

func (q *Queue[T]) isNilQueue() bool { return q == nil }
