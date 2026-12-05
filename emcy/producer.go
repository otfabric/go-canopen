// SPDX-License-Identifier: MIT

package emcy

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/internal/callback"
	"github.com/otfabric/go-canopen/internal/lifecycle"
	"github.com/otfabric/go-canopen/od"
	"github.com/otfabric/go-canopen/timestamp"
)

// Option configures a [Producer] or a [Consumer]. Each option names the
// services it applies to; the others ignore it.
type Option func(*config)

type config struct {
	log       *slog.Logger
	dict      *od.Dictionary
	cob       canopen.COBID
	cobSet    bool
	inhibit   time.Duration
	inhibSet  bool
	history   int
	histSet   bool
	handler   func(Event)
	producers map[canopen.COBID]canopen.NodeID
	fd, brs   bool
	layout    FDLayout
	ldev      uint8
	ciaSpec   uint16
	clock     func() time.Time
	queue     int
}

// DefaultEventQueue is how many events wait at most for the handler of a
// [Consumer] ([WithEventQueue]).
const DefaultEventQueue = 256

// WithEventQueue sets how many events wait at most for the handler of a
// [Consumer] (default [DefaultEventQueue]; a value below 1 is 1). An
// event that finds the queue full replaces the oldest waiting one, which
// is counted (ConsumerStats.EventsDropped) and announced with the next
// event the handler gets (Event.LostBefore).
func WithEventQueue(n int) Option { return func(c *config) { c.queue = max(n, 1) } }

func (c *config) queueSize() int {
	if c.queue <= 0 {
		return DefaultEventQueue
	}
	return c.queue
}

func newConfig(opts []Option) config {
	c := config{log: discard, history: 8}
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

// WithLogger logs service events to l (both services). The default logs
// nothing.
func WithLogger(l *slog.Logger) Option { return func(c *config) { c.log = l } }

// WithDictionary makes a [Producer] use a node's object dictionary: the
// COB-ID EMCY (0x1014) and the inhibit time (0x1015) are read from it and
// followed when written, the error register 0x1001 and, when the object
// exists, the pre-defined error field 0x1003 are kept up to date. The
// write hooks it installs refuse a new CAN-ID in 0x1014 while the COB-ID
// is valid, and any value but 0 in 0x1003:0 (writing 0 clears the error
// history), with [canopen.AbortInvalidValue].
func WithDictionary(d *od.Dictionary) Option { return func(c *config) { c.dict = d } }

// WithCOBID sets the COB-ID of a [Producer] (default 0x80 + node-ID, or
// 0x1014 with a dictionary). A COB-ID with [canopen.COBInvalid] set
// disables the transmission; errors are still recorded.
func WithCOBID(cob canopen.COBID) Option { return func(c *config) { c.cob, c.cobSet = cob, true } }

// WithInhibit sets the inhibit time of a [Producer]: the minimum time
// between two emergency messages (default 0, or 0x1015 with a
// dictionary). Messages raised within it are queued and sent later.
func WithInhibit(d time.Duration) Option { return func(c *config) { c.inhibit, c.inhibSet = d, true } }

// WithHistory sets the length of the error history of a [Producer]
// without a 0x1003 object (default 8).
func WithHistory(n int) Option { return func(c *config) { c.history, c.histSet = n, true } }

// WithHandler calls h for every emergency message a [Consumer] receives,
// in order, one call at a time, on a goroutine of the consumer's own:
// never on the goroutine receiving the messages, which goes on while h
// runs (the messages wait in a bounded queue, [WithEventQueue]; a message
// lost on the way is announced with the next one, Event.LostBefore). The
// event is the handler's own (its FD message is a copy). The handler may
// call the consumer's methods, and [Consumer.Close], which then returns
// at once. Close waits at most one second for the
// queued messages; past it a handler still running is left running and
// counted (ConsumerStats.HandlerAbandoned). A handler that does not
// return normally is logged with its stack, and the next message is
// delivered.
func WithHandler(h func(Event)) Option { return func(c *config) { c.handler = h } }

// WithProducer makes a [Consumer] receive the emergency messages of a node
// sent on a COB-ID (repeatable). Without it a consumer receives the
// predefined identifiers 0x081..0x0FF of all nodes.
func WithProducer(node canopen.NodeID, cob canopen.COBID) Option {
	return func(c *config) {
		if c.producers == nil {
			c.producers = map[canopen.COBID]canopen.NodeID{}
		}
		c.producers[cob&^canopen.COBInvalid] = node
	}
}

// WithFD selects CANopen FD (CiA 1301). A [Producer] sends 20-byte CAN
// FD emergency messages ([FDMessage]; bit rate switching when brs is
// true) built from the classical fields and the [WithFDInfo] and
// [WithFDClock] values; a [Consumer] also accepts CAN FD frames and
// reports CANopen FD messages in [Event.FD] (without the option it counts
// CAN FD frames as invalid).
func WithFD(brs bool) Option { return func(c *config) { c.fd, c.brs = true, brs } }

// WithFDLayout selects the CANopen FD emergency layout (both services;
// default [FDLayoutCiA]).
func WithFDLayout(l FDLayout) Option { return func(c *config) { c.layout = l } }

// WithFDInfo sets the logical device number and the CiA specification
// number a CANopen FD [Producer] puts into its messages (default 0 and
// 0).
func WithFDInfo(logicalDevice uint8, ciaSpec uint16) Option {
	return func(c *config) { c.ldev, c.ciaSpec = logicalDevice, ciaSpec }
}

// WithFDClock sets the clock whose time a CANopen FD [Producer] puts into
// its messages (TIME_OF_DAY; default: none, the field is 0). A time
// outside the TIME_OF_DAY range is sent as 0. The clock runs on a
// goroutine of its own, at most one call at a time: one that does not
// return normally or within [DefaultClockTimeout] gives time 0 and is
// counted (ProducerStats.ClockFailures).
func WithFDClock(now func() time.Time) Option { return func(c *config) { c.clock = now } }

// maxQueue bounds the messages waiting for the inhibit time.
const maxQueue = 256

// ProducerStats counts what a [Producer] did.
type ProducerStats struct {
	Sent       uint64 `json:"sent"`       // messages transmitted
	Queued     uint64 `json:"queued"`     // messages delayed by the inhibit time
	Suppressed uint64 `json:"suppressed"` // messages not sent: COB-ID invalid
	Dropped    uint64 `json:"dropped"`    // messages lost: queue full, or pending at Close
	Errors     uint64 `json:"errors"`     // send failures
	// ClockFailures counts the calls of the clock of [WithFDClock] that
	// did not return normally, took longer than [DefaultClockTimeout], or
	// were not made because an earlier one still ran: the message carries
	// time 0.
	ClockFailures uint64 `json:"clockFailures"`
}

// DefaultClockTimeout is how long a [Producer] waits for the clock of
// [WithFDClock].
const DefaultClockTimeout = 10 * time.Millisecond

// Producer is a node's emergency producer (CiA 301 7.2.7). It keeps the
// set of active errors and the error register derived from it, records
// every raised error in the error history (newest first), and sends
// emergency messages: one per newly raised error and an error reset
// (code 0x0000) when the last active error is cleared.
//
// Consecutive messages are at least the inhibit time apart; messages that
// come sooner are queued in order and sent when the inhibit time has
// passed (up to 256 queued messages; Start runs the queue). Without an
// inhibit time and with an empty queue, messages are sent synchronously
// by the calling goroutine.
type Producer struct {
	bus  canopen.Bus
	cfg  config
	lc   lifecycle.Service
	wake chan struct{}

	syncMu  sync.Mutex // orders dictionary updates
	mu      sync.Mutex
	node    canopen.NodeID
	cob     canopen.COBID
	inh     time.Duration
	last    time.Time
	queue   []outMsg
	closed  bool // Close was called: nothing more is sent or queued
	started bool // Start ran: the goroutine drops the queue at Close
	active  map[uint16]ErrorRegister
	hist    []uint32
	histN   int
	dictH   bool // the dictionary has 0x1003
	stats   ProducerStats
	unhook  []func() // removes the dictionary hooks
	clock   callback.Slot
}

// NewProducer returns the emergency producer of a node. Options:
// [WithLogger], [WithDictionary], [WithCOBID], [WithInhibit],
// [WithHistory], [WithFD], [WithFDLayout], [WithFDInfo], [WithFDClock].
func NewProducer(bus canopen.Bus, node canopen.NodeID, opts ...Option) (*Producer, error) {
	if err := node.Check(); err != nil {
		return nil, err
	}
	p := &Producer{bus: bus, cfg: newConfig(opts), node: node, wake: make(chan struct{}, 1), active: map[uint16]ErrorRegister{}}
	p.cob = canopen.NewCOBID(canopen.FuncEMCY + canbus.ID(node))
	p.histN = p.cfg.history
	if d := p.cfg.dict; d != nil {
		cob, err := d.GetUint(od.IndexCOBIDEmcy, 0)
		if err != nil {
			return nil, fmt.Errorf("emcy: COB-ID EMCY 0x1014: %w", err)
		}
		c, ok := cobidOf(cob)
		if !ok {
			return nil, fmt.Errorf("emcy: COB-ID EMCY 0x1014 0x%X: %w", cob, canopen.AbortInvalidValue)
		}
		p.cob = c
		if v, err := d.GetUint(od.IndexInhibitEmcy, 0); err == nil {
			p.inh = inhibitDuration(v)
		}
		if o := d.Object(od.IndexErrorField); o != nil {
			p.dictH, p.histN = true, len(o.Subs)-1
		}
		p.unhook = append(p.unhook, d.OnWrite(od.IndexCOBIDEmcy, 0, func(_ *od.Variable, data []byte) error {
			x, _ := d.GetUint(od.IndexCOBIDEmcy, 0)
			cur, _ := cobidOf(x)
			nw, ok := cobidOf(canopen.DecodeUint(data))
			if !ok {
				return canopen.AbortInvalidValue
			}
			if cur.Valid() && nw.Valid() && (cur.ID() != nw.ID() || cur.Extended() != nw.Extended()) {
				return canopen.AbortInvalidValue
			}
			return nil
		}))
		if p.dictH {
			p.unhook = append(p.unhook, d.OnWrite(od.IndexErrorField, 0, func(_ *od.Variable, data []byte) error {
				if canopen.DecodeUint(data) != 0 {
					return canopen.AbortInvalidValue
				}
				p.mu.Lock()
				p.hist = nil
				p.mu.Unlock()
				p.syncDict()
				return nil
			}))
		}
	}
	if p.cfg.cobSet {
		p.cob = p.cfg.cob
	}
	if p.cfg.inhibSet {
		p.inh = max(p.cfg.inhibit, 0)
	}
	if p.histN < 0 || p.histN > 254 {
		p.removeHooks()
		return nil, fmt.Errorf("emcy: history length %d out of range 0..254", p.histN)
	}
	p.syncDict()
	return p, nil
}

// Start runs the inhibit queue; with a dictionary it follows writes of
// 0x1014 and 0x1015 from then on.
func (p *Producer) Start() error {
	return p.lc.Start(func(context.Context) (func(context.Context), error) {
		var unwatch func()
		if d := p.cfg.dict; d != nil {
			unwatch = d.Watch(callback.Lib(func(v *od.Variable, data []byte) {
				switch {
				case v.Index == od.IndexCOBIDEmcy && v.SubIndex == 0:
					if cob, ok := cobidOf(canopen.DecodeUint(data)); ok {
						p.SetCOBID(cob)
					}
				case v.Index == od.IndexInhibitEmcy && v.SubIndex == 0:
					p.SetInhibit(inhibitDuration(canopen.DecodeUint(data)))
				}
			}))
		}
		p.mu.Lock()
		p.started = true
		p.mu.Unlock()
		return func(ctx context.Context) {
			if unwatch != nil {
				defer unwatch()
			}
			p.run(ctx)
		}, nil
	})
}

func (p *Producer) run(ctx context.Context) {
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	for {
		p.mu.Lock()
		var (
			m    outMsg
			send bool
			wait = time.Hour
		)
		if len(p.queue) > 0 {
			if d := time.Until(p.last.Add(p.inh)); d > 0 {
				wait = d
			} else {
				m, send = p.queue[0], true
				p.queue = p.queue[1:]
				p.last = time.Now()
			}
		}
		cob := p.cob
		p.mu.Unlock()
		if send {
			_ = p.transmit(ctx, cob, m)
			continue
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(wait)
		select {
		case <-ctx.Done():
			p.mu.Lock()
			p.stats.Dropped += uint64(len(p.queue))
			p.queue = nil
			p.mu.Unlock()
			return
		case <-p.wake:
		case <-timer.C:
		}
	}
}

// outMsg is a queued message: classical, or CANopen FD when fd is set.
type outMsg struct {
	m  Message
	fd *FDMessage
}

func (o outMsg) String() string {
	if o.fd != nil {
		return o.fd.String()
	}
	return o.m.String()
}

// frame returns the frame of a message: CANopen FD when the producer is
// configured so ([WithFD]) or the message is one.
func (p *Producer) frame(cob canopen.COBID, o outMsg) canbus.Frame {
	if o.fd == nil && !p.cfg.fd {
		return o.m.Frame(cob)
	}
	fm := o.fd
	if fm == nil {
		fm = &FDMessage{LogicalDevice: p.cfg.ldev, CiASpec: p.cfg.ciaSpec, Code: o.m.Code, Register: o.m.Register, Specific: o.m.MSEF}
		if clock := p.cfg.clock; clock != nil {
			// The clock is the application's: when it does not return
			// normally or in time the time is 0.
			var now time.Time
			fail, r := p.clock.Call(context.Background(), DefaultClockTimeout, "clock", callback.Func(func() { now = clock() }))
			if r == callback.Returned && fail == nil {
				fm.Time, _ = timestamp.FromTime(now)
			} else {
				fail.Report(p.cfg.log)
				p.mu.Lock()
				p.stats.ClockFailures++
				p.mu.Unlock()
			}
		}
	}
	return fm.Frame(cob, p.cfg.brs, p.cfg.layout)
}

// transmit sends one message on cob.
func (p *Producer) transmit(ctx context.Context, cob canopen.COBID, m outMsg) error {
	if !cob.Valid() {
		p.mu.Lock()
		p.stats.Suppressed++
		p.mu.Unlock()
		return nil
	}
	f := p.frame(cob, m)
	sctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	err := p.bus.Send(sctx, &f)
	p.mu.Lock()
	if err != nil {
		p.stats.Errors++
	} else {
		p.stats.Sent++
	}
	p.mu.Unlock()
	if err != nil {
		p.cfg.log.Warn("emcy send", "node", int(p.node), "error", err)
		return fmt.Errorf("emcy: send: %w", err)
	}
	p.cfg.log.Debug("emcy sent", "node", int(p.node), "message", m.String())
	return nil
}

// Send sends an emergency message as it is, without changing the active
// errors, the register or the history. It is queued when the inhibit time
// has not passed since the previous message, and sent at once (returning
// the bus error) otherwise. A COB-ID with the invalid bit set suppresses
// it. A producer made [WithFD] sends it as a CANopen FD message. After
// Close it fails with [canopen.ErrClosed], as [Producer.SendFD],
// [Producer.Raise], [Producer.Clear] and [Producer.ClearAll] do: nothing
// is sent, queued or recorded.
func (p *Producer) Send(ctx context.Context, m Message) error {
	return p.send(ctx, outMsg{m: m})
}

// SendFD sends a CANopen FD emergency message as it is (in a CAN FD
// frame, whether or not the producer was made [WithFD]), as [Producer.Send]
// does.
func (p *Producer) SendFD(ctx context.Context, m FDMessage) error {
	return p.send(ctx, outMsg{m: m.Message(), fd: &m})
}

func (p *Producer) send(ctx context.Context, m outMsg) error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return canopen.ErrClosed
	}
	if !p.cob.Valid() {
		p.stats.Suppressed++
		p.mu.Unlock()
		return nil
	}
	now := time.Now()
	if len(p.queue) > 0 || (p.inh > 0 && !p.last.IsZero() && now.Before(p.last.Add(p.inh))) {
		if len(p.queue) >= maxQueue {
			p.stats.Dropped++
			p.mu.Unlock()
			return fmt.Errorf("%w: emergency queue full", canopen.ErrBusy)
		}
		p.queue = append(p.queue, m)
		p.stats.Queued++
		p.mu.Unlock()
		select {
		case p.wake <- struct{}{}:
		default:
		}
		return nil
	}
	p.last = now
	cob := p.cob
	p.mu.Unlock()
	return p.transmit(ctx, cob, m)
}

// registerLocked returns the error register of the active errors.
func (p *Producer) registerLocked() ErrorRegister {
	var r ErrorRegister
	for _, b := range p.active {
		r |= b
	}
	if len(p.active) > 0 {
		r |= RegGeneric
	}
	return r &^ RegReserved
}

// Raise records an error and sends its emergency message: the error
// becomes active, the register (0x1001) includes reg and the generic bit,
// and the code is added to the history (0x1003, newest at sub-index 1;
// the upper 16 bits of an entry, manufacturer-specific additional
// information, are 0). Raising an error that is already active only adds
// reg to its register bits: no message, no history entry. Code 0x0000 is
// refused.
func (p *Producer) Raise(ctx context.Context, code uint16, reg ErrorRegister, msef [5]byte) error {
	if code == CodeNoError {
		return fmt.Errorf("emcy: cannot raise error code 0x0000")
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return canopen.ErrClosed
	}
	old, dup := p.active[code]
	p.active[code] = old | reg
	r := p.registerLocked()
	if !dup && p.histN > 0 {
		p.hist = slices.Insert(p.hist, 0, uint32(code))
		if len(p.hist) > p.histN {
			p.hist = p.hist[:p.histN]
		}
	}
	p.mu.Unlock()
	p.syncDict()
	if dup {
		return nil
	}
	p.cfg.log.Info("emcy raise", "node", int(p.node), "code", fmt.Sprintf("0x%04X", code), "text", CodeText(code))
	return p.Send(ctx, Message{Code: code, Register: r, MSEF: msef})
}

// Clear deactivates an error. When no error remains active it sends the
// error reset message (code 0x0000, register 0); otherwise it only
// updates the register. Clearing an error that is not active does
// nothing.
func (p *Producer) Clear(ctx context.Context, code uint16) error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return canopen.ErrClosed
	}
	if _, ok := p.active[code]; !ok {
		p.mu.Unlock()
		return nil
	}
	delete(p.active, code)
	r, none := p.registerLocked(), len(p.active) == 0
	p.mu.Unlock()
	p.syncDict()
	if !none {
		return nil
	}
	return p.Send(ctx, Message{Code: CodeNoError, Register: r})
}

// ClearAll deactivates every error and sends the error reset message when
// any was active.
func (p *Producer) ClearAll(ctx context.Context) error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return canopen.ErrClosed
	}
	n := len(p.active)
	clear(p.active)
	p.mu.Unlock()
	if n == 0 {
		return nil
	}
	p.syncDict()
	return p.Send(ctx, Message{Code: CodeNoError})
}

// ClearHistory empties the error history, as writing 0 to 0x1003:0
// does.
func (p *Producer) ClearHistory() {
	p.mu.Lock()
	p.hist = nil
	p.mu.Unlock()
	p.syncDict()
}

// syncDict writes the register and the history to the dictionary.
func (p *Producer) syncDict() {
	d := p.cfg.dict
	if d == nil {
		return
	}
	p.syncMu.Lock()
	defer p.syncMu.Unlock()
	p.mu.Lock()
	reg, hist, dictH, n := p.registerLocked(), slices.Clone(p.hist), p.dictH, p.histN
	p.mu.Unlock()
	setIfChanged(d, od.IndexErrorRegister, 0, uint64(reg))
	if !dictH {
		return
	}
	for i := 1; i <= n; i++ {
		var v uint64
		if i <= len(hist) {
			v = uint64(hist[i-1])
		}
		setIfChanged(d, od.IndexErrorField, uint8(i), v)
	}
	setIfChanged(d, od.IndexErrorField, 0, uint64(len(hist)))
}

func setIfChanged(d *od.Dictionary, index uint16, sub uint8, v uint64) {
	if cur, err := d.GetUint(index, sub); err == nil && cur == v {
		return
	}
	_ = d.SetUint(index, sub, v)
}

// SetCOBID changes the COB-ID; the invalid bit stops the transmission.
func (p *Producer) SetCOBID(cob canopen.COBID) {
	p.mu.Lock()
	p.cob = cob
	p.mu.Unlock()
}

// SetInhibit changes the inhibit time.
func (p *Producer) SetInhibit(d time.Duration) {
	p.mu.Lock()
	p.inh = max(d, 0)
	p.mu.Unlock()
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// Register returns the error register.
func (p *Producer) Register() ErrorRegister {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.registerLocked()
}

// Active returns the active error codes in ascending order.
func (p *Producer) Active() []uint16 {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]uint16, 0, len(p.active))
	for c := range p.active {
		out = append(out, c)
	}
	slices.Sort(out)
	return out
}

// History returns the error history, newest first (the entries of 0x1003
// from sub-index 1).
func (p *Producer) History() []uint32 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.hist)
}

// Close stops the queue and waits for it; queued messages are dropped
// and counted in [ProducerStats.Dropped]. It removes the write hooks the
// producer installed on the dictionary. It is safe to call more than
// once and from several goroutines.
func (p *Producer) Close() error {
	p.mu.Lock()
	p.closed = true
	// Messages queued on a producer that was never started.
	if !p.started {
		p.stats.Dropped += uint64(len(p.queue))
		p.queue = nil
	}
	p.mu.Unlock()
	p.lc.Close()
	p.removeHooks()
	return nil
}

// removeHooks removes the dictionary hooks; later calls do nothing.
func (p *Producer) removeHooks() {
	p.mu.Lock()
	hs := p.unhook
	p.unhook = nil
	p.mu.Unlock()
	for _, rm := range hs {
		rm()
	}
}

// Stats returns the counters.
func (p *Producer) Stats() ProducerStats {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stats
}
