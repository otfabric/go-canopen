// SPDX-License-Identifier: MIT

package nmt

import (
	"context"
	"log/slog"
	"time"

	"github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/internal/callback"
	"github.com/otfabric/go-canopen/od"
)

// sendTimeout bounds every frame a service sends on its own (boot-up,
// heartbeat, guard requests and responses).
const sendTimeout = time.Second

// Option configures the services of this package. Each option names the
// services it applies to; the others ignore it.
type Option func(*config)

type config struct {
	log         *slog.Logger
	dict        *od.Dictionary
	period      time.Duration
	periodSet   bool
	guardTime   time.Duration
	lifeFactor  uint8
	guardSet    bool
	onState     func(StateChange)
	onTransit   func(StateChange)
	onReset     func(ResetKind)
	onBootUp    func()
	onHeartbeat func(HeartbeatEvent)
	onGuard     func(GuardEvent)
	authorize   Authorizer
	onCommand   func(CommandEvent)
	fd, brs     bool

	queue          int           // WithEventQueue
	handlerTimeout time.Duration // WithHandlerTimeout
}

// frame returns f as the service sends it: classical, or with [WithFD] a
// CAN FD frame.
func (c *config) frame(f canbus.Frame) canbus.Frame {
	if c.fd {
		return ToFD(f, c.brs)
	}
	return f
}

func newConfig(opts []Option) config {
	c := config{log: discard}
	for _, o := range opts {
		if o != nil {
			o(&c)
		}
	}
	if c.log == nil {
		c.log = discard
	}
	c.log = callback.Logger(c.log)
	return c
}

var discard = slog.New(slog.DiscardHandler)

// stateOf calls a state source. The library's own ([Slave.State]) runs
// inline. The application's runs in slot with a bounded wait (the
// handler timeout, and ctx): one that does not return in time, or does
// not return normally, counts as Unknown, as does a call made while an
// earlier one it abandoned still runs.
func stateOf(ctx context.Context, slot *callback.Slot, cfg *config, state func() canopen.NMTState) canopen.NMTState {
	if callback.IsLibrary(state) {
		return state()
	}
	st := canopen.StateUnknown
	var got canopen.NMTState
	fail, r := slot.Call(ctx, cfg.timeout(), "state source", callback.Func(func() { got = state() }))
	fail.Report(cfg.log)
	if fail == nil && r == callback.Returned {
		st = got
	}
	return st
}

// WithLogger logs service events to l (all services). The default logs
// nothing.
func WithLogger(l *slog.Logger) Option { return func(c *config) { c.log = l } }

// WithDictionary takes the service's parameters from an object dictionary
// and follows their changes:
//   - [Slave]: an NMT reset restores the dictionary's default values
//     (reset node: 0x2000..0x9FFF, then 0x1000..0x1FFF; reset
//     communication: 0x1000..0x1FFF) and applies a pending node-ID;
//   - [HeartbeatProducer]: the period is the producer heartbeat time
//     0x1017 (ms);
//   - [HeartbeatConsumer]: the supervised nodes are the entries of the
//     consumer heartbeat time 0x1016 (node-ID in bits 16..23, time in ms
//     in bits 0..15), and writes that would supervise one node twice are
//     refused with [canopen.AbortParamIncompatible];
//   - [GuardResponder]: the life guarding parameters are the guard time
//     0x100C (ms) and the life time factor 0x100D.
func WithDictionary(d *od.Dictionary) Option { return func(c *config) { c.dict = d } }

// WithHeartbeatPeriod sets the period of a [HeartbeatProducer]; 0 (the
// default without a dictionary) produces no heartbeat. It overrides the
// dictionary's 0x1017 until that object is written.
func WithHeartbeatPeriod(d time.Duration) Option {
	return func(c *config) { c.period, c.periodSet = d, true }
}

// WithLifeGuarding sets the guard time and life time factor a
// [GuardResponder] expects from the guarding master; life guarding is off
// when either is 0 (the default without a dictionary).
func WithLifeGuarding(guardTime time.Duration, lifeTimeFactor uint8) Option {
	return func(c *config) { c.guardTime, c.lifeFactor, c.guardSet = guardTime, lifeTimeFactor, true }
}

// WithStateHandler calls h for every NMT state change of a [Slave], after
// the slave took the new state (and after the handler of
// [WithTransitionHandler] returned). h runs on a goroutine of its own,
// one call at a time, in the order of the changes; neither the slave nor
// the goroutine that caused the change waits for it, so a slow handler
// delays no NMT command. Changes wait in a bounded queue
// ([WithEventQueue]); when it is full the oldest is dropped, counted
// (SlaveStats.EventsDropped) and announced with the next change
// (StateChange.LostBefore): read [Slave.State] for the state that holds.
// It may call the slave's methods, [Slave.Close] included, which waits a
// bounded time for the queued changes and abandons a call still running
// (SlaveStats.HandlerAbandoned). A handler that does not return normally
// is logged and the slave goes on, as for every handler of this package.
func WithStateHandler(h func(StateChange)) Option { return func(c *config) { c.onState = h } }

// WithTransitionHandler calls h for every NMT state change of a [Slave]
// before the slave takes the new state: the place to switch the
// services of the node to the new state (CiA 301 v4.0.2 9.4.2.2.3:
// "Transitioning to OPERATIONAL creates all PDOs"), so that nothing that
// reads the state ([Slave.State], a [HeartbeatProducer], a
// [GuardResponder], the handler of [WithStateHandler]) sees a state
// whose services do not run yet. Until h returns the slave reports the
// state it leaves.
//
// The slave makes one transition at a time: a state change by another
// goroutine (an NMT command, [Slave.SetState], [Slave.Reset]) waits
// until h returned and the state was taken. h runs on a goroutine of its
// own while the goroutine making the change waits, at most the handler
// timeout ([WithHandlerTimeout], and [Slave.Close]): past it the slave
// takes the new state, counts the call (SlaveStats.HandlerTimeouts) and
// leaves it running; until it returns, the next transitions are made
// without calling h (SlaveStats.HandlersSkipped). A state change that h
// requests ([Slave.SetState], [Slave.Reset]) fails with an error
// wrapping [canopen.ErrBusy]. A handler that does not return normally is
// logged and the slave takes the new state all the same (NMT has no
// response that could refuse a command once executed; [WithAuthorizer]
// decides before).
func WithTransitionHandler(h func(StateChange)) Option { return func(c *config) { c.onTransit = h } }

// WithResetHandler calls h during an NMT reset of a [Slave], after the
// dictionary areas were restored (see [WithDictionary]) and before the
// boot-up message: the place to reload stored parameters or reinitialise
// the application. It runs on a goroutine of its own while the goroutine
// that does the reset (the slave's for an NMT command, the caller's for
// [Slave.Reset]) waits, at most the handler timeout
// ([WithHandlerTimeout], and [Slave.Close]): past it the reset goes on,
// the call is counted (SlaveStats.HandlerTimeouts) and left running, and
// later resets do not call h until it returned
// (SlaveStats.HandlersSkipped). It may call [Slave.Close]; a
// [Slave.Reset] from h fails with an error wrapping [canopen.ErrBusy].
func WithResetHandler(h func(ResetKind)) Option { return func(c *config) { c.onReset = h } }

// WithBootUpHandler calls h just before a [Slave] sends its boot-up
// message (at Start and after every reset): the moment the node stops
// being Initialising, for services that must not act on frames received
// earlier. It runs on a goroutine of its own while the goroutine that
// sends the message waits, at most the handler timeout
// ([WithHandlerTimeout]); past it the message is sent and the call is
// counted and left running, as for [WithResetHandler]. It may call
// [Slave.Close]: the boot-up message is then not sent.
func WithBootUpHandler(h func()) Option { return func(c *config) { c.onBootUp = h } }

// WithHeartbeatHandler calls h for the events of a [HeartbeatConsumer],
// on a goroutine of its own, one at a time, in order. The consumer does
// not wait for it: a slow handler delays no heartbeat processing and no
// timeout of any node. Events wait in a bounded queue
// ([WithEventQueue]); when it is full the oldest is dropped, counted
// (HeartbeatConsumerStats.EventsDropped) and announced with the next
// event (HeartbeatEvent.LostBefore). It may call the consumer's methods,
// and [HeartbeatConsumer.Close], which waits a bounded time for the
// queued events and abandons a call still running
// (HeartbeatConsumerStats.HandlerAbandoned).
func WithHeartbeatHandler(h func(HeartbeatEvent)) Option {
	return func(c *config) { c.onHeartbeat = h }
}

// WithFD selects CANopen FD (CiA 1301), which carries every protocol in
// CAN FD frames (with bit rate switching when brs is true): a [Master]
// sends its commands, a [Slave] its boot-up message and a
// [HeartbeatProducer] its heartbeats in CAN FD frames, and a [Slave] and a
// [HeartbeatConsumer] accept CAN FD frames as well as classical ones
// (without the option they ignore CAN FD frames). The NMT protocols
// themselves are unchanged. Node guarding uses remote frames, which CAN FD
// does not have: [GuardMaster] and [GuardResponder] ignore the option and
// a CANopen FD device supervises with heartbeats only.
func WithFD(brs bool) Option { return func(c *config) { c.fd, c.brs = true, brs } }

// WithGuardHandler calls h for the events of a [GuardMaster] or a
// [GuardResponder], on a goroutine of its own, one at a time, in order.
// The service does not wait for it: a slow handler delays no guard
// request and no life guarding. Events wait in a bounded queue
// ([WithEventQueue]); when it is full the oldest is dropped, counted
// (GuardStats.EventsDropped) and announced with the next event
// (GuardEvent.LostBefore). It may call the service's methods, and its
// Close, which waits a bounded time for the queued events and abandons a
// call still running (GuardStats.HandlerAbandoned).
func WithGuardHandler(h func(GuardEvent)) Option { return func(c *config) { c.onGuard = h } }
