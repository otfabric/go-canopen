// SPDX-License-Identifier: MIT

package pdo

import (
	"testing"
	"time"

	"github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canopen/internal/testbus"
	"github.com/otfabric/go-canopen/od"
)

// TestRPDOBothReceiveHandlers: with a receive handler and a receive event
// handler, both get the PDO's data, each its own copy.
func TestRPDOBothReceiveHandlers(t *testing.T) {
	a, _ := testbus.Pair(t)
	d := device(t, 5)
	configure(t, d, false, 1, Config{COBID: 0x205, TransmissionType: 255, Mapping: Mapping{{idxU8, 0, 8}}})
	raw, events := make(chan []byte, 1), make(chan ReceiveEvent, 1)
	rp := newRPDO(t, a, d, 1,
		WithReceiveHandler(func(b []byte) { b[0] = 0xEE; raw <- b }),
		WithReceiveEventHandler(func(ev ReceiveEvent) { events <- ev }))
	rp.SetEnabled(true)
	f, _ := canbus.NewStandard(0x205, []byte{7})
	rp.onFrame(&f)
	if b := <-raw; len(b) != 1 {
		t.Errorf("receive handler data %v", b)
	}
	if ev := <-events; ev.Data[0] != 7 {
		t.Errorf("event data %v, want 7: the receive handler's change leaked", ev.Data)
	}
}

// TestRPDOQueueSyncHandsOff: a synchronous PDO whose mapped object has a
// write hook is written on the RPDO's goroutine, not on the goroutine
// that hands the SYNC over.
func TestRPDOQueueSyncHandsOff(t *testing.T) {
	a, _ := testbus.Pair(t)
	d := device(t, 5)
	configure(t, d, false, 1, Config{COBID: 0x205, TransmissionType: 1, Mapping: Mapping{{idxU8, 0, 8}}})
	entered, release := make(chan struct{}), make(chan struct{})
	d.OnWrite(idxU8, 0, func(*od.Variable, []byte) error { close(entered); <-release; return nil })
	rp := newRPDO(t, a, d, 1)
	rp.SetEnabled(true)
	f, _ := canbus.NewStandard(0x205, []byte{9})
	rp.onFrame(&f)
	done := make(chan struct{})
	go func() { rp.QueueSync(0, time.Now().Add(time.Hour)); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("QueueSync waits for the write hook")
	}
	<-entered
	close(release)
	eventually(t, "the PDO applied", func() bool { return rp.Stats().Applied == 1 })
}

// TestRPDOCloseAbandonsWriteHook: Close abandons a write hook that blocks
// and counts it.
func TestRPDOCloseAbandonsWriteHook(t *testing.T) {
	a, _ := testbus.Pair(t)
	d := device(t, 5)
	configure(t, d, false, 1, Config{COBID: 0x205, TransmissionType: 255, Mapping: Mapping{{idxU8, 0, 8}}})
	entered, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	d.OnWrite(idxU8, 0, func(*od.Variable, []byte) error { close(entered); <-release; return nil })
	rp := newRPDO(t, a, d, 1)
	rp.SetEnabled(true)
	f, _ := canbus.NewStandard(0x205, []byte{9})
	go rp.onFrame(&f)
	<-entered
	if err := rp.Close(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the write abandoned", func() bool { return rp.Stats().HandlerAbandoned == 1 })
}

// TestTPDOQueueSyncAfterClose: a SYNC handed to a closed TPDO is ignored.
func TestTPDOQueueSyncAfterClose(t *testing.T) {
	a, _ := testbus.Pair(t)
	d := device(t, 5)
	configure(t, d, true, 1, Config{COBID: 0x185, TransmissionType: 1, Mapping: Mapping{{idxU8, 0, 8}}})
	tp := newTPDO(t, a, d, 1)
	tp.SetEnabled(true)
	if err := tp.Close(); err != nil {
		t.Fatal(err)
	}
	tp.QueueSync(0, time.Now().Add(time.Hour))
	if st := tp.Stats(); st.Syncs != 0 {
		t.Errorf("%d SYNCs processed after Close", st.Syncs)
	}
}
