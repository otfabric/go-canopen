// SPDX-License-Identifier: MIT

package pdo

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/internal/callback"
	"github.com/otfabric/go-canopen/internal/odcode"
)

// access is the dictionary access of one PDO: the writes of a received
// PDO's mapped objects, or the reads of a transmitted one. The
// dictionary's hooks and watchers are the application's code: when the
// access runs any (odcode.Runs), the whole access runs as one guarded
// call (callback.Guard), on a goroutine of its own, so that one that
// calls runtime.Goexit does not end the PDO's goroutine. Each object's
// access stops a panic of its own (callback.Inline), so that the others
// are still accessed. The access is kept in the PDO, so that it
// allocates nothing.
//
// The access is a reservation, not a lock: one access of the PDO at a
// time, and a caller that finds it held does not wait but fails at once
// (reserve reports false), whoever holds it. A hook that accesses its own
// PDO (TPDO.Transmit from a read hook) therefore fails with ErrBusy
// instead of waiting for itself, and no other caller waits for a hook.
type access struct {
	held atomic.Bool // reserved
	g    callback.Guard
	log  *slog.Logger
	d    dict
	m    Mapping
	vals [][]byte // written, or read
	errs []error  // per mapped object
	i    int      // the object being accessed
	read bool
}

// reserve takes the reservation; it reports false, at once, when another
// access holds it.
func (a *access) reserve() bool { return a.held.CompareAndSwap(false, true) }

// release ends the reservation.
func (a *access) release() { a.held.Store(false) }

// errGeneral is the error of an access that did not return normally,
// converted once so that a call allocates nothing.
var errGeneral error = canopen.AbortGeneral

// dict is the dictionary access a PDO makes.
type dict interface {
	Read(index uint16, sub uint8) ([]byte, error)
	Write(index uint16, sub uint8, data []byte) error
}

// Call accesses the mapped objects from a.i on.
func (a *access) Call() {
	for ; a.i < len(a.m); a.i++ {
		e := a.m[a.i]
		if e.IsDummy() && !a.read {
			continue
		}
		err := errGeneral
		fail := callback.Inline("dictionary hook", func() {
			if a.read {
				a.vals[a.i], err = a.d.Read(e.Index, e.SubIndex)
			} else {
				err = a.d.Write(e.Index, e.SubIndex, a.vals[a.i])
			}
		})
		fail.Report(a.log)
		a.errs[a.i] = err
		if err != nil && a.read {
			// A transmission needs every object: the others are not read.
			a.i = len(a.m)
			return
		}
	}
}

// runsApp reports whether accessing the mapped objects runs the
// application's code (odcode.Runs).
func (a *access) runsApp() bool {
	for _, e := range a.m {
		if (a.read || !e.IsDummy()) && odcode.Runs(a.d, e.Index, e.SubIndex, !a.read) {
			return true
		}
	}
	return false
}

// run accesses the mapped objects of m; errs[i] is the error of object
// i (nil when it succeeded). A read stops at the first error. A hook
// that ends its goroutine fails the object it was called for and the
// objects after it. When ctx (the PDO's: Close) ends while a hook runs,
// the access is abandoned: run returns true at once, the hook goes on on
// its goroutine, and the dictionary refuses the writes it makes from then
// on; the access's state then stays the abandoned goroutine's, so the
// caller must not release the reservation.
func (a *access) run(ctx context.Context, m Mapping, vals [][]byte, errs []error, read bool) (abandoned bool) {
	a.m, a.vals, a.errs, a.i, a.read = m, vals, errs, 0, read
	if !a.runsApp() {
		// No hook or watcher of the application: on the PDO's
		// goroutine, without the hand-off (Call stops a panic).
		a.Call()
	} else {
		fail, r := a.g.CallCtx(ctx, "dictionary hook", a)
		if r == callback.Abandoned {
			return true
		}
		if fail != nil {
			fail.Report(a.log)
			for ; a.i < len(m); a.i++ {
				errs[a.i] = errGeneral
			}
		}
	}
	a.m, a.vals, a.errs = nil, nil, nil
	return false
}

// guardClock returns the clock of WithClock guarded: it runs on a
// goroutine of its own and is waited for at most DefaultClockTimeout. One
// that does not return normally is logged, one that does not return in
// time is abandoned (and the next calls are not made while it runs), and
// the system clock's time is used for both.
func guardClock(log *slog.Logger, slot *callback.Slot, now func() time.Time) func() time.Time {
	return func() time.Time {
		var t time.Time
		fail, r := slot.Call(context.Background(), DefaultClockTimeout, "clock", callback.Func(func() { t = now() }))
		if r != callback.Returned || fail != nil {
			fail.Report(log)
			return time.Now()
		}
		return t
	}
}
