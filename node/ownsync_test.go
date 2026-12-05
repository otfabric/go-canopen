// SPDX-License-Identifier: MIT

package node_test

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/internal/nettest"
	"github.com/otfabric/go-canopen/internal/testbus"
	"github.com/otfabric/go-canopen/nmt"
	"github.com/otfabric/go-canopen/node"
	"github.com/otfabric/go-canopen/od"
	"github.com/otfabric/go-canopen/pdo"
)

// The containment of COP-1 (policy 1.8): the node's SYNC producer only
// sends; the PDOs process the node's own SYNC on a goroutine of their
// own, and SYNCs that arrive while they still process one are coalesced
// and counted. Each test runs in a testing/synctest bubble: the producer's
// period takes fake time, so the counts are exact, and a goroutine left
// behind fails the test.

// syncDict returns a dictionary of node 5 that produces SYNC every 10 ms
// and sends TPDO 1 (COB-ID 0x185, type 1: every SYNC) with IdxIn8.
func syncDict(t *testing.T) *od.Dictionary {
	t.Helper()
	d := nettest.Dict(t, 5, nil)
	for _, w := range []struct {
		index uint16
		sub   uint8
		x     uint64
	}{
		{od.IndexCOBIDSync, 0, uint64(canopen.COBGenerate | 0x80)},
		{od.IndexCyclePeriod, 0, 10_000},
		{pdo.CommIndex(true, 1), 1, 0x185 | uint64(canopen.COBInvalid)},
		{pdo.MappingIndex(true, 1), 0, 0},
		{pdo.MappingIndex(true, 1), 1, uint64(nettest.IdxIn8)<<16 | 8},
		{pdo.MappingIndex(true, 1), 0, 1},
		{pdo.CommIndex(true, 1), 2, 1},
		{pdo.CommIndex(true, 1), 1, 0x185},
	} {
		if err := d.SetUint(w.index, w.sub, w.x); err != nil {
			t.Fatal(err)
		}
	}
	return d
}

// operational starts n's PDOs with an NMT start command.
func operational(t *testing.T, bus canopen.Bus, n *node.Node) {
	t.Helper()
	if err := nmt.NewMaster(bus).Send(context.Background(), 5, canopen.NMTStart); err != nil {
		t.Fatal(err)
	}
	for n.State() != canopen.StateOperational {
		synctest.Wait()
		time.Sleep(time.Millisecond)
	}
}

// TestOwnSyncKeepsPeriodWhileHookBlocks (C1): a read hook of a mapped
// object blocks in the processing of the node's own SYNC. The producer
// keeps its 10 ms period: 9 SYNCs in 95 ms. The first waits for the
// TPDO, the 8 after it replace it in turn and are counted by the TPDO. Released, the
// PDOs send the blocked SYNC's TPDO and then the latest SYNC's, and the
// next SYNCs are processed one by one, with nothing more coalesced.
func TestOwnSyncKeepsPeriodWhileHookBlocks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		buses := testbus.Ports(t, 2)
		d := syncDict(t)
		entered, release := make(chan struct{}), make(chan struct{})
		var block atomic.Bool
		d.OnRead(nettest.IdxIn8, 0, func(_ *od.Variable, stored []byte) ([]byte, error) {
			if block.CompareAndSwap(true, false) {
				close(entered)
				<-release
			}
			return stored, nil
		})
		n := startNode(t, buses[0], d)
		operational(t, buses[1], n)
		synctest.Wait()
		block.Store(true)
		<-entered
		synctest.Wait()
		before := n.Stats()
		time.Sleep(95 * time.Millisecond)
		synctest.Wait()
		during := n.Stats()
		if got := during.SYNCProducer.Sent - before.SYNCProducer.Sent; got != 9 {
			t.Errorf("%d SYNCs sent in 95 ms while the hook blocked, want 9", got)
		}
		if got := during.TPDO[1].SyncsDropped; got != 8 {
			t.Errorf("%d SYNCs coalesced, want 8", got)
		}
		if during.TPDO[1].Sent != before.TPDO[1].Sent {
			t.Errorf("TPDO sent while its read hook blocked: %+v", during.TPDO[1])
		}
		close(release)
		synctest.Wait()
		after := n.Stats()
		if got := after.TPDO[1].Sent - during.TPDO[1].Sent; got != 2 {
			t.Errorf("%d TPDOs sent after the release, want 2 (the blocked SYNC's and the latest's)", got)
		}
		time.Sleep(50 * time.Millisecond)
		synctest.Wait()
		end := n.Stats()
		if end.TPDO[1].SyncsDropped != 8 || end.TPDO[1].Sent-after.TPDO[1].Sent != end.SYNCProducer.Sent-after.SYNCProducer.Sent {
			t.Errorf("after the release: %d coalesced, %d TPDOs for %d SYNCs", end.TPDO[1].SyncsDropped,
				end.TPDO[1].Sent-after.TPDO[1].Sent, end.SYNCProducer.Sent-after.SYNCProducer.Sent)
		}
		if err := n.Close(); err != nil {
			t.Fatal(err)
		}
	})
}

// TestOwnSyncHookClosesNode (C4): a read hook closes the node during the
// processing of its own SYNC: Close returns, and the node's goroutines
// end (the bubble fails the test otherwise).
func TestOwnSyncHookClosesNode(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		buses := testbus.Ports(t, 2)
		d := syncDict(t)
		var n *node.Node
		var arm atomic.Bool
		closed := make(chan error, 1)
		d.OnRead(nettest.IdxIn8, 0, func(_ *od.Variable, stored []byte) ([]byte, error) {
			if arm.CompareAndSwap(true, false) {
				closed <- n.Close()
			}
			return stored, nil
		})
		n = startNode(t, buses[0], d)
		operational(t, buses[1], n)
		arm.Store(true)
		if err := <-closed; err != nil {
			t.Fatalf("Close from the read hook: %v", err)
		}
		if err := n.Close(); err != nil {
			t.Fatal(err)
		}
		sent := n.Stats().SYNCProducer.Sent
		time.Sleep(50 * time.Millisecond)
		if got := n.Stats().SYNCProducer.Sent; got != sent {
			t.Errorf("%d SYNCs sent after Close", got-sent)
		}
	})
}
