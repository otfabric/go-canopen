// SPDX-License-Identifier: MIT

package node_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-canbus/virtual"
	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/cdcf"
	"github.com/otfabric/go-canopen/internal/nettest"
	"github.com/otfabric/go-canopen/internal/testbus"
	"github.com/otfabric/go-canopen/nmt"
	"github.com/otfabric/go-canopen/node"
	"github.com/otfabric/go-canopen/od"
	"github.com/otfabric/go-canopen/sdo"
	"github.com/otfabric/go-canopen/store"
	"github.com/otfabric/go-canopen/usdo"
)

// resetComm resets the node's communication over the bus and waits for it.
func resetComm(t *testing.T, m *nmt.Master, n *node.Node) {
	t.Helper()
	before := n.Stats().Resets
	if err := m.Send(context.Background(), n.NodeID(), canopen.NMTResetCommunication); err != nil {
		t.Fatal(err)
	}
	nettest.Eventually(t, 5*time.Second, "the reset", func() bool {
		return n.Stats().Resets > before && n.Stats().State == canopen.StatePreOperational
	})
}

// TestHooksBoundedAcrossResets (C1, C6): a dictionary hook that does not
// return costs at most four goroutines, however often the node is reset
// and the object written again; once the hooks returned the object is
// served.
func TestHooksBoundedAcrossResets(t *testing.T) {
	buses := testbus.Ports(t, 2)
	d := nettest.Dict(t, 5, nil)
	hold := make(chan struct{})
	var running, most atomic.Int64
	d.OnWrite(nettest.IdxParam, 0, func(*od.Variable, []byte) error {
		most.Store(max(most.Load(), running.Add(1)))
		defer running.Add(-1)
		<-hold
		return nil
	})
	n := startNode(t, buses[0], d)
	c, err := sdo.NewClient(buses[1], 5, sdo.WithTimeout(30*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	m := nmt.NewMaster(buses[1])
	for range 10 {
		if err := c.WriteUint32(context.Background(), nettest.IdxParam, 0, 1); err == nil {
			t.Fatal("a download whose hook has not returned succeeded")
		}
		resetComm(t, m, n)
	}
	if k := most.Load(); k > 4 {
		t.Errorf("%d hooks ran at once, want at most 4", k)
	}
	// Objects without a hook of the application are served meanwhile.
	if _, err := c.Upload(context.Background(), 0x1000, 0); err != nil {
		t.Errorf("upload of 0x1000: %v", err)
	}
	close(hold)
	nettest.Eventually(t, 5*time.Second, "a download after the hooks returned", func() bool {
		return c.WriteUint32(context.Background(), nettest.IdxParam, 0, 7) == nil
	})
}

// TestSDOCountersAcrossResets: what the SDO servers of a node abandoned,
// refused and lost is counted over all of them, and Close closes the
// queue of their events once.
func TestSDOCountersAcrossResets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		buses := testbus.Ports(t, 2)
		d := nettest.Dict(t, 5, nil)
		hold := make(chan struct{})
		var events atomic.Int32
		n := startNode(t, buses[0], d, node.WithSDOServerOptions(
			sdo.WithTimeout(20*time.Millisecond),
			sdo.WithAuthorizer(func(context.Context, sdo.Request) error { <-hold; return nil }),
			sdo.WithEvents(func(ev sdo.Event) {
				if events.Add(1) == 1 {
					<-hold
				}
			})))
		c, err := sdo.NewClient(buses[1], 5, sdo.WithTimeout(100*time.Millisecond))
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		m := nmt.NewMaster(buses[1])
		for i := range 6 {
			want := canopen.AbortTimeout
			if i >= 4 {
				want = canopen.AbortLocalControl
			}
			if err := c.WriteUint32(context.Background(), nettest.IdxParam, 0, 1); !errors.Is(err, want) {
				t.Errorf("download %d: %v, want %v", i, err, want)
			}
			resetComm(t, m, n)
		}
		if st := n.Stats().SDO; st.HandlerAbandoned != 4 || st.Busy != 2 || st.Requests != 0 {
			t.Errorf("SDO %+v, want 4 abandoned, 2 busy and no request since the reset", st)
		}
		start := time.Now()
		_ = n.Close()
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("Close took %v", d)
		}
		// One event in the handler, eleven queued.
		if st := n.Stats().SDO; st.HandlerAbandoned != 5 || st.EventsDropped != 11 {
			t.Errorf("after Close: %d abandoned, %d events dropped, want 5 and 11", st.HandlerAbandoned, st.EventsDropped)
		}
		close(hold)
	})
}

// TestNodeCommandEventsCountedApart: the losses of the command handler are
// not mixed with those of the other handlers.
func TestNodeCommandEventsCountedApart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		buses := testbus.Ports(t, 2)
		hold := make(chan struct{})
		n := startNode(t, buses[0], nettest.Dict(t, 5, nil), node.WithEventQueue(2),
			node.WithNMTCommandHandler(func(nmt.CommandEvent) { <-hold }))
		m := nmt.NewMaster(buses[1])
		for range 7 {
			if err := m.Send(context.Background(), 5, canopen.NMTEnterPreOperational); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
		}
		if st := n.Stats(); st.EventsDropped != 0 || st.CommandEventsDropped != 4 {
			t.Errorf("dropped %d, commands %d, want 0 and 4", st.EventsDropped, st.CommandEventsDropped)
		}
		close(hold)
	})
}

// committingStore saves and then fails.
type committingStore struct {
	store.Memory
	fail func() error
	load error
}

func (s *committingStore) Load() ([]cdcf.Entry, error) {
	if s.load != nil {
		return nil, s.load
	}
	return s.Memory.Load()
}

func (s *committingStore) Save(e []cdcf.Entry) error {
	if err := s.Memory.Save(e); err != nil {
		return err
	}
	return s.fail()
}

// TestFailedSaveIsUncertain (C9): a Save that fails, or does not return
// normally, after it replaced the values is reported as uncertain; a Load
// that fails is not, since nothing was saved.
func TestFailedSaveIsUncertain(t *testing.T) {
	errIO := errors.New("directory not synced")
	for _, tc := range []struct {
		name      string
		s         *committingStore
		uncertain bool
		cause     error
	}{
		{"error", &committingStore{fail: func() error { return errIO }}, true, errIO},
		{"panic", &committingStore{fail: func() error { panic("save") }}, true, canopen.AbortHardware},
		{"load", &committingStore{fail: func() error { return nil }}, false, errIO},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := nettest.Dict(t, 5, nil)
			if err := store.AddObjects(d); err != nil {
				t.Fatal(err)
			}
			n, err := node.New(testbus.Ports(t, 1)[0], d, node.WithStore(tc.s))
			if err != nil {
				t.Fatal(err)
			}
			if !tc.uncertain {
				tc.s.load = errIO
			}
			for _, f := range []func(uint8) error{n.SaveParameters, n.RestoreDefaults} {
				if err := f(store.All); !errors.Is(err, tc.cause) || errors.Is(err, node.ErrStoreUncertain) != tc.uncertain {
					t.Errorf("%v, want uncertain %v", err, tc.uncertain)
				}
			}
			if saved := tc.s.Saves() > 0; saved != tc.uncertain {
				t.Errorf("saved %v", saved)
			}
		})
	}
}

// TestFDResetEndsTransfer: a USDO download open at an NMT reset
// communication has ended: its last segment after the boot-up writes
// nothing.
func TestFDResetEndsTransfer(t *testing.T) {
	ports := testbus.Ports(t, 2, virtual.WithFD())
	d := fdDict(t, 5)
	n := startNode(t, ports[0], d, node.WithFD(true))
	p := newFDPeer(t, ports[1])
	waitState(t, n, canopen.StatePreOperational)
	send := func(m usdo.Message) {
		t.Helper()
		f, err := usdo.Frame(m, 1, false, false)
		if err != nil {
			t.Fatal(err)
		}
		p.send(f)
	}
	for p.upload(); !p.answer(); p.upload() { // until the server answers
	}
	p.settle()
	send(usdo.Message{Dest: usdo.Node(5), Cmd: usdo.CmdDownloadInit, Session: 1, Index: 0x1017, Size: 2})
	nettest.Eventually(t, 5*time.Second, "the transfer open", func() bool { return n.USDOServer().Sessions() == 1 })
	before := n.Stats().Resets
	p.nmt(canopen.NMTResetCommunication, 5)
	nettest.Eventually(t, 5*time.Second, "the reset", func() bool {
		return n.Stats().Resets > before && n.USDOServer().Enabled() && n.State() == canopen.StatePreOperational
	})
	if s := n.USDOServer().Sessions(); s != 0 {
		t.Errorf("%d sessions after the reset", s)
	}
	aborts := n.Stats().USDO.AbortsSent
	send(usdo.Message{Dest: usdo.Node(5), Cmd: usdo.CmdDownloadLast, Session: 1, Data: []byte{0x34, 0x12}})
	nettest.Eventually(t, 5*time.Second, "an abort", func() bool { return n.Stats().USDO.AbortsSent > aborts })
	if v, _ := d.GetUint(0x1017, 0); v == 0x1234 || n.Stats().USDO.Downloads != 0 {
		t.Errorf("0x1017 = 0x%X written by a transfer from before the reset", v)
	}
}
