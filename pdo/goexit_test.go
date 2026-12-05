// SPDX-License-Identifier: MIT

package pdo

import (
	"errors"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/internal/testbus"
	"github.com/otfabric/go-canopen/od"
)

// TestRPDOWriteHookGoexit: a write hook that calls runtime.Goexit fails
// its object and the objects after it; the RPDO goes on.
func TestRPDOWriteHookGoexit(t *testing.T) {
	var log logBuffer
	a, b := testbus.Pair(t)
	d := device(t, 5)
	configure(t, d, false, 1, Config{COBID: 0x205, TransmissionType: 255, Mapping: Mapping{{idxU8, 0, 8}, {idxI16, 0, 16}}})
	var hooked atomic.Int32
	d.OnWrite(idxU8, 0, func(*od.Variable, []byte) error {
		if hooked.Add(1) == 1 {
			runtime.Goexit()
		}
		return nil
	})
	rp := newRPDO(t, a, d, 1, WithLogger(log.logger()))
	rp.SetEnabled(true)
	cx := ctx(t)
	for i, data := range [][]byte{{1, 2, 0}, {3, 4, 0}} {
		f, _ := canbus.NewStandard(0x205, data)
		if err := b.Send(cx, &f); err != nil {
			t.Fatal(err)
		}
		// The next PDO would replace one not yet written.
		eventually(t, "PDO applied", func() bool { return rp.Stats().Applied == uint64(i+1) })
	}
	eventually(t, "two PDOs applied", func() bool { return rp.Stats().Applied == 2 })
	if st := rp.Stats(); st.WriteErrors != 2 {
		t.Errorf("%+v, want 2 write errors (the object and the one after it)", st)
	}
	if v := u8(d, idxU8, 0); v != 3 {
		t.Errorf("object %#x, want the value of the second PDO", v)
	}
	if n, _ := log.failures("runtime.Goexit"); n != 1 {
		t.Errorf("%d failures logged, want 1", n)
	}
}

// TestTPDOReadHookGoexit: a read hook that calls runtime.Goexit is a read
// error; the TPDO goes on.
func TestTPDOReadHookGoexit(t *testing.T) {
	a, _ := testbus.Pair(t)
	d := device(t, 5)
	configure(t, d, true, 1, Config{COBID: 0x185, TransmissionType: 1, Mapping: Mapping{{idxU8, 0, 8}, {idxI16, 0, 16}}})
	var fail atomic.Bool
	fail.Store(true)
	d.OnRead(idxI16, 0, func(_ *od.Variable, stored []byte) ([]byte, error) {
		if fail.Load() {
			runtime.Goexit()
		}
		return stored, nil
	})
	tp := newTPDO(t, a, d, 1)
	tp.SetEnabled(true)
	if err := tp.Transmit(ctx(t)); !errors.Is(err, canopen.AbortGeneral) {
		t.Fatalf("Transmit through the read hook = %v, want AbortGeneral", err)
	}
	fail.Store(false)
	if err := tp.Transmit(ctx(t)); err != nil {
		t.Fatalf("Transmit after the failure: %v", err)
	}
	if st := tp.Stats(); st.Sent != 1 || st.ReadErrors != 1 {
		t.Errorf("%+v, want 1 sent and 1 read error", st)
	}
}

// TestClockGuarded: an application clock that does not return normally
// is logged and the system clock is used.
func TestClockGuarded(t *testing.T) {
	var log logBuffer
	fixed := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	o := buildOptions([]Option{WithLogger(log.logger()), WithClock(func() time.Time { return fixed })})
	if got := o.clock(); !got.Equal(fixed) {
		t.Errorf("clock = %v, want %v", got, fixed)
	}
	for _, f := range []func() time.Time{
		func() time.Time { panic("clock of the application") },
		func() time.Time { runtime.Goexit(); return fixed },
	} {
		o := buildOptions([]Option{WithLogger(log.logger()), WithClock(f)})
		before := time.Now()
		if got := o.clock(); got.Before(before) {
			t.Errorf("clock = %v, want the system time", got)
		}
	}
	if n, all := log.failures("clock of the application", "runtime.Goexit"); n != 2 || !all {
		t.Errorf("%d failures logged (both values: %v), want 2", n, all)
	}
	// Without WithClock the system clock is not wrapped.
	if o := buildOptions(nil); o.clockSet {
		t.Error("clock set without WithClock")
	}
}

// The budgets of the unset hot path: an RPDO's writes and a TPDO's reads
// with no hook, no watcher and no handler of the application (the PDOs'
// own watchers are the library's). The access then runs on the PDO's
// goroutine, without the goroutine an access that runs the application's
// code gets: as many allocations as v0.6.4 (9 and 4).
const (
	allocsApply = 9
	allocsRead  = 4
)

func TestUnsetPathAllocations(t *testing.T) {
	a, _ := testbus.Pair(t)
	d := device(t, 5)
	m := Mapping{{idxU8, 0, 8}, {idxI16, 0, 16}}
	configure(t, d, false, 1, Config{COBID: 0x205, TransmissionType: 255, Mapping: m})
	configure(t, d, true, 1, Config{COBID: 0x185, TransmissionType: 1, Mapping: m})
	rp := newRPDO(t, a, d, 1)
	tp := newTPDO(t, a, d, 1)
	data := []byte{1, 2, 0}
	apply := testing.AllocsPerRun(200, func() { rp.apply(m, data) })
	read := testing.AllocsPerRun(200, func() { _, _, _ = tp.read(m) })
	t.Logf("allocations: RPDO apply %.0f, TPDO read %.0f", apply, read)
	if apply > allocsApply {
		t.Errorf("RPDO apply: %.0f allocations, budget %d", apply, allocsApply)
	}
	if read > allocsRead {
		t.Errorf("TPDO read: %.0f allocations, budget %d", read, allocsRead)
	}
}
