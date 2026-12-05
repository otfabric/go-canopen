// SPDX-License-Identifier: MIT

package pdo

import (
	"bytes"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/internal/callback"
	"github.com/otfabric/go-canopen/internal/deliver"
	"github.com/otfabric/go-canopen/od"
)

// RPDOStats counts what an [RPDO] did.
type RPDOStats struct {
	Received    uint64 `json:"received"`    // PDOs received while enabled and active
	Applied     uint64 `json:"applied"`     // PDOs written to the dictionary
	Ignored     uint64 `json:"ignored"`     // PDOs received while disabled or inactive
	Short       uint64 `json:"short"`       // PDOs shorter than the mapping, discarded
	Long        uint64 `json:"long"`        // PDOs longer than the mapping, used
	Overwritten uint64 `json:"overwritten"` // synchronous PDOs replaced by a newer one before the SYNC
	WriteErrors uint64 `json:"writeErrors"` // mapped objects the dictionary refused
	Timeouts    uint64 `json:"timeouts"`    // deadline monitoring expiries
	// OutsideWindow counts synchronous PDOs discarded because they arrived
	// after the synchronous window (0x1007) of the last SYNC had closed.
	OutsideWindow uint64 `json:"outsideWindow"`
	// Busy counts PDOs not applied because another access of the PDO's
	// mapped objects was in progress (a write hook or watcher of the
	// previous PDO, which then delivered this PDO by calling the RPDO's
	// SYNC processing, for one).
	Busy uint64 `json:"busy"`
	// Dropped counts frames lost before the RPDO received them, as the bus
	// reports them with the next frame (canbus.Frame.LostBefore): the
	// subscription's full queue (the oldest frames are dropped) and the
	// transport's drops, which may include frames of other identifiers.
	Dropped uint64 `json:"dropped"`
	// Coalesced counts PDOs not written because a newer one arrived (or a
	// newer SYNC applied one) while the RPDO's writes were still busy with
	// an earlier one: the dictionary gets the latest.
	Coalesced uint64 `json:"coalesced"`
	// EventsDropped counts receive and error events dropped from the
	// handlers' queue ([WithEventQueue]).
	EventsDropped uint64 `json:"eventsDropped"`
	// HandlerAbandoned counts handlers still running when Close stopped
	// waiting for them, and write hooks Close abandoned.
	HandlerAbandoned uint64 `json:"handlerAbandoned"`
	// ClockTimeouts counts the calls of the clock of [WithClock] that took
	// too long or were not made because one still ran.
	ClockTimeouts uint64 `json:"clockTimeouts"`
}

// RPDO is a receive PDO of a device: it reads its parameters from the
// communication (0x1400+n-1) and mapping (0x1600+n-1) objects of a
// dictionary, follows their changes, and writes the values of received
// PDOs to the mapped objects with remote writes (so the dictionary's
// write hooks, limits and watchers apply; a refused object is counted and
// the others are still written). Dummy entries skip their bits.
//
// Event-driven RPDOs (254, 255) are written when they arrive. Synchronous
// ones (0..240) are buffered and written on the next SYNC ([RPDO.OnSync]);
// a newer PDO before the SYNC replaces the buffered one. With a
// synchronous window (object 0x1007, µs, of the dictionary) a synchronous
// PDO that arrives after the window of the last SYNC has closed is
// discarded until the next SYNC, as CiA 301 describes object 0x1007 (and
// device manuals quoting it, e.g. Nanotec's "RxPDOs are rejected until
// the next SYNC"); it is counted in [RPDOStats.OutsideWindow]. Before the
// first SYNC there is no window. CANopenNode does not check the window
// for RPDOs (CO_PDO.c ignores it): this is a deliberate difference. The
// discarded PDO still counts as received for deadline monitoring and the
// length check.
//
// A CANopen FD RPDO ([WithFD]) takes mappings of up to 512 bits; frames
// padded to the next CAN FD length are not "too long".
//
// A PDO shorter than the mapping is discarded and reported with EMCY code
// 0x8210; a longer one is used (its first bytes) and reported with 0x8220,
// as CANopenNode does (CiA 301 only requires reporting it). The event
// timer is the deadline monitor: when it is non-zero, the time between two
// PDOs is monitored from the first PDO received after the RPDO was
// enabled or reconfigured, and an expiry is reported once with 0x8250.
// Errors go to the [WithErrorHandler] function, which also learns when
// they are resolved.
type RPDO struct {
	base

	buf     []byte // synchronous: the PDO waiting for the SYNC
	lastRx  time.Time
	armed   bool   // deadline monitoring running
	missed  bool   // deadline missed, reported
	lenErr  uint16 // active length error code
	pending []ErrorEvent
	winEnd  time.Time // end of the synchronous window of the last SYNC; zero: none
	acc     access    // the writes of a received PDO
	errs    []error   // their errors (while acc is reserved)

	// The hand-over to the goroutine that writes the dictionary: the
	// latest PDO to write (nil: none) and its mapping.
	next     []byte
	nextMap  Mapping
	applyNow chan struct{}

	lostTotal atomic.Uint64 // PDOs lost: dropped, coalesced, busy
	rxQ       *deliver.Queue[rxItem]
	errQ      *deliver.Queue[ErrorEvent]
	libErr    bool // the error handler is the library's: called inline
	lastCum   uint64

	st struct {
		received, applied, ignored, short, long, overwritten, writeErrors, timeouts, outsideWindow, busy atomic.Uint64
		dropped, coalesced, abandoned                                                                    atomic.Uint64
	}
}

// rxItem is a receive event and the PDOs lost up to it.
type rxItem struct {
	ev  ReceiveEvent
	cum uint64
}

// NewRPDO returns RPDO n (1..512) of a device with the dictionary d. It
// installs the reconfiguration rules ([Protect]). Call Start, and
// SetEnabled(true) when the node is NMT operational.
func NewRPDO(bus canopen.Bus, d *od.Dictionary, n int, opts ...Option) (*RPDO, error) {
	r := &RPDO{}
	if err := r.init(bus, d, false, n, opts); err != nil {
		return nil, err
	}
	r.remote = canbus.RemoteDataOnly
	r.reset = r.resetLocked
	r.wantSub = func() bool { return r.active }
	// The latest PDO matters: a full subscription drops the oldest frames.
	r.subOpts = []canbus.SubscribeOption{canbus.WithOverflow(canbus.DropOldest)}
	r.applyNow = make(chan struct{}, 1)
	r.aux = r.applier
	if h := r.opt.onError; h != nil {
		if callback.IsLibrary(h) {
			r.libErr = true
		} else {
			r.errQ = deliver.New("error handler", r.opt.queueSize(), r.log, func(ev ErrorEvent, lost uint64) {
				ev.LostBefore = lost
				h(ev)
			})
		}
	}
	if onRx, onEv := r.opt.onRx, r.opt.onRxEv; onRx != nil || onEv != nil {
		r.rxQ = deliver.New("receive handler", r.opt.queueSize(), r.log, func(it rxItem, lost uint64) {
			ev := it.ev
			ev.LostBefore = it.cum - r.lastCum + lost
			r.lastCum = it.cum
			if onRx != nil {
				data := ev.Data
				if onEv != nil {
					data = bytes.Clone(data)
				}
				onRx(data)
			}
			if onEv != nil {
				onEv(ev)
			}
		})
	}
	r.closeQueues = func() {
		if r.rxQ != nil {
			r.rxQ.Close(0)
		}
		if r.errQ != nil {
			r.errQ.Close(0)
		}
	}
	r.mu.Lock()
	r.reloadLocked()
	r.mu.Unlock()
	return r, nil
}

// Number returns the RPDO number.
func (r *RPDO) Number() int { return r.n }

// Start subscribes to the COB-ID and starts the service goroutines.
func (r *RPDO) Start() error { return r.start(r.run) }

// Close disables the RPDO, stops the service and waits for its
// goroutines: a buffered synchronous PDO is dropped, and nothing is
// written to the dictionary after it (a write hook still running is
// abandoned: it goes on on its own goroutine, the dictionary refuses its
// writes, and it is counted in RPDOStats.HandlerAbandoned). It then waits
// at most one second for the queued events of the handlers. It is safe to
// call more than once and from several goroutines, and from a hook or
// handler of the RPDO, which it then does not wait for.
func (r *RPDO) Close() error { return r.close() }

// Config returns the current configuration.
func (r *RPDO) Config() Config { return r.config() }

// SetEnabled enables (NMT operational) or disables the RPDO. Disabling
// drops a buffered synchronous PDO and stops deadline monitoring.
func (r *RPDO) SetEnabled(on bool) { r.setEnabled(on, nil) }

// Stats returns a snapshot of the counters.
func (r *RPDO) Stats() RPDOStats {
	st := RPDOStats{
		Received: r.st.received.Load(), Applied: r.st.applied.Load(), Ignored: r.st.ignored.Load(),
		Short: r.st.short.Load(), Long: r.st.long.Load(), Overwritten: r.st.overwritten.Load(),
		WriteErrors: r.st.writeErrors.Load(), Timeouts: r.st.timeouts.Load(),
		OutsideWindow: r.st.outsideWindow.Load(), Busy: r.st.busy.Load(),
		Dropped: r.st.dropped.Load(), Coalesced: r.st.coalesced.Load(),
		HandlerAbandoned: r.st.abandoned.Load(), ClockTimeouts: r.opt.clockTimeouts(),
	}
	var qs [2]deliver.Stats
	if r.rxQ != nil {
		qs[0] = r.rxQ.Stats()
	}
	if r.errQ != nil {
		qs[1] = r.errQ.Stats()
	}
	for _, q := range qs {
		st.EventsDropped += q.Dropped + q.Discarded
		st.HandlerAbandoned += q.Abandoned
	}
	return st
}

func (r *RPDO) resetLocked() {
	r.buf = nil
	r.next = nil
	r.armed, r.missed = false, false
	r.lenErr = 0
	r.winEnd = time.Time{}
}

// OnSync applies a buffered synchronous PDO, from the calling goroutine,
// and opens the synchronous window the dictionary's 0x1007 defines. A
// SYNC consumer serving several PDOs uses [RPDO.QueueSync] instead.
func (r *RPDO) OnSync(counter uint8) { r.OnSyncWindow(counter, r.windowEnd()) }

// OnSyncWindow processes a SYNC as [RPDO.OnSync] does, with the end of its
// synchronous window given (a syncobj.Event's WindowEnd; the zero time:
// no window). Synchronous PDOs received after windowEnd are discarded
// until the next SYNC.
func (r *RPDO) OnSyncWindow(_ uint8, windowEnd time.Time) {
	r.mu.Lock()
	data, m := r.buf, r.cfg.Mapping
	r.buf = nil
	if r.enabled {
		r.winEnd = windowEnd
	}
	ok := r.enabled && r.active && r.cfg.TransmissionType.Synchronous()
	r.mu.Unlock()
	if ok && data != nil {
		r.apply(m, data)
	}
}

// QueueSync processes a SYNC as [RPDO.OnSyncWindow] does, but never runs
// the application's code on the caller (a SYNC consumer serving every PDO
// of a node): when the mapped objects have a write hook or watcher of the
// application, the buffered PDO is written to the dictionary on the
// RPDO's own goroutine, so that a slow hook delays this RPDO only;
// otherwise it is written at once. A PDO still waiting to be written when
// the next one is handed over is replaced and counted
// (RPDOStats.Coalesced).
func (r *RPDO) QueueSync(_ uint8, windowEnd time.Time) {
	r.mu.Lock()
	data, m := r.buf, r.cfg.Mapping
	r.buf = nil
	if r.enabled {
		r.winEnd = windowEnd
	}
	ok := r.enabled && r.active && !r.closed && r.cfg.TransmissionType.Synchronous() && data != nil
	if ok && r.runsApp(m, false) {
		r.handOffLocked(m, data)
		ok = false
	}
	r.mu.Unlock()
	if ok {
		r.apply(m, data)
	}
}

// handOffLocked gives a PDO to the goroutine that writes the dictionary,
// replacing one still waiting (counted). mu held.
func (r *RPDO) handOffLocked(m Mapping, data []byte) {
	if r.next != nil {
		r.st.coalesced.Add(1)
		r.lostTotal.Add(1)
	}
	r.next, r.nextMap = data, m
	select {
	case r.applyNow <- struct{}{}:
	default:
	}
}

// applier is the goroutine that writes received PDOs to the dictionary:
// the dictionary's write hooks and watchers run here, never on the
// goroutine that receives the PDOs and monitors their deadline.
func (r *RPDO) applier() {
	for {
		select {
		case <-r.ctx.Done():
			return
		case <-r.applyNow:
		}
		for r.ctx.Err() == nil {
			r.mu.Lock()
			data, m := r.next, r.nextMap
			r.next = nil
			r.mu.Unlock()
			if data == nil {
				break
			}
			r.apply(m, data)
		}
	}
}

// apply writes PDO data to the mapped objects.
func (r *RPDO) apply(m Mapping, data []byte) {
	vals, err := unpack(m, data, r.opt.maxBits())
	if err != nil {
		return
	}
	// The writes run the dictionary's write hooks and watchers, which
	// are the application's code. Another access in progress keeps the
	// reservation: this PDO is not applied.
	if !r.acc.reserve() {
		r.st.busy.Add(1)
		r.lostTotal.Add(1)
		return
	}
	failed, abandoned := r.writeReserved(m, vals)
	if abandoned {
		r.st.abandoned.Add(1)
		return
	}
	for _, f := range failed {
		r.st.writeErrors.Add(1)
		r.log.Debug("write mapped object", "object", m[f.i], "err", f.err)
	}
	r.st.applied.Add(1)
	if r.rxQ != nil {
		r.rxQ.Push(rxItem{ev: ReceiveEvent{PDO: r.n, Data: data}, cum: r.lostTotal.Load()})
	}
}

// writeReserved runs the writes with the reservation held and releases
// it; it returns the objects the dictionary refused, or nil, so that
// their errors are logged after the release. When Close abandoned a write
// hook, it reports abandoned and keeps the reservation (the RPDO is
// closed).
func (r *RPDO) writeReserved(m Mapping, vals [][]byte) (failed []writeFailure, abandoned bool) {
	a := &r.acc
	if cap(r.errs) < len(m) {
		r.errs = make([]error, len(m))
	}
	errs := r.errs[:len(m)]
	clear(errs)
	a.log, a.d = r.log, r.d
	if a.run(r.ctx, m, vals, errs, false) {
		return nil, true
	}
	for i, err := range errs {
		if err != nil {
			failed = append(failed, writeFailure{i, err})
		}
	}
	a.release()
	return failed, false
}

// writeFailure is a mapped object (by position) the dictionary refused.
type writeFailure struct {
	i   int
	err error
}

// run is the service goroutine: it receives the PDOs and monitors their
// deadline; it runs no code of the application but the clock of
// WithClock, bounded.
func (r *RPDO) run() {
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	for {
		at := r.check()
		f, got, stop := r.wait(timer, at)
		if stop {
			return
		}
		if got {
			r.onFrame(&f)
		}
		r.report()
	}
}

// onFrame handles a received frame: the gap the bus reports before it,
// then the frame.
func (r *RPDO) onFrame(f *canbus.Frame) {
	r.countLost(f.LostBefore)
	r.receive(f)
}

// countLost counts the frames the bus lost before a received one (its
// LostBefore): the next receive event announces them.
func (r *RPDO) countLost(n uint64) {
	if n > 0 {
		r.st.dropped.Add(n)
		r.lostTotal.Add(n)
	}
}

// check detects a missed deadline and returns when to look again.
func (r *RPDO) check() time.Time {
	r.mu.Lock()
	var at time.Time
	if et := r.cfg.EventTimer; et > 0 && r.armed && !r.missed && r.enabled && r.active {
		at = r.lastRx.Add(time.Duration(et) * time.Millisecond)
		if !time.Now().Before(at) {
			r.missed = true
			at = time.Time{}
			r.st.timeouts.Add(1)
			r.pending = append(r.pending, ErrorEvent{PDO: r.n, Code: EMCYRPDOTimeout, Active: true,
				Err: fmt.Errorf("pdo: RPDO%d: no PDO within the event timer of %d ms", r.n, et)})
		}
	}
	r.mu.Unlock()
	r.report()
	return at
}

// report delivers the pending error events: to the library's handler
// (the node's) at once, to the application's through its queue.
func (r *RPDO) report() {
	r.mu.Lock()
	evs := r.pending
	r.pending = nil
	r.mu.Unlock()
	for _, ev := range evs {
		switch {
		case r.libErr:
			callback.Do(r.log, "error handler", func() { r.opt.onError(ev) })
		case r.errQ != nil:
			r.errQ.Push(ev)
		}
	}
}

// receive handles a PDO.
func (r *RPDO) receive(f *canbus.Frame) {
	// The clock is read without the lock, and only for a synchronous PDO
	// in a window.
	r.mu.Lock()
	end := r.winEnd
	inWindow := r.cfg.TransmissionType.Synchronous() && !end.IsZero()
	r.mu.Unlock()
	var now time.Time
	if inWindow {
		now = r.opt.clock()
	}
	r.mu.Lock()
	cfg := r.cfg
	if f.IsRemote() || !cfg.COBID.Matches(f) {
		r.mu.Unlock()
		return
	}
	if !r.enabled || !r.active {
		r.mu.Unlock()
		r.st.ignored.Add(1)
		return
	}
	r.st.received.Add(1)
	data := append([]byte(nil), f.Payload()...)
	need := cfg.Mapping.Len()
	most := need
	if r.opt.fd {
		most = canbus.RoundUpFDLen(need)
	}
	code := uint16(0)
	switch {
	case len(data) < need:
		code = EMCYPDOLength
		r.st.short.Add(1)
	case len(data) > most:
		code = EMCYPDOLengthExceeded
		r.st.long.Add(1)
	}
	if code != r.lenErr {
		if r.lenErr != 0 {
			r.pending = append(r.pending, ErrorEvent{PDO: r.n, Code: r.lenErr, Active: false})
		}
		if code != 0 {
			r.pending = append(r.pending, ErrorEvent{PDO: r.n, Code: code, Active: true,
				Err: fmt.Errorf("pdo: RPDO%d: %d bytes received, mapping has %d", r.n, len(data), need)})
		}
		r.lenErr = code
	}
	if code == EMCYPDOLength {
		r.mu.Unlock()
		return
	}
	r.lastRx, r.armed = time.Now(), true
	if r.missed {
		r.missed = false
		r.pending = append(r.pending, ErrorEvent{PDO: r.n, Code: EMCYRPDOTimeout, Active: false})
	}
	if cfg.TransmissionType.Synchronous() {
		// A window that changed meanwhile was opened by a SYNC just now.
		if inWindow && r.winEnd.Equal(end) && !now.Before(end) {
			r.st.outsideWindow.Add(1)
			r.mu.Unlock()
			r.log.Debug("synchronous PDO outside the synchronous window, discarded")
			return
		}
		if r.buf != nil {
			r.st.overwritten.Add(1)
		}
		r.buf = data
		r.mu.Unlock()
		return
	}
	r.handOffLocked(cfg.Mapping, data)
	r.mu.Unlock()
}
