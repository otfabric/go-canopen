// SPDX-License-Identifier: MIT

package pdo

import (
	"context"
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

// The tests of the PDO access as a reservation (policy 1.8, COP-2; rows
// C2, C3, C4 and C10 of otfabric/engineering standards/concurrency.md). A
// caller that finds the access of a PDO's mapped objects held fails at
// once, whoever holds it: no wait, no goroutine identity.

// TestTransmitFromReadHook (C2): a read hook of a mapped object calls
// Transmit of its own TPDO, as the hook contract allows. The inner call
// fails at once with canopen.ErrBusy and sends nothing; the outer
// Transmit sends; SYNC processing and Close go on. Before the
// reservation, both calls waited for each other for good.
func TestTransmitFromReadHook(t *testing.T) {
	a, _ := testbus.Pair(t)
	d := device(t, 5)
	configure(t, d, true, 1, Config{COBID: 0x185, TransmissionType: 1, Mapping: Mapping{{idxU8, 0, 8}, {idxI16, 0, 16}}})
	var tp *TPDO
	var inner atomic.Value
	var calls atomic.Int32
	d.OnRead(idxI16, 0, func(_ *od.Variable, stored []byte) ([]byte, error) {
		if calls.Add(1) == 1 {
			err := tp.Transmit(context.Background()) // no deadline: it must not wait
			inner.Store(&err)
		}
		return stored, nil
	})
	tp = newTPDO(t, a, d, 1)
	tp.SetEnabled(true)
	if err := tp.Transmit(ctx(t)); err != nil {
		t.Fatalf("Transmit whose read hook re-enters: %v", err)
	}
	if p, _ := inner.Load().(*error); p == nil || !errors.Is(*p, canopen.ErrBusy) {
		t.Fatalf("Transmit from the read hook: %v, want canopen.ErrBusy", p)
	}
	// The reservation was released: SYNC samples and sends.
	tp.OnSyncWindow(0, deadline(t))
	if st := tp.Stats(); st.Sent != 2 || st.WindowMissed != 0 || st.Busy != 0 {
		t.Errorf("%+v, want 2 sent", st)
	}
	if err := tp.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestCrossTransmitFromReadHooks (C3): the read hook of TPDO 1 transmits
// TPDO 2, whose read hook transmits TPDO 1. The cycle ends at TPDO 1's
// held reservation (ErrBusy); there is no lock-order inversion.
func TestCrossTransmitFromReadHooks(t *testing.T) {
	a, _ := testbus.Pair(t)
	d := device(t, 5)
	configure(t, d, true, 1, Config{COBID: 0x185, TransmissionType: 255, Mapping: Mapping{{idxU8, 0, 8}}})
	configure(t, d, true, 2, Config{COBID: 0x285, TransmissionType: 255, Mapping: Mapping{{idxI16, 0, 16}}})
	var tp1, tp2 *TPDO
	var arm atomic.Bool
	var errs [2]atomic.Value
	d.OnRead(idxU8, 0, func(_ *od.Variable, stored []byte) ([]byte, error) {
		if arm.Load() {
			err := tp2.Transmit(context.Background())
			errs[0].Store(&err)
		}
		return stored, nil
	})
	d.OnRead(idxI16, 0, func(_ *od.Variable, stored []byte) ([]byte, error) {
		if arm.Load() {
			err := tp1.Transmit(context.Background())
			errs[1].Store(&err)
		}
		return stored, nil
	})
	tp1 = newTPDO(t, a, d, 1)
	tp2 = newTPDO(t, a, d, 2)
	tp1.SetEnabled(true)
	tp2.SetEnabled(true)
	eventually(t, "the enable transmissions", func() bool { return tp1.Stats().Sent == 1 && tp2.Stats().Sent == 1 })
	arm.Store(true)
	if err := tp1.Transmit(ctx(t)); err != nil {
		t.Fatalf("Transmit of TPDO 1: %v", err)
	}
	arm.Store(false)
	if p, _ := errs[0].Load().(*error); p == nil || *p != nil {
		t.Errorf("TPDO 2 from TPDO 1's hook: %v, want nil", p)
	}
	if p, _ := errs[1].Load().(*error); p == nil || !errors.Is(*p, canopen.ErrBusy) {
		t.Errorf("TPDO 1 from TPDO 2's hook: %v, want canopen.ErrBusy", p)
	}
	if s1, s2 := tp1.Stats().Sent, tp2.Stats().Sent; s1 != 2 || s2 != 2 {
		t.Errorf("sent %d and %d, want 2 each", s1, s2)
	}
}

// TestSyncSampleFindsAccessHeld (C1 for the reservation): while a read
// hook of a Transmit blocks, a SYNC does not wait for it: its sample is
// discarded and counted in WindowMissed; an event finds it held and is
// counted in Busy; a remote request likewise. Once the hook returns,
// the next SYNC sends.
func TestSyncSampleFindsAccessHeld(t *testing.T) {
	a, _ := testbus.Pair(t)
	d := device(t, 5)
	configure(t, d, true, 1, Config{COBID: 0x185, TransmissionType: 1, Mapping: Mapping{{idxU8, 0, 8}}})
	entered, release := make(chan struct{}), make(chan struct{})
	var block atomic.Bool
	block.Store(true)
	d.OnRead(idxU8, 0, func(_ *od.Variable, stored []byte) ([]byte, error) {
		if block.CompareAndSwap(true, false) {
			close(entered)
			<-release
		}
		return stored, nil
	})
	tp := newTPDO(t, a, d, 1)
	tp.SetEnabled(true)
	done := make(chan error, 1)
	go func() { done <- tp.Transmit(ctx(t)) }()
	<-entered
	tp.OnSyncWindow(0, deadline(t)) // returns at once: the test would hang otherwise
	if st := tp.Stats(); st.WindowMissed != 1 || st.Sent != 0 {
		t.Errorf("%+v, want 1 window missed and nothing sent", st)
	}
	if err := tp.Transmit(ctx(t)); !errors.Is(err, canopen.ErrBusy) {
		t.Errorf("a second Transmit: %v, want canopen.ErrBusy", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("the Transmit whose hook blocked: %v", err)
	}
	tp.OnSyncWindow(0, deadline(t))
	if st := tp.Stats(); st.Sent != 2 || st.WindowMissed != 1 {
		t.Errorf("%+v, want 2 sent, 1 window missed", st)
	}
}

// TestEventFindsAccessHeld: an event-driven transmission whose read
// finds the access held is counted in Busy; the event timer is armed
// again.
func TestEventFindsAccessHeld(t *testing.T) {
	a, _ := testbus.Pair(t)
	d := device(t, 5)
	configure(t, d, true, 1, Config{COBID: 0x185, TransmissionType: 255, Mapping: Mapping{{idxU8, 0, 8}}})
	tp := newTPDO(t, a, d, 1)
	if !tp.acc.reserve() {
		t.Fatal("reservation held")
	}
	tp.SetEnabled(true) // an event-driven TPDO transmits when enabled
	eventually(t, "the event counted busy", func() bool { return tp.Stats().Busy == 1 })
	tp.acc.release()
	tp.Trigger()
	eventually(t, "the event sent", func() bool { return tp.Stats().Sent == 1 })
}

// TestRemoteRequestFindsAccessHeld: an RTR-only TPDO answers a remote
// request by reading; one that finds the access held is counted in Busy
// and not answered.
func TestRemoteRequestFindsAccessHeld(t *testing.T) {
	a, b := testbus.Pair(t)
	d := device(t, 5)
	configure(t, d, true, 1, Config{COBID: 0x185, TransmissionType: TransRTR, Mapping: Mapping{{idxU8, 0, 8}}})
	tp := newTPDO(t, a, d, 1)
	tp.SetEnabled(true)
	if !tp.acc.reserve() {
		t.Fatal("reservation held")
	}
	sendRTR(t, b, 0x185, 1)
	eventually(t, "the request counted busy", func() bool { return tp.Stats().Busy == 1 })
	tp.acc.release()
	sendRTR(t, b, 0x185, 1)
	eventually(t, "the request answered", func() bool { return tp.Stats().Sent == 1 })
}

// TestRemoteRequestReadFails: a remote request whose read fails sends
// nothing and releases the reservation; the next request is answered.
func TestRemoteRequestReadFails(t *testing.T) {
	a, b := testbus.Pair(t)
	d := device(t, 5)
	configure(t, d, true, 1, Config{COBID: 0x185, TransmissionType: TransRTR, Mapping: Mapping{{idxU8, 0, 8}}})
	var fail atomic.Bool
	fail.Store(true)
	d.OnRead(idxU8, 0, func(_ *od.Variable, stored []byte) ([]byte, error) {
		if fail.Load() {
			return nil, canopen.AbortHardware
		}
		return stored, nil
	})
	tp := newTPDO(t, a, d, 1)
	tp.SetEnabled(true)
	sendRTR(t, b, 0x185, 1)
	eventually(t, "the read error counted", func() bool { return tp.Stats().ReadErrors == 1 })
	fail.Store(false)
	sendRTR(t, b, 0x185, 1)
	eventually(t, "the request answered", func() bool { return tp.Stats().Sent == 1 })
	if st := tp.Stats(); st.Busy != 0 || st.ReadErrors != 1 {
		t.Errorf("%+v", st)
	}
}

// TestCloseFromReadHook (C4): a read hook closes its TPDO during a SYNC
// sample; Close returns, and the sample is not sent.
func TestCloseFromReadHook(t *testing.T) {
	a, _ := testbus.Pair(t)
	d := device(t, 5)
	configure(t, d, true, 1, Config{COBID: 0x185, TransmissionType: 1, Mapping: Mapping{{idxU8, 0, 8}}})
	var tp *TPDO
	closed := make(chan error, 1)
	d.OnRead(idxU8, 0, func(_ *od.Variable, stored []byte) ([]byte, error) {
		closed <- tp.Close()
		return stored, nil
	})
	tp = newTPDO(t, a, d, 1)
	tp.SetEnabled(true)
	tp.OnSyncWindow(0, deadline(t))
	if err := <-closed; err != nil {
		t.Fatalf("Close from the read hook: %v", err)
	}
	if st := tp.Stats(); st.Sent != 0 {
		t.Errorf("%+v, want nothing sent after Close", st)
	}
	if err := tp.Transmit(ctx(t)); !errors.Is(err, canopen.ErrClosed) {
		t.Errorf("Transmit after Close: %v", err)
	}
}

// TestReservationReleasedAfterFailure (C10): a read or write hook that
// panics or calls runtime.Goexit releases the reservation: the next
// access proceeds.
func TestReservationReleasedAfterFailure(t *testing.T) {
	for _, fail := range []func(){func() { panic("hook failed") }, runtime.Goexit} {
		a, _ := testbus.Pair(t)
		d := device(t, 5)
		m := Mapping{{idxU8, 0, 8}}
		configure(t, d, true, 1, Config{COBID: 0x185, TransmissionType: 1, Mapping: m})
		configure(t, d, false, 1, Config{COBID: 0x205, TransmissionType: 255, Mapping: m})
		var failing atomic.Bool
		failing.Store(true)
		d.OnRead(idxU8, 0, func(_ *od.Variable, stored []byte) ([]byte, error) {
			if failing.Load() {
				fail()
			}
			return stored, nil
		})
		d.OnWrite(idxU8, 0, func(*od.Variable, []byte) error {
			if failing.Load() {
				fail()
			}
			return nil
		})
		tp := newTPDO(t, a, d, 1)
		rp := newRPDO(t, a, d, 1)
		tp.SetEnabled(true)
		rp.SetEnabled(true)
		if err := tp.Transmit(ctx(t)); err == nil {
			t.Fatal("Transmit through the failing hook succeeded")
		}
		rp.apply(m, []byte{7})
		failing.Store(false)
		if err := tp.Transmit(ctx(t)); err != nil {
			t.Fatalf("Transmit after the failure: %v", err)
		}
		rp.apply(m, []byte{8})
		if v := u8(d, idxU8, 0); v != 8 {
			t.Errorf("object %d after the second apply, want 8", v)
		}
		if st := rp.Stats(); st.Busy != 0 || st.Applied != 2 {
			t.Errorf("RPDO %+v", st)
		}
	}
}

// TestRPDOApplyFindsAccessHeld: an RPDO apply that finds the access held
// (a write hook that applies the RPDO again) is not applied and is
// counted in Busy.
func TestRPDOApplyFindsAccessHeld(t *testing.T) {
	a, _ := testbus.Pair(t)
	d := device(t, 5)
	m := Mapping{{idxU8, 0, 8}}
	configure(t, d, false, 1, Config{COBID: 0x205, TransmissionType: 255, Mapping: m})
	var rp *RPDO
	var nested atomic.Bool
	d.OnWrite(idxU8, 0, func(*od.Variable, []byte) error {
		if nested.CompareAndSwap(false, true) {
			rp.apply(m, []byte{9})
		}
		return nil
	})
	rp = newRPDO(t, a, d, 1)
	rp.SetEnabled(true)
	rp.apply(m, []byte{5})
	if v := u8(d, idxU8, 0); v != 5 {
		t.Errorf("object %d, want 5", v)
	}
	if st := rp.Stats(); st.Busy != 1 || st.Applied != 1 {
		t.Errorf("%+v, want 1 busy, 1 applied", st)
	}
}

// sendRTR sends a remote request for the COB-ID id with dlc bytes.
func sendRTR(t *testing.T, b canopen.Bus, id uint32, dlc uint8) {
	t.Helper()
	f, err := canbus.NewRemote(canbusID(id), false, dlc)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Send(ctx(t), &f); err != nil {
		t.Fatal(err)
	}
}

// deadline is the end of a synchronous window that does not close
// during a test.
func deadline(*testing.T) time.Time { return time.Now().Add(time.Hour) }

// TestTransmitShortReadReleases: a read hook returns fewer bytes than its
// mapping entry needs. Transmit fails, the read error is counted, and the
// reservation is released: the next Transmit reads again.
func TestTransmitShortReadReleases(t *testing.T) {
	a, _ := testbus.Pair(t)
	d := device(t, 5)
	// Synchronous: enabling sends nothing, so only Transmit reads.
	configure(t, d, true, 1, Config{COBID: 0x185, TransmissionType: 1, Mapping: Mapping{{idxI16, 0, 16}}})
	var short atomic.Bool
	short.Store(true)
	d.OnRead(idxI16, 0, func(_ *od.Variable, stored []byte) ([]byte, error) {
		if short.Load() {
			return stored[:1], nil
		}
		return stored, nil
	})
	tp := newTPDO(t, a, d, 1)
	tp.SetEnabled(true)
	if err := tp.Transmit(ctx(t)); err == nil || errors.Is(err, canopen.ErrBusy) {
		t.Fatalf("Transmit of a short value: %v", err)
	}
	if st := tp.Stats(); st.ReadErrors != 1 || st.Sent != 0 {
		t.Fatalf("%+v, want 1 read error", st)
	}
	short.Store(false)
	if err := tp.Transmit(ctx(t)); err != nil {
		t.Fatalf("Transmit after the failure: %v", err)
	}
	if err := tp.Close(); err != nil {
		t.Fatal(err)
	}
}
