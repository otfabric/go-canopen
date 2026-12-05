// SPDX-License-Identifier: MIT

package pdo

import (
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/internal/callback"
)

// Errors of the PDO services.
var (
	// ErrDisabled reports a transmission while the service is disabled
	// (the node is not NMT operational).
	ErrDisabled = errors.New("pdo: PDO disabled (node not operational)")
	// ErrInactive reports a transmission of a PDO that is not active: its
	// COB-ID is invalid or nothing is mapped.
	ErrInactive = errors.New("pdo: PDO not active (invalid COB-ID or empty mapping)")
	// ErrNoRTR reports a remote transmission request for a CANopen FD PDO:
	// CAN FD has no remote frames (CiA 1301).
	ErrNoRTR = errors.New("pdo: no remote frames in CANopen FD")
)

// EMCY error codes the PDO services report (CiA 301 table 21).
const (
	EMCYPDOLength         uint16 = 0x8210 // PDO not processed due to length error
	EMCYPDOLengthExceeded uint16 = 0x8220 // PDO length exceeded
	EMCYRPDOTimeout       uint16 = 0x8250 // RPDO timeout (deadline monitoring)
)

// ErrorEvent reports a receive error of an RPDO, to be turned into an
// EMCY by the node. Errors are reported once when they appear (Active
// true) and once when they disappear (Active false): when an RPDO of the
// right length arrives again, or when the deadline is met again.
type ErrorEvent struct {
	// PDO is the RPDO number.
	PDO int
	// Code is the EMCY error code: [EMCYPDOLength],
	// [EMCYPDOLengthExceeded] or [EMCYRPDOTimeout].
	Code uint16
	// Active is true when the error appears, false when it is resolved.
	Active bool
	// Err describes the error.
	Err error
	// LostBefore counts the error events of this RPDO dropped before this
	// one because the handler did not take them in time (the queue of
	// [WithEventQueue] was full): the handler has missed state changes.
	LostBefore uint64
}

// ReceiveEvent is a PDO an [RPDO] has written to the dictionary
// ([WithReceiveEventHandler]).
type ReceiveEvent struct {
	// PDO is the RPDO number.
	PDO int
	// Data is the PDO data; the handler's own.
	Data []byte
	// LostBefore counts the PDOs of this RPDO lost since the previous
	// event: dropped by the bus subscription (RPDOStats.Dropped), replaced
	// by a newer one before they were written (RPDOStats.Coalesced), not
	// written because another access was in progress (RPDOStats.Busy), or
	// dropped from the handler's queue (RPDOStats.EventsDropped). Zero
	// means no gap.
	LostBefore uint64
}

// DefaultEventQueue is how many events wait at most for the handlers of
// an [RPDO] ([WithEventQueue]).
const DefaultEventQueue = 64

// DefaultClockTimeout is how long a PDO waits at most for the clock of
// [WithClock]; past it, the system clock's time is used.
const DefaultClockTimeout = 10 * time.Millisecond

// Option configures a PDO service.
type Option func(*options)

type options struct {
	log      *slog.Logger
	onError  func(ErrorEvent)
	onRx     func(data []byte)
	onRxEv   func(ReceiveEvent)
	queue    int
	fd, brs  bool
	clock    func() time.Time
	clockSet bool           // WithClock: the application's clock, guarded
	clockS   *callback.Slot // its bounded calls
}

// WithLogger sets the logger (default: discard).
func WithLogger(l *slog.Logger) Option {
	return func(o *options) {
		if l != nil {
			o.log = l
		}
	}
}

// WithErrorHandler sets the function an [RPDO] reports receive errors to.
// It is called in order, one call at a time, on a goroutine of the RPDO's
// own, never on the goroutine receiving the PDOs, which goes on while it
// runs: the events wait in a bounded queue ([WithEventQueue]; an event
// lost on the way is counted and announced with the next one,
// ErrorEvent.LostBefore). It may call the RPDO's methods, and
// [RPDO.Close]. Close waits at most one second for the queued events;
// past it a handler still running is left running and counted
// (RPDOStats.HandlerAbandoned). A handler that does not return normally
// is logged with its stack, and the next event is delivered.
func WithErrorHandler(f func(ErrorEvent)) Option {
	return func(o *options) { o.onError = f }
}

// WithReceiveHandler sets a function an [RPDO] calls after it has written
// the data of a received PDO to the dictionary (for synchronous types, on
// the SYNC that applies it), with the PDO data. The same rules as for
// [WithErrorHandler] apply: it runs on a goroutine of the RPDO's own,
// after the write, and the data is the handler's own copy. A gap is not
// visible to it: [WithReceiveEventHandler] reports one.
func WithReceiveHandler(f func(data []byte)) Option {
	return func(o *options) { o.onRx = f }
}

// WithReceiveEventHandler is [WithReceiveHandler] with the number of PDOs
// lost before each one (ReceiveEvent.LostBefore).
func WithReceiveEventHandler(f func(ReceiveEvent)) Option {
	return func(o *options) { o.onRxEv = f }
}

// WithEventQueue sets how many events wait at most for the handlers of
// an [RPDO], and PDOs for the handler of a [Listener] (default
// [DefaultEventQueue]; a value below 1 is 1). An event
// that finds the queue full replaces the oldest waiting one, which is
// counted and announced with the next event.
func WithEventQueue(n int) Option {
	return func(o *options) { o.queue = max(n, 1) }
}

// WithFD makes the PDO a CANopen FD PDO (CiA 1301): it is sent in CAN FD
// frames (with bit rate switching when brs is true), padded with zeros to
// the next valid CAN FD length, and its mapping may total up to
// [MaxBitsFD] bits (64 bytes). CiA 1301 runs every service of a CANopen FD
// network in CAN FD frames and has no per-PDO FD flag in the dictionary,
// so the choice is an option, normally the same for all PDOs of a device.
// Remote frames do not exist in CAN FD: an FD TPDO answers no remote
// request (types 252 and 253 therefore never transmit), and
// [Listener.Request] fails with [ErrNoRTR]. An FD RPDO also accepts
// classical frames; its length check allows the CAN FD padding (a mapping
// of 9 bytes arrives in a 12-byte frame). Applies to [TPDO], [RPDO],
// [NewDecoder], [NewEncoder] (and so [Sender] and [Listener]) and
// [ProtectFD]-style validation of the services.
func WithFD(brs bool) Option {
	return func(o *options) { o.fd, o.brs = true, brs }
}

// WithClock sets the clock the SYNC window (0x1007) is measured with
// (default time.Now). It exists for tests; inhibit and event timers use
// the system clock. The clock is called on a goroutine of its own, with no
// lock held, and waited for at most [DefaultClockTimeout]; past it, or
// while a call that took too long still runs, the system clock's time is
// used and counted (RPDOStats.ClockTimeouts, TPDOStats.ClockTimeouts).
func WithClock(now func() time.Time) Option {
	return func(o *options) {
		if now != nil {
			o.clock, o.clockSet = now, true
		}
	}
}

func buildOptions(opts []Option) options {
	o := options{log: slog.New(slog.DiscardHandler), clock: time.Now}
	for _, f := range opts {
		f(&o)
	}
	o.log = callback.Logger(o.log)
	if o.clockSet {
		o.clockS = &callback.Slot{}
		o.clock = guardClock(o.log, o.clockS, o.clock)
	}
	return o
}

func (o *options) queueSize() int {
	if o.queue <= 0 {
		return DefaultEventQueue
	}
	return o.queue
}

// clockTimeouts counts the calls of the clock of WithClock that took too
// long or were not made because one still ran.
func (o *options) clockTimeouts() uint64 {
	if o.clockS == nil {
		return 0
	}
	return o.clockS.Abandoned() + o.clockS.Refused()
}

// maxBits returns the mapping limit: [MaxBits] or, for CANopen FD,
// [MaxBitsFD].
func (o *options) maxBits() int {
	if o.fd {
		return MaxBitsFD
	}
	return MaxBits
}

// frame returns the data frame of a PDO: classical, or CAN FD padded to a
// valid CAN FD length.
func (o *options) frame(c canopen.COBID, data []byte) (canbus.Frame, error) {
	if o.fd {
		return canbus.NewFD(c.ID(), c.Extended(), o.brs, canbus.PadFD(data, 0))
	}
	return newFrame(c, data)
}

// newFrame returns a data frame for a COB-ID.
func newFrame(c canopen.COBID, data []byte) (canbus.Frame, error) {
	if c.Extended() {
		return canbus.NewExtended(c.ID(), data)
	}
	return canbus.NewStandard(c.ID(), data)
}

// filter returns the receive filter of a COB-ID for data or remote
// frames.
func filter(c canopen.COBID, remote canbus.RemoteMatch) canbus.FilterSet {
	f := c.Filter()
	f.Remote = remote
	return canbus.FilterSet{Filters: []canbus.Filter{f}}
}

// subKey identifies the subscription a service needs: none (zero) or
// one for a COB-ID.
type subKey struct {
	on  bool
	cob canopen.COBID
}

func keyOf(on bool, c canopen.COBID) subKey {
	if !on {
		return subKey{}
	}
	return subKey{on: true, cob: canopen.NewCOBID(c.ID()) | c&canopen.COBExtended}
}

func (k subKey) String() string {
	if !k.on {
		return "none"
	}
	return fmt.Sprint(k.cob)
}
