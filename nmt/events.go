// SPDX-License-Identifier: MIT

package nmt

import (
	"time"

	"github.com/otfabric/go-canopen/internal/callback"
	"github.com/otfabric/go-canopen/internal/deliver"
)

// DefaultEventQueue is how many events of a service wait at most for its
// handler ([WithEventQueue]).
const DefaultEventQueue = 256

// DefaultHandlerTimeout is how long a [Slave] waits at most for a
// handler that must return before it goes on (the Authorizer, the
// transition, reset and boot-up handlers; [WithHandlerTimeout]).
const DefaultHandlerTimeout = time.Second

// WithEventQueue sets how many events wait at most for the handler of
// [WithHeartbeatHandler], [WithGuardHandler], [WithStateHandler] or
// [WithCommandHandler] (default [DefaultEventQueue]; a value below 1 is
// 1). A handler runs on a goroutine of the service's own, never on the
// one receiving frames or supervising: while it runs the service goes on
// and further events wait. An event that finds the queue full replaces
// the oldest waiting one, which is counted in the service's statistics
// (EventsDropped) and announced to the handler with the next event it
// gets (LostBefore).
func WithEventQueue(n int) Option { return func(c *config) { c.queue = max(n, 1) } }

// WithHandlerTimeout sets how long a [Slave] waits at most for its
// Authorizer and for the handlers of [WithTransitionHandler],
// [WithResetHandler] and [WithBootUpHandler] (default
// [DefaultHandlerTimeout]; a value that is not positive is the default).
// Past it the slave goes on as described for each, counts the call in
// [SlaveStats] (HandlerTimeouts) and leaves it running on its own
// goroutine; until it returns, the slave does not call that handler
// again (HandlersSkipped).
func WithHandlerTimeout(d time.Duration) Option { return func(c *config) { c.handlerTimeout = d } }

// notifier delivers the events of a service to the application's
// handler on a goroutine of its own. A handler of the library itself
// (callback.Library) runs inline.
type notifier[T any] struct {
	h   func(T)
	lib bool
	q   *deliver.Queue[T]
}

func newNotifier[T any](cfg *config, name string, h func(T), lost func(T, uint64) T) *notifier[T] {
	n := &notifier[T]{h: h, lib: h != nil && callback.IsLibrary(h)}
	if h != nil && !n.lib {
		n.q = deliver.New(name, cfg.queueSize(), cfg.log, func(v T, l uint64) { h(lost(v, l)) })
	}
	return n
}

// emit hands v to the handler.
func (n *notifier[T]) emit(v T) {
	switch {
	case n == nil || n.h == nil:
	case n.lib:
		n.h(v)
	default:
		n.q.Push(v)
	}
}

// close drains the queue within its bound.
func (n *notifier[T]) close() {
	if n != nil && n.q != nil {
		n.q.Close(deliver.DefaultCloseTimeout)
	}
}

// stats returns the queue's counters.
func (n *notifier[T]) stats() deliver.Stats {
	if n == nil || n.q == nil {
		return deliver.Stats{}
	}
	return n.q.Stats()
}

func (c *config) queueSize() int {
	if c.queue <= 0 {
		return DefaultEventQueue
	}
	return c.queue
}

func (c *config) timeout() time.Duration {
	if c.handlerTimeout <= 0 {
		return DefaultHandlerTimeout
	}
	return c.handlerTimeout
}
