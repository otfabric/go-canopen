// SPDX-License-Identifier: MIT

package node_test

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canbus/virtual"
	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/internal/nettest"
	"github.com/otfabric/go-canopen/internal/testbus"
	"github.com/otfabric/go-canopen/nmt"
	"github.com/otfabric/go-canopen/node"
	"github.com/otfabric/go-canopen/usdo"
)

// fdPeer is a raw CAN FD port that sends NMT commands and USDO requests
// of client node 1 to node 5 and watches the node's USDO responses.
type fdPeer struct {
	t   *testing.T
	bus *canbus.Bus
	sub *canbus.Subscription
}

func newFDPeer(t *testing.T, bus *canbus.Bus) *fdPeer {
	t.Helper()
	sub, err := bus.Subscribe(canbus.WithFilters(canbus.FilterSet{Filters: []canbus.Filter{canbus.ExactStandard(canopen.FuncSDOTx + 5)}}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sub.Close() })
	return &fdPeer{t, bus, sub}
}

func (p *fdPeer) send(f canbus.Frame) {
	p.t.Helper()
	if err := p.bus.Send(context.Background(), &f); err != nil {
		p.t.Fatal(err)
	}
}

// nmt sends an NMT command (a CAN FD frame, as a CANopen FD master).
func (p *fdPeer) nmt(cmd canopen.NMTCommand, node canopen.NodeID) {
	p.t.Helper()
	f, err := canbus.NewStandard(canopen.FuncNMT, []byte{byte(cmd), byte(node)})
	if err != nil {
		p.t.Fatal(err)
	}
	p.send(nmt.ToFD(f, false))
}

// upload requests an upload of 0x1000 from node 5.
func (p *fdPeer) upload() {
	p.t.Helper()
	f, err := usdo.Frame(usdo.Message{Dest: usdo.Node(5), Cmd: usdo.CmdUpload, Session: 1, Index: 0x1000}, 1, false, false)
	if err != nil {
		p.t.Fatal(err)
	}
	p.send(f)
}

// answer reports whether the node answered within 50 ms.
func (p *fdPeer) answer() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := p.sub.Receive(ctx)
	return err == nil
}

// settle drops the responses still on their way and waits until the
// clock moved on: a stop command sent next carries a later receive
// timestamp than the last time the node enabled its server (a stop at
// that time cannot be ordered against it; Windows ticks coarsely).
func (p *fdPeer) settle() {
	for p.answer() {
	}
	t0 := time.Now()
	for !time.Now().After(t0) {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(time.Millisecond)
}

// TestNoUSDOAnswerAfterStopCommand: a USDO request that arrives after an
// NMT stop command is not answered (CiA 301 table 79: no SDO in Stopped,
// and USDO is CANopen FD's SDO), also when the node reports Stopped
// before its state change disabled the USDO server (here a slow log
// handler between the two). Regression: the USDO server followed the
// state change only, and answered such a request, as the SDO server did
// before v0.7.2.
func TestNoUSDOAnswerAfterStopCommand(t *testing.T) {
	ports := testbus.Ports(t, 2, virtual.WithFD())
	n := startNode(t, ports[0], fdDict(t, 5), node.WithFD(true), node.WithLogger(slog.New(slowStop{})))
	p := newFDPeer(t, ports[1])
	waitState(t, n, canopen.StatePreOperational)
	for p.upload(); !p.answer(); p.upload() {
	}
	// The command and a request right after it.
	p.settle()
	p.nmt(canopen.NMTStop, 5)
	p.upload()
	if p.answer() {
		t.Fatal("USDO response to a request after the stop command")
	}
	// A request once the node reports Stopped.
	waitState(t, n, canopen.StateStopped)
	p.upload()
	if p.answer() {
		t.Fatal("USDO response while Stopped")
	}
	if n.USDOServer().Enabled() {
		t.Fatal("USDO server enabled while Stopped")
	}
	// Pre-operational: the node answers again.
	p.nmt(canopen.NMTEnterPreOperational, 5)
	waitState(t, n, canopen.StatePreOperational)
	for p.upload(); !p.answer(); p.upload() {
	}
	// A stop of all nodes, then Operational: the node answers again.
	p.settle()
	p.nmt(canopen.NMTStop, 0)
	p.upload()
	if p.answer() {
		t.Fatal("USDO response to a request after a stop of all nodes")
	}
	p.nmt(canopen.NMTStart, 5)
	waitState(t, n, canopen.StateOperational)
	for p.upload(); !p.answer(); p.upload() {
	}
}

// TestNMTAuthorizerRefusesStopFD: on a CANopen FD node a refused stop
// changes nothing, and the USDO server, which disabled itself at the
// command, answers again before the command handler runs.
func TestNMTAuthorizerRefusesStopFD(t *testing.T) {
	ports := testbus.Ports(t, 2, virtual.WithFD())
	cmds := make(chan bool, 4)
	var n *node.Node
	n = startNode(t, ports[0], fdDict(t, 5), node.WithFD(true),
		node.WithNMTAuthorizer(func(_ context.Context, r nmt.CommandRequest) error {
			if r.Command == canopen.NMTStop {
				return errors.New("no")
			}
			return nil
		}),
		node.WithNMTCommandHandler(func(ev nmt.CommandEvent) {
			if ev.Command == canopen.NMTStop {
				cmds <- ev.Refused && n.USDOServer().Enabled()
			}
		}))
	p := newFDPeer(t, ports[1])
	waitState(t, n, canopen.StatePreOperational)
	p.settle()
	p.nmt(canopen.NMTStop, 5)
	if ok := <-cmds; !ok {
		t.Fatal("refused stop: the USDO server is not enabled when the command handler runs")
	}
	p.upload()
	if !p.answer() {
		t.Fatal("no USDO answer after a refused stop")
	}
	if n.State() != canopen.StatePreOperational {
		t.Fatalf("state %v after a refused stop", n.State())
	}
}

// TestUSDOStopFenceNodeID: the USDO server of a node follows the node-ID
// a reset gives it: a stop of the old node-ID no longer concerns it.
func TestUSDOStopFenceNodeID(t *testing.T) {
	ports := testbus.Ports(t, 2, virtual.WithFD())
	n := startNode(t, ports[0], fdDict(t, 6), node.WithFD(true))
	waitState(t, n, canopen.StatePreOperational)
	if err := n.SetNodeID(5); err != nil {
		t.Fatal(err)
	}
	if err := n.Reset(nettest.Ctx(t), nmt.ResetCommunication); err != nil {
		t.Fatal(err)
	}
	waitState(t, n, canopen.StatePreOperational)
	p := newFDPeer(t, ports[1])
	p.settle()
	p.nmt(canopen.NMTStop, 6)
	for p.upload(); !p.answer(); p.upload() {
	}
	if !n.USDOServer().Enabled() || n.State() != canopen.StatePreOperational {
		t.Fatal("a stop of the old node-ID stopped the node")
	}
}
