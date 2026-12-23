// SPDX-License-Identifier: MIT

package pdo

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canopen/internal/testbus"
	"github.com/otfabric/go-canopen/od"
)

// holdGate blocks the first call made after it is armed until released.
type holdGate struct {
	armed   atomic.Bool
	entered chan struct{}
	release chan struct{}
}

func newHoldGate() *holdGate {
	return &holdGate{entered: make(chan struct{}), release: make(chan struct{})}
}

func (g *holdGate) block() {
	if g.armed.CompareAndSwap(true, false) {
		close(g.entered)
		<-g.release
	}
}

// TestRPDODeadlineWhileHandlerBlocks (C1): the deadline monitoring of an
// RPDO (event timer, EMCY 0x8250) goes on while its receive handler
// blocks.
func TestRPDODeadlineWhileHandlerBlocks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := testbus.Pair(t)
		d := device(t, 5)
		configure(t, d, false, 1, Config{COBID: 0x205, TransmissionType: 255, EventTimer: 100, Mapping: Mapping{{idxU8, 0, 8}}})
		g := newHoldGate()
		g.armed.Store(true)
		rp := newRPDO(t, a, d, 1, WithReceiveHandler(func([]byte) { g.block() }))
		rp.SetEnabled(true)
		f, _ := canbus.NewStandard(0x205, []byte{1})
		_ = b.Send(context.Background(), &f)
		<-g.entered
		time.Sleep(time.Second)
		synctest.Wait()
		if got := rp.Stats().Timeouts; got == 0 {
			t.Errorf("no RPDO timeout 1 s after the last PDO (event timer 100 ms) while the receive handler blocks")
		}
		close(g.release)
		synctest.Wait()
	})
}

// TestRPDOLatestAfterStall (C1, C6): while a write hook of an RPDO
// stalls, 3000 PDOs arrive; afterwards the dictionary holds the latest,
// and the PDOs not applied are counted.
func TestRPDOLatestAfterStall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := testbus.Pair(t)
		d := device(t, 5)
		configure(t, d, false, 1, Config{COBID: 0x205, TransmissionType: 255, Mapping: Mapping{{idxU32, 0, 32}}})
		g := newHoldGate()
		d.OnWrite(idxU32, 0, func(*od.Variable, []byte) error { g.block(); return nil })
		rp := newRPDO(t, a, d, 1)
		rp.SetEnabled(true)
		g.armed.Store(true)
		const n = 3000
		for i := uint32(1); i <= n; i++ {
			f, _ := canbus.NewStandard(0x205, []byte{byte(i), byte(i >> 8), 0, 0})
			_ = b.Send(context.Background(), &f)
			if i == 1 {
				<-g.entered
			}
			if i%256 == 0 {
				synctest.Wait() // the receiver keeps up with the virtual bus
			}
		}
		synctest.Wait()
		close(g.release)
		time.Sleep(time.Second)
		synctest.Wait()
		got, _ := d.GetUint(idxU32, 0)
		st := rp.Stats()
		if got != n {
			t.Errorf("after the stall the dictionary holds %d, the producer's latest is %d (received %d, applied %d)", got, n, st.Received, st.Applied)
		}
		if st.Received+st.Dropped != n || st.Coalesced == 0 || st.Applied+st.Coalesced != st.Received {
			t.Errorf("counters %+v: want received+dropped = %d, every PDO not applied coalesced", st, n)
		}
	})
}

// TestRPDOClockBlocksNothing (C1): a clock (WithClock) that blocks for a
// synchronous PDO received in a window does not block SetEnabled, which
// the node calls from its NMT transition. Real time: a sync.Mutex wait is
// not durable in a synctest bubble.
func TestRPDOClockBlocksNothing(t *testing.T) {
	a, b := testbus.Pair(t)
	d := device(t, 5)
	configure(t, d, false, 1, Config{COBID: 0x205, TransmissionType: 1, Mapping: Mapping{{idxU8, 0, 8}}})
	g := newHoldGate()
	defer func() {
		select {
		case <-g.release:
		default:
			close(g.release)
		}
	}()
	rp := newRPDO(t, a, d, 1, WithClock(func() time.Time { g.block(); return time.Now() }))
	rp.SetEnabled(true)
	rp.OnSyncWindow(0, time.Now().Add(time.Hour))
	g.armed.Store(true)
	f, _ := canbus.NewStandard(0x205, []byte{1})
	_ = b.Send(context.Background(), &f)
	select {
	case <-g.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("clock not called for the synchronous PDO")
	}
	done := make(chan struct{})
	go func() { rp.SetEnabled(false); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Errorf("RPDO.SetEnabled has not returned after 1 s while the configured clock blocks")
	}
	close(g.release)
	<-done
}

// blockingError is an error of the application whose text does not
// return.
type blockingError struct{ hold chan struct{} }

func (e blockingError) Error() string { <-e.hold; return "read hook" }

// TestReadErrorNotFormatted (C1): the error of a read hook is not
// formatted on the goroutine that processes the SYNC, whose processing
// goes on and Close returns.
func TestReadErrorNotFormatted(t *testing.T) {
	a, _ := testbus.Pair(t)
	d := device(t, 5)
	configure(t, d, true, 1, Config{COBID: 0x185, TransmissionType: 1, Mapping: Mapping{{idxU8, 0, 8}}})
	hold := make(chan struct{})
	defer close(hold)
	d.OnRead(idxU8, 0, func(*od.Variable, []byte) ([]byte, error) { return nil, blockingError{hold} })
	tp := newTPDO(t, a, d, 1)
	tp.SetEnabled(true)
	done := make(chan struct{})
	go func() {
		defer close(done)
		tp.OnSyncWindow(0, deadline(t))
		_ = tp.Close()
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the text of a hook's error holds the TPDO")
	}
	if st := tp.Stats(); st.ReadErrors != 1 {
		t.Errorf("%+v, want 1 read error", st)
	}
}
