// SPDX-License-Identifier: MIT

package node_test

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/internal/nettest"
	"github.com/otfabric/go-canopen/internal/testbus"
	"github.com/otfabric/go-canopen/nmt"
	"github.com/otfabric/go-canopen/node"
	"github.com/otfabric/go-canopen/od"
	"github.com/otfabric/go-canopen/pdo"
)

// slowState is a log handler that takes 100 ms to log every NMT state
// change. The NMT slave logs a change after it took the state; before
// v0.8.0 the node switched its services only after that, so the slow
// log held the node in a state whose services did not run.
type slowState struct{}

func (slowState) Enabled(context.Context, slog.Level) bool { return true }
func (slowState) Handle(_ context.Context, r slog.Record) error {
	if r.Message == "nmt state" {
		time.Sleep(100 * time.Millisecond)
	}
	return nil
}
func (h slowState) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h slowState) WithGroup(string) slog.Handler      { return h }

// rpdoDict is a dictionary of node 5 whose RPDO 1 (0x205, event-driven)
// maps IdxOut8, with a heartbeat every 10 ms.
func rpdoDict(t *testing.T) *od.Dictionary {
	t.Helper()
	d := nettest.Dict(t, 5, func(c *od.Config) { c.HeartbeatMs = 10 })
	for _, w := range []struct {
		index uint16
		sub   uint8
		x     uint64
	}{
		{pdo.CommIndex(false, 1), 1, 0x205 | uint64(canopen.COBInvalid)},
		{pdo.MappingIndex(false, 1), 0, 0},
		{pdo.MappingIndex(false, 1), 1, uint64(nettest.IdxOut8)<<16 | 8},
		{pdo.MappingIndex(false, 1), 0, 1},
		{pdo.CommIndex(false, 1), 2, 255},
		{pdo.CommIndex(false, 1), 1, 0x205},
	} {
		if err := d.SetUint(w.index, w.sub, w.x); err != nil {
			t.Fatal(err)
		}
	}
	return d
}

// statePeer is a master's view of node 5: it sends NMT commands and
// RPDO 1, and watches the node's heartbeat.
type statePeer struct {
	t   *testing.T
	bus *canbus.Bus
	hb  *canbus.Subscription
	d   *od.Dictionary
}

func newStatePeer(t *testing.T, bus *canbus.Bus, d *od.Dictionary) *statePeer {
	t.Helper()
	hb, err := bus.Subscribe(canbus.WithFilters(canbus.FilterSet{Filters: []canbus.Filter{canbus.ExactStandard(canopen.FuncHeartbeat + 5)}}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hb.Close() })
	return &statePeer{t, bus, hb, d}
}

func (p *statePeer) send(id canbus.ID, data ...byte) {
	p.t.Helper()
	f, err := canbus.NewStandard(id, data)
	if err != nil {
		p.t.Fatal(err)
	}
	if err := p.bus.Send(context.Background(), &f); err != nil {
		p.t.Fatal(err)
	}
}

// heartbeat waits for the first heartbeat of the node reporting st.
func (p *statePeer) heartbeat(st canopen.NMTState) {
	p.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		f, err := p.hb.Receive(ctx)
		if err != nil {
			p.t.Fatalf("no heartbeat %v: %v", st, err)
		}
		if f.Len == 1 && canopen.NMTState(f.Data[0]&0x7F) == st {
			return
		}
	}
}

// applied reports whether the node applies RPDO 1 with v within d.
func (p *statePeer) applied(v uint8, d time.Duration) bool {
	p.send(0x205, v)
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if x, _ := p.d.GetUint(nettest.IdxOut8, 0); x == uint64(v) {
			return true
		}
		time.Sleep(time.Millisecond)
	}
	return false
}

// TestStateFollowsServices: what the node reports of its NMT state (its
// heartbeat, Node.State) is never ahead of its services. Once it reports
// Operational its RPDOs apply what they receive (a master that waits for
// the Operational heartbeat and then sends its process data loses
// nothing), and once it reports Stopped or Pre-operational they no
// longer do. Regression: the NMT slave took the state, logged it and
// only then called the node, which enabled and disabled the PDOs; with a
// slow log handler (here 100 ms) the node reported Operational with its
// RPDOs off, and Stopped with them on.
func TestStateFollowsServices(t *testing.T) {
	ports := testbus.Ports(t, 2)
	d := rpdoDict(t)
	n := startNode(t, ports[0], d, node.WithLogger(slog.New(slowState{})))
	p := newStatePeer(t, ports[1], d)
	waitState(t, n, canopen.StatePreOperational)

	// Operational, as the heartbeat reports it.
	p.send(canopen.FuncNMT, byte(canopen.NMTStart), 5)
	p.heartbeat(canopen.StateOperational)
	if !p.applied(1, time.Second) {
		t.Fatal("RPDO not applied after the Operational heartbeat")
	}
	// Stopped, as the heartbeat reports it.
	p.send(canopen.FuncNMT, byte(canopen.NMTStop), 5)
	p.heartbeat(canopen.StateStopped)
	if p.applied(2, 200*time.Millisecond) {
		t.Fatal("RPDO applied after the Stopped heartbeat")
	}
	// Operational, as Node.State reports it.
	p.send(canopen.FuncNMT, byte(canopen.NMTStart), 5)
	for n.State() != canopen.StateOperational {
		time.Sleep(time.Millisecond)
	}
	if !p.applied(3, time.Second) {
		t.Fatal("RPDO not applied once the node reports Operational")
	}
	// Pre-operational, as Node.State reports it.
	p.send(canopen.FuncNMT, byte(canopen.NMTEnterPreOperational), 5)
	for n.State() != canopen.StatePreOperational {
		time.Sleep(time.Millisecond)
	}
	if p.applied(4, 200*time.Millisecond) {
		t.Fatal("RPDO applied once the node reports Pre-operational")
	}
	// A local change: SetState returns once the state and its services
	// switched.
	if err := n.SetState(canopen.StateOperational); err != nil {
		t.Fatal(err)
	}
	if !p.applied(5, time.Second) {
		t.Fatal("RPDO not applied after SetState(Operational) returned")
	}
}

// TestStateHandlerSeesServices: the node's state handler runs once the
// node took the state and switched its services: a handler that reacts
// to Operational finds the RPDOs applying, one that reacts to Stopped
// finds them off.
func TestStateHandlerSeesServices(t *testing.T) {
	ports := testbus.Ports(t, 2)
	d := rpdoDict(t)
	var p *statePeer
	results := make(chan string, 4)
	n := startNode(t, ports[0], d, node.WithStateHandler(func(sc nmt.StateChange) {
		switch sc.To {
		case canopen.StateOperational:
			if !p.applied(1, time.Second) {
				results <- "RPDO off in the state handler of Operational"
				return
			}
		case canopen.StateStopped:
			if p.applied(2, 100*time.Millisecond) {
				results <- "RPDO on in the state handler of Stopped"
				return
			}
		default:
			return
		}
		results <- ""
	}))
	p = newStatePeer(t, ports[1], d)
	waitState(t, n, canopen.StatePreOperational)
	for _, cmd := range []canopen.NMTCommand{canopen.NMTStart, canopen.NMTStop} {
		p.send(canopen.FuncNMT, byte(cmd), 5)
		if r := <-results; r != "" {
			t.Fatal(r)
		}
	}
}

// TestConcurrentStateChanges: NMT commands and local changes from
// several goroutines are made one at a time; whatever their order, the
// services follow the state the node reports once they are done (the
// state of the last transition, not of the last handler to run).
func TestConcurrentStateChanges(t *testing.T) {
	ports := testbus.Ports(t, 2)
	d := rpdoDict(t)
	n := startNode(t, ports[0], d)
	p := newStatePeer(t, ports[1], d)
	waitState(t, n, canopen.StatePreOperational)
	states := []canopen.NMTState{canopen.StateOperational, canopen.StatePreOperational, canopen.StateStopped}
	cmds := []canopen.NMTCommand{canopen.NMTStart, canopen.NMTEnterPreOperational, canopen.NMTStop}
	for round := range 12 {
		var wg sync.WaitGroup
		for g := range 3 {
			wg.Go(func() {
				for i := range 5 {
					if (g+i+round)%2 == 0 {
						_ = n.SetState(states[(g+i)%3])
					} else {
						p.send(canopen.FuncNMT, byte(cmds[(g+i+1)%3]), 5)
					}
				}
			})
		}
		wg.Wait()
		// Let the commands on their way be executed, then check the
		// state that holds.
		time.Sleep(50 * time.Millisecond)
		st := n.State()
		on := p.applied(uint8(round+10), 100*time.Millisecond)
		if n.State() != st {
			t.Fatalf("round %d: state %v changed to %v without a command", round, st, n.State())
		}
		if on != (st == canopen.StateOperational) {
			t.Fatalf("round %d: state %v, RPDO applied %v", round, st, on)
		}
	}
}

// TestCloseFromStateHandler: a state handler may close the node at a
// state change; the transition is complete (the slave released it before
// the handler), Close returns, and the node changes no state afterwards.
func TestCloseFromStateHandler(t *testing.T) {
	nettest.CheckLeaks(t)
	ports := testbus.Ports(t, 2)
	d := rpdoDict(t)
	closed := make(chan struct{})
	var n *node.Node
	n = startNode(t, ports[0], d, node.WithStateHandler(func(sc nmt.StateChange) {
		if sc.To == canopen.StateOperational {
			_ = n.Close()
			close(closed)
		}
	}))
	p := newStatePeer(t, ports[1], d)
	waitState(t, n, canopen.StatePreOperational)
	p.send(canopen.FuncNMT, byte(canopen.NMTStart), 5)
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close from the state handler did not return")
	}
	if err := n.SetState(canopen.StateStopped); !errors.Is(err, canopen.ErrClosed) {
		t.Fatalf("SetState after Close: %v", err)
	}
	if n.State() != canopen.StateOperational {
		t.Fatalf("state %v after Close", n.State())
	}
	_ = n.Close()
}

// TestCloseDuringStateChanges: Close while goroutines change the state
// ends every service; the changes then fail with ErrClosed and no
// goroutine is left.
func TestCloseDuringStateChanges(t *testing.T) {
	nettest.CheckLeaks(t)
	ports := testbus.Ports(t, 2)
	n, err := node.New(ports[0], rpdoDict(t))
	if err != nil {
		t.Fatal(err)
	}
	if err := n.Start(); err != nil {
		t.Fatal(err)
	}
	p := newStatePeer(t, ports[1], nil)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for g := range 3 {
		wg.Go(func() {
			states := []canopen.NMTState{canopen.StateOperational, canopen.StateStopped, canopen.StatePreOperational}
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				if g == 0 {
					p.send(canopen.FuncNMT, byte(canopen.NMTStart), 0)
					time.Sleep(time.Millisecond)
					continue
				}
				_ = n.SetState(states[(g+i)%3])
			}
		})
	}
	time.Sleep(50 * time.Millisecond)
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	if err := n.SetState(canopen.StateOperational); !errors.Is(err, canopen.ErrClosed) {
		t.Fatalf("SetState after Close: %v", err)
	}
	close(stop)
	wg.Wait()
}

// TestOperationalWithUnusablePDO: a PDO whose configuration is not
// usable (here RPDO 2 maps an object the dictionary lacks, set before
// the node checks writes) is inactive, and the node enters Operational
// with the PDOs that are usable: CiA 301 has a PDO that is not valid not
// exist, and a mapping error refused when it is written (SDO abort
// 0604 0041h or 0604 0042h), so entering Operational has no PDO failure
// to report. The node logs the unusable configuration.
func TestOperationalWithUnusablePDO(t *testing.T) {
	ports := testbus.Ports(t, 2)
	d := rpdoDict(t)
	for _, w := range []struct {
		index uint16
		sub   uint8
		x     uint64
	}{
		{pdo.CommIndex(false, 2), 1, 0x305 | uint64(canopen.COBInvalid)},
		{pdo.MappingIndex(false, 2), 0, 0},
		{pdo.MappingIndex(false, 2), 1, uint64(0x2FFF)<<16 | 8},
		{pdo.MappingIndex(false, 2), 0, 1},
		{pdo.CommIndex(false, 2), 2, 255},
		{pdo.CommIndex(false, 2), 1, 0x305},
	} {
		if err := d.SetUint(w.index, w.sub, w.x); err != nil {
			t.Fatal(err)
		}
	}
	var logged sync.Map
	n := startNode(t, ports[0], d, node.WithLogger(slog.New(recordLog{&logged})))
	p := newStatePeer(t, ports[1], d)
	waitState(t, n, canopen.StatePreOperational)
	// Log records reach the handler on a goroutine of their own.
	nettest.Eventually(t, 3*time.Second, "the unusable PDO configuration logged", func() bool {
		_, ok := logged.Load("PDO configuration not usable, PDO inactive")
		return ok
	})
	p.send(canopen.FuncNMT, byte(canopen.NMTStart), 5)
	p.heartbeat(canopen.StateOperational)
	if !p.applied(7, time.Second) {
		t.Fatal("the usable RPDO does not apply in Operational")
	}
	p.send(0x305, 9)
	time.Sleep(20 * time.Millisecond)
	if st := n.RPDO(2).Stats(); st.Applied != 0 || n.State() != canopen.StateOperational {
		t.Fatalf("unusable RPDO: %+v, state %v", st, n.State())
	}
}

// recordLog records the messages logged.
type recordLog struct{ m *sync.Map }

func (recordLog) Enabled(context.Context, slog.Level) bool { return true }
func (h recordLog) Handle(_ context.Context, r slog.Record) error {
	h.m.Store(r.Message, true)
	return nil
}
func (h recordLog) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h recordLog) WithGroup(string) slog.Handler      { return h }
