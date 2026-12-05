// SPDX-License-Identifier: MIT

package timestamp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/internal/callback"
	"github.com/otfabric/go-canopen/internal/deliver"
	"github.com/otfabric/go-canopen/internal/lifecycle"
	"github.com/otfabric/go-canopen/od"
)

// ErrNotProducer reports a TIME message the node may not send: bit 30
// (produce) of the COB-ID TIME (0x1012) is clear.
var ErrNotProducer = errors.New("timestamp: not a TIME producer (0x1012 bit 30 clear)")

// Option configures a [Producer] or a [Consumer]. Each option names the
// services it applies to; the others ignore it.
type Option func(*config)

type config struct {
	log     *slog.Logger
	dict    *od.Dictionary
	cob     canopen.COBID
	cobSet  bool
	period  time.Duration
	clock   func() time.Time
	handler func(Event)
	queue   int
}

// DefaultEventQueue is how many TIME messages wait at most for the
// handler of a [Consumer] ([WithEventQueue]).
const DefaultEventQueue = 16

// DefaultClockTimeout is how long a [Producer] waits at most for the
// clock of [WithClock].
const DefaultClockTimeout = 10 * time.Millisecond

// WithEventQueue sets how many messages wait at most for the handler of
// a [Consumer] (default [DefaultEventQueue]; a value below 1 is 1). A
// message that finds the queue full replaces the oldest waiting one,
// which is counted (ConsumerStats.EventsDropped) and announced with the
// next one (Event.LostBefore).
func WithEventQueue(n int) Option { return func(c *config) { c.queue = max(n, 1) } }

func newConfig(opts []Option) config {
	c := config{log: discard, cob: canopen.COBID(canopen.FuncTIME), clock: time.Now}
	for _, o := range opts {
		if o != nil {
			o(&c)
		}
	}
	if c.log == nil {
		c.log = discard
	}
	if c.clock == nil {
		c.clock = time.Now
	}
	c.log = callback.Logger(c.log)
	return c
}

// WithLogger logs service events to l (both services). The default logs
// nothing.
func WithLogger(l *slog.Logger) Option { return func(c *config) { c.log = l } }

// WithDictionary takes the COB-ID TIME from 0x1012 (which must exist) and
// follows its changes: a [Producer] sends only while bit 30 (produce) is
// set, a [Consumer] delivers only while bit 31 (consume) is set. The write
// hook it installs refuses a new CAN-ID while bit 30 or 31 is set, with
// [canopen.AbortInvalidValue].
func WithDictionary(d *od.Dictionary) Option { return func(c *config) { c.dict = d } }

// WithCOBID sets the COB-ID TIME (both services; default 0x100, produced
// and consumed). Flag bits are ignored without a dictionary.
func WithCOBID(cob canopen.COBID) Option { return func(c *config) { c.cob, c.cobSet = cob, true } }

// WithPeriod makes a started [Producer] send the clock's time every
// period (default 0: only on [Producer.Send]).
func WithPeriod(d time.Duration) Option { return func(c *config) { c.period = d } }

// WithClock sets the time source of a [Producer]'s periodic messages
// (default time.Now). It is called on a goroutine of its own and waited
// for at most [DefaultClockTimeout]; when it does not return normally or
// in time, or while a call that took too long still runs, that message is
// not sent, and it is counted (ProducerStats.ClockFailures).
func WithClock(clock func() time.Time) Option { return func(c *config) { c.clock = clock } }

// WithHandler calls h for every TIME message a [Consumer] receives, in
// order, one call at a time, on a goroutine of the consumer's own, never
// on the goroutine receiving the messages (the messages wait in a bounded
// queue, [WithEventQueue]). It may call the consumer's methods, and
// [Consumer.Close], which then returns at once. Close waits at most one
// second for the queued messages; past it a handler still running is
// left running and counted (ConsumerStats.HandlerAbandoned). A handler
// that does not return normally is logged with its stack, and the next
// message is delivered.
func WithHandler(h func(Event)) Option { return func(c *config) { c.handler = h } }

// installHook refuses CAN-ID changes of 0x1012 while it is in use; the
// returned function removes the hook.
func installHook(d *od.Dictionary) (remove func()) {
	return d.OnWrite(od.IndexCOBIDTime, 0, func(_ *od.Variable, data []byte) error {
		x, err := d.GetUint(od.IndexCOBIDTime, 0)
		if err != nil {
			return nil //nolint:nilerr // no current value: nothing to compare with
		}
		const use = canopen.COBGenerate | canopen.COBConsume
		cur, nw := cobID(x), cobID(canopen.DecodeUint(data))
		if cur&use != 0 && nw&use != 0 && (cur.ID() != nw.ID() || cur.Extended() != nw.Extended()) {
			return canopen.AbortInvalidValue
		}
		return nil
	})
}

// unhook removes the dictionary hook of a service once.
type unhook struct {
	mu sync.Mutex
	rm func()
}

func (u *unhook) set(rm func()) { u.mu.Lock(); u.rm = rm; u.mu.Unlock() }

func (u *unhook) remove() {
	u.mu.Lock()
	rm := u.rm
	u.rm = nil
	u.mu.Unlock()
	if rm != nil {
		rm()
	}
}

// Frame returns the TIME frame of a time on a COB-ID's identifier.
func Frame(cob canopen.COBID, t TimeOfDay) canbus.Frame {
	b := t.Bytes()
	var f canbus.Frame
	if cob.Extended() {
		f, _ = canbus.NewExtended(cob.ID(), b[:])
	} else {
		f, _ = canbus.NewStandard(cob.ID(), b[:])
	}
	return f
}

// ParseFrame decodes a TIME frame: a classical data frame (not remote,
// not CAN FD) with a 6-byte TIME_OF_DAY.
func ParseFrame(f *canbus.Frame) (TimeOfDay, error) {
	if f.Flags&(canbus.FlagRemote|canbus.FlagFD|canbus.FlagError) != 0 {
		return TimeOfDay{}, fmt.Errorf("%w: not a TIME data frame", canopen.ErrProtocol)
	}
	n := min(int(f.Len), len(f.Data))
	t, err := ParseTimeOfDay(f.Data[:n])
	if err != nil {
		return TimeOfDay{}, fmt.Errorf("%w: %w", canopen.ErrProtocol, err)
	}
	return t, nil
}

// ProducerStats counts what a [Producer] did.
type ProducerStats struct {
	Sent   uint64 `json:"sent"`
	Errors uint64 `json:"errors"` // send failures
	// ClockFailures counts periodic messages not sent because the clock
	// of [WithClock] did not return normally or in time.
	ClockFailures uint64 `json:"clockFailures"`
}

// Producer sends TIME messages: on request ([Producer.Send]) or, once
// started with a period, every period with the clock's time.
type Producer struct {
	bus canopen.Bus
	cfg config
	lc  lifecycle.Service

	mu    sync.Mutex
	cob   canopen.COBID
	stats ProducerStats
	hooks unhook
	clock callback.Slot
}

// NewProducer returns a TIME producer. Options: [WithLogger],
// [WithDictionary], [WithCOBID], [WithPeriod], [WithClock].
func NewProducer(bus canopen.Bus, opts ...Option) (*Producer, error) {
	p := &Producer{bus: bus, cfg: newConfig(opts)}
	p.cob = p.cfg.cob | canopen.COBGenerate
	if d := p.cfg.dict; d != nil {
		x, err := d.GetUint(od.IndexCOBIDTime, 0)
		if err != nil {
			return nil, fmt.Errorf("timestamp: COB-ID TIME 0x1012: %w", err)
		}
		p.cob = cobID(x)
		if p.cfg.cobSet {
			p.cob = p.cfg.cob
		}
	} else if p.cfg.cobSet {
		p.cob = p.cfg.cob | canopen.COBGenerate
	}
	if p.cfg.period < 0 {
		return nil, fmt.Errorf("timestamp: negative period")
	}
	if d := p.cfg.dict; d != nil {
		p.hooks.set(installHook(d))
	}
	return p, nil
}

// Send sends a TIME message with t. It returns [ErrNotProducer] when the
// COB-ID's produce bit is clear, and [canopen.ErrClosed] after Close.
func (p *Producer) Send(ctx context.Context, t time.Time) error {
	if p.lc.Closed() {
		return canopen.ErrClosed
	}
	td, err := FromTime(t)
	if err != nil {
		return err
	}
	p.mu.Lock()
	cob := p.cob
	p.mu.Unlock()
	if cob&canopen.COBGenerate == 0 {
		return ErrNotProducer
	}
	f := Frame(cob, td)
	sctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	err = p.bus.Send(sctx, &f)
	p.mu.Lock()
	if err != nil {
		p.stats.Errors++
	} else {
		p.stats.Sent++
	}
	p.mu.Unlock()
	if err != nil {
		return fmt.Errorf("timestamp: send: %w", err)
	}
	return nil
}

// Start sends the time every period (when one is set); with a dictionary
// it follows writes of 0x1012 from then on.
func (p *Producer) Start() error {
	return p.lc.Start(func(context.Context) (func(context.Context), error) {
		var unwatch func()
		if d := p.cfg.dict; d != nil {
			unwatch = d.Watch(callback.Lib(func(v *od.Variable, data []byte) {
				if v.Index == od.IndexCOBIDTime && v.SubIndex == 0 {
					p.mu.Lock()
					p.cob = cobID(canopen.DecodeUint(data))
					p.mu.Unlock()
				}
			}))
		}
		return func(ctx context.Context) {
			if unwatch != nil {
				defer unwatch()
			}
			if p.cfg.period == 0 {
				<-ctx.Done()
				return
			}
			ticker := time.NewTicker(p.cfg.period)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					now, ok := p.now(ctx)
					if !ok {
						continue
					}
					err := p.Send(ctx, now)
					if err != nil && !errors.Is(err, ErrNotProducer) && ctx.Err() == nil {
						p.cfg.log.Warn("time send", "error", err)
					}
				}
			}
		}, nil
	})
}

// now reads the clock of WithClock, bounded (DefaultClockTimeout).
func (p *Producer) now(ctx context.Context) (time.Time, bool) {
	var now time.Time
	fail, r := p.clock.Call(ctx, DefaultClockTimeout, "clock", callback.Func(func() { now = p.cfg.clock() }))
	if r == callback.Returned && fail == nil {
		return now, true
	}
	fail.Report(p.cfg.log)
	if r != callback.Returned {
		p.cfg.log.Warn("time producer: clock did not answer in time, message not sent")
	}
	p.mu.Lock()
	p.stats.ClockFailures++
	p.mu.Unlock()
	return time.Time{}, false
}

// Close stops the periodic messages and waits for the goroutine. It
// removes the write hook the producer installed on the dictionary. It is
// safe to call more than once and from several goroutines.
func (p *Producer) Close() error {
	p.lc.Close()
	p.hooks.remove()
	return nil
}

// Stats returns the counters.
func (p *Producer) Stats() ProducerStats {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stats
}

// Event is a TIME message a [Consumer] received.
type Event struct {
	TimeOfDay
	// Time is the time the message carries, in UTC.
	Time time.Time
	// Received is the frame's receive timestamp, or the time it was
	// processed: Time - Received estimates the local clock's offset.
	Received time.Time
	// LostBefore counts the messages received before this one that the
	// handler did not get (its queue was full; [WithEventQueue]).
	LostBefore uint64 `json:"lostBefore,omitempty"`
}

// ConsumerStats counts what a [Consumer] did.
type ConsumerStats struct {
	Received uint64 `json:"received"`
	Ignored  uint64 `json:"ignored"` // messages while the consume bit is clear
	Invalid  uint64 `json:"invalid"` // malformed frames
	// EventsDropped counts messages the handler did not get: dropped from
	// its full queue, or discarded by Close.
	EventsDropped uint64 `json:"eventsDropped"`
	// HandlerAbandoned counts handlers still running when Close stopped
	// waiting for them.
	HandlerAbandoned uint64 `json:"handlerAbandoned"`
}

// Consumer receives TIME messages and reports them to a handler.
type Consumer struct {
	bus  canopen.Bus
	cfg  config
	lc   lifecycle.Service
	wake chan struct{}

	mu    sync.Mutex
	cob   canopen.COBID
	last  Event
	stats ConsumerStats
	hooks unhook
	q     *deliver.Queue[Event] // the application's handler; nil: none or the library's
}

// NewConsumer returns a TIME consumer. Options: [WithLogger],
// [WithHandler], [WithDictionary], [WithCOBID].
func NewConsumer(bus canopen.Bus, opts ...Option) (*Consumer, error) {
	c := &Consumer{bus: bus, cfg: newConfig(opts), wake: make(chan struct{}, 1)}
	if h := c.cfg.handler; h != nil && !callback.IsLibrary(h) {
		size := c.cfg.queue
		if size <= 0 {
			size = DefaultEventQueue
		}
		c.q = deliver.New("time handler", size, c.cfg.log, func(e Event, lost uint64) {
			e.LostBefore = lost
			h(e)
		})
	}
	c.cob = c.cfg.cob | canopen.COBConsume
	if d := c.cfg.dict; d != nil {
		x, err := d.GetUint(od.IndexCOBIDTime, 0)
		if err != nil {
			return nil, fmt.Errorf("timestamp: COB-ID TIME 0x1012: %w", err)
		}
		c.cob = cobID(x)
		c.hooks.set(installHook(d))
		if c.cfg.cobSet {
			c.cob = c.cfg.cob
		}
	} else if c.cfg.cobSet {
		c.cob = c.cfg.cob | canopen.COBConsume
	}
	return c, nil
}

func (c *Consumer) subscribe() (*canbus.Subscription, canopen.COBID, error) {
	c.mu.Lock()
	cob := c.cob
	c.mu.Unlock()
	flt := cob.Filter()
	flt.Remote = canbus.RemoteDataOnly
	sub, err := c.bus.Subscribe(canbus.WithFilters(canbus.FilterSet{Filters: []canbus.Filter{flt}}), canbus.WithOverflow(canbus.DropOldest))
	if err != nil {
		return nil, 0, fmt.Errorf("timestamp: subscribe: %w", err)
	}
	return sub, cob, nil
}

// Start subscribes to the COB-ID TIME and starts delivering; with a
// dictionary it follows writes of 0x1012 from then on (a new CAN-ID
// re-subscribes).
func (c *Consumer) Start() error {
	return c.lc.Start(func(context.Context) (func(context.Context), error) {
		sub, cob, err := c.subscribe()
		if err != nil {
			return nil, err
		}
		var unwatch func()
		if d := c.cfg.dict; d != nil {
			unwatch = d.Watch(callback.Lib(func(v *od.Variable, data []byte) {
				if v.Index != od.IndexCOBIDTime || v.SubIndex != 0 {
					return
				}
				c.mu.Lock()
				c.cob = cobID(canopen.DecodeUint(data))
				c.mu.Unlock()
				select {
				case c.wake <- struct{}{}:
				default:
				}
			}))
		}
		return func(ctx context.Context) {
			if unwatch != nil {
				defer unwatch()
			}
			c.run(ctx, sub, cob)
		}, nil
	})
}

func (c *Consumer) run(ctx context.Context, sub *canbus.Subscription, cob canopen.COBID) {
	defer func() { _ = sub.Close() }()
	for {
		select {
		case <-ctx.Done():
			return
		case <-sub.Done():
			return
		case <-c.wake:
			c.mu.Lock()
			ncob := c.cob
			c.mu.Unlock()
			if ncob.ID() == cob.ID() && ncob.Extended() == cob.Extended() {
				continue
			}
			nsub, _, err := c.subscribe()
			if err != nil {
				c.cfg.log.Warn("time re-subscribe", "error", err)
				return
			}
			_ = sub.Close()
			sub, cob = nsub, ncob
		case <-sub.Ready():
			// One frame per wake-up: Ready has another while frames remain.
			f, ok := sub.TryReceive()
			if !ok {
				break
			}
			if e, ok := c.receive(&f); ok {
				switch {
				case c.q != nil:
					c.q.Push(e)
				case c.cfg.handler != nil: // the library's (a node's): it queues
					c.cfg.handler(e)
				}
			}
		}
	}
}

// receive processes one frame; ok reports an event to deliver.
func (c *Consumer) receive(f *canbus.Frame) (Event, bool) {
	td, err := ParseFrame(f)
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case !c.cob.Matches(f):
		return Event{}, false
	case err != nil:
		c.stats.Invalid++
		return Event{}, false
	case c.cob&canopen.COBConsume == 0:
		c.stats.Ignored++
		return Event{}, false
	}
	r := f.Timestamp
	if r.IsZero() {
		r = time.Now()
	}
	e := Event{TimeOfDay: td, Time: td.Time(), Received: r}
	c.stats.Received++
	c.last = e
	return e, true
}

// Last returns the last TIME message received; ok is false before the
// first one.
func (c *Consumer) Last() (e Event, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.last, !c.last.Time.IsZero()
}

// Close stops the consumer and waits for it. It removes the write hook
// the consumer installed on the dictionary, and waits at most one second
// for the messages queued for the handler. It is safe to call more than
// once and from several goroutines, and from the handler.
func (c *Consumer) Close() error {
	c.lc.Close()
	c.hooks.remove()
	if c.q != nil {
		c.q.Close(0)
	}
	return nil
}

// Stats returns the counters.
func (c *Consumer) Stats() ConsumerStats {
	c.mu.Lock()
	s := c.stats
	c.mu.Unlock()
	if c.q != nil {
		qs := c.q.Stats()
		s.EventsDropped, s.HandlerAbandoned = qs.Dropped+qs.Discarded, qs.Abandoned
	}
	return s
}

// cobID returns the COB-ID stored in the UNSIGNED32 0x1012; the dictionary
// type-checks it, so the mask only drops bits that cannot be set.
func cobID(x uint64) canopen.COBID { return canopen.COBID(x & 0xFFFFFFFF) }
