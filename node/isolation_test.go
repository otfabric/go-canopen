// SPDX-License-Identifier: MIT

package node_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/cdcf"
	"github.com/otfabric/go-canopen/internal/nettest"
	"github.com/otfabric/go-canopen/internal/testbus"
	"github.com/otfabric/go-canopen/nmt"
	"github.com/otfabric/go-canopen/node"
	"github.com/otfabric/go-canopen/od"
	"github.com/otfabric/go-canopen/pdo"
	"github.com/otfabric/go-canopen/sdo"
	"github.com/otfabric/go-canopen/store"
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

// syncConsumerDict: node 5 consumes SYNC (0x80) and sends TPDO1 (IdxIn8) and
// TPDO2 (IdxIn32) on every SYNC.
func syncConsumerDict(t *testing.T) *od.Dictionary {
	t.Helper()
	d := nettest.Dict(t, 5, nil)
	for _, w := range []struct {
		index uint16
		sub   uint8
		x     uint64
	}{
		{od.IndexCOBIDSync, 0, 0x80},
		{pdo.CommIndex(true, 1), 1, 0x185 | uint64(canopen.COBInvalid)},
		{pdo.MappingIndex(true, 1), 0, 0},
		{pdo.MappingIndex(true, 1), 1, uint64(nettest.IdxIn8)<<16 | 8},
		{pdo.MappingIndex(true, 1), 0, 1},
		{pdo.CommIndex(true, 1), 2, 1},
		{pdo.CommIndex(true, 1), 1, 0x185},
		{pdo.CommIndex(true, 2), 1, 0x285 | uint64(canopen.COBInvalid)},
		{pdo.MappingIndex(true, 2), 0, 0},
		{pdo.MappingIndex(true, 2), 1, uint64(nettest.IdxIn32)<<16 | 32},
		{pdo.MappingIndex(true, 2), 0, 1},
		{pdo.CommIndex(true, 2), 2, 1},
		{pdo.CommIndex(true, 2), 1, 0x285},
	} {
		if err := d.SetUint(w.index, w.sub, w.x); err != nil {
			t.Fatal(err)
		}
	}
	return d
}

// TestReceivedSyncWhileHookBlocks (C1): a read hook of TPDO1's mapped
// object blocks in the processing of a received SYNC; TPDO2 is sent for
// each of the SYNCs that follow.
func TestReceivedSyncWhileHookBlocks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		buses := testbus.Ports(t, 2)
		d := syncConsumerDict(t)
		g := newHoldGate()
		d.OnRead(nettest.IdxIn8, 0, func(_ *od.Variable, stored []byte) ([]byte, error) {
			g.block()
			return stored, nil
		})
		n := startNode(t, buses[0], d)
		operational(t, buses[1], n)
		sub, _ := buses[1].Subscribe(canbus.WithFilters(canbus.FilterSet{Filters: []canbus.Filter{{ID: 0x285, Mask: 0x7FF}}}))
		defer sub.Close()
		syncF, _ := canbus.NewStandard(0x80, nil)
		g.armed.Store(true)
		_ = buses[1].Send(context.Background(), &syncF)
		<-g.entered
		synctest.Wait()
		for len(sub.Frames()) > 0 {
			<-sub.Frames()
		}
		for range 10 {
			time.Sleep(10 * time.Millisecond)
			_ = buses[1].Send(context.Background(), &syncF)
		}
		time.Sleep(10 * time.Millisecond)
		synctest.Wait()
		if got := len(sub.Frames()); got != 10 {
			t.Errorf("%d TPDO2 for 10 received SYNCs while TPDO1's read hook blocks, want 10", got)
		}
		close(g.release)
		synctest.Wait()
	})
}

// TestNodeCloseWhileSDOHookBlocks (C11): a write hook reached by an SDO
// download blocks; Node.Close returns.
func TestNodeCloseWhileSDOHookBlocks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		buses := testbus.Ports(t, 2)
		d := nettest.Dict(t, 5, nil)
		g := newHoldGate()
		d.OnWrite(nettest.IdxParam, 0, func(*od.Variable, []byte) error { g.block(); return nil })
		n := startNode(t, buses[0], d)
		c, err := sdo.NewClient(buses[1], 5, sdo.WithTimeout(100*time.Millisecond))
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		g.armed.Store(true)
		go func() { _ = c.WriteUint32(context.Background(), nettest.IdxParam, 0, 1) }()
		<-g.entered
		done := make(chan struct{})
		go func() { _ = n.Close(); close(done) }()
		time.Sleep(10 * time.Second)
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Errorf("Node.Close has not returned after 10 s while a write hook (peer's SDO download) blocks")
		}
		close(g.release)
		<-done
	})
}

// reenteringStore calls SaveParameters from Save.
type reenteringStore struct {
	store.Memory
	n   *node.Node
	arm atomic.Bool
	err chan error
}

func (s *reenteringStore) Save(e []cdcf.Entry) error {
	if s.arm.CompareAndSwap(true, false) {
		s.err <- s.n.SaveParameters(store.All)
	}
	return s.Memory.Save(e)
}

// TestSaveParametersFromSave (C2): SaveParameters called from the store's
// Save fails at once with canopen.ErrBusy. Real time: a sync.Mutex wait
// is not durable in a synctest bubble.
func TestSaveParametersFromSave(t *testing.T) {
	buses := testbus.Ports(t, 1)
	d := nettest.Dict(t, 5, nil)
	if err := store.AddObjects(d); err != nil {
		t.Fatal(err)
	}
	s := &reenteringStore{err: make(chan error, 1)}
	n, err := node.New(buses[0], d, node.WithStore(s))
	if err != nil {
		t.Fatal(err)
	}
	s.n = n
	s.arm.Store(true)
	outer := make(chan error, 1)
	go func() { outer <- n.SaveParameters(store.All) }()
	select {
	case err := <-s.err:
		if !errors.Is(err, canopen.ErrBusy) {
			t.Errorf("SaveParameters from Save = %v, want ErrBusy", err)
		}
	case <-time.After(time.Second):
		t.Fatal("SaveParameters from Save has not returned after 1 s")
	}
	if err := <-outer; err != nil {
		t.Errorf("SaveParameters = %v", err)
	}
}

// holdingStore blocks its first Save once armed.
type holdingStore struct {
	store.Memory
	g *holdGate
}

func (s *holdingStore) Save(e []cdcf.Entry) error { s.g.block(); return s.Memory.Save(e) }

// TestNMTWhileSaveBlocks (C1, C9): a Save started by an SDO "save" blocks;
// an NMT reset and the stop after it are executed.
func TestNMTWhileSaveBlocks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		buses := testbus.Ports(t, 2)
		d := nettest.Dict(t, 5, nil)
		if err := store.AddObjects(d); err != nil {
			t.Fatal(err)
		}
		g := newHoldGate()
		n := startNode(t, buses[0], d, node.WithStore(&holdingStore{g: g}))
		c, err := sdo.NewClient(buses[1], 5, sdo.WithTimeout(100*time.Millisecond))
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		g.armed.Store(true)
		go func() { _ = c.WriteUint32(context.Background(), store.IndexStore, 1, store.SignatureSave) }()
		<-g.entered
		m := nmt.NewMaster(buses[1])
		_ = m.Send(context.Background(), 5, canopen.NMTResetCommunication)
		time.Sleep(100 * time.Millisecond)
		_ = m.Send(context.Background(), 5, canopen.NMTStop)
		time.Sleep(time.Second)
		synctest.Wait()
		if st := n.State(); st != canopen.StateStopped {
			t.Errorf("state 1 s after NMT reset and stop while a peer-started Save blocks: %s, want stopped", st)
		}
		close(g.release)
		synctest.Wait()
	})
}
