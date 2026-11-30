// SPDX-License-Identifier: MIT

package node_test

import (
	"context"
	"errors"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/internal/nettest"
	"github.com/otfabric/go-canopen/lss"
	"github.com/otfabric/go-canopen/nmt"
	"github.com/otfabric/go-canopen/node"
	"github.com/otfabric/go-canopen/od"
	"github.com/otfabric/go-canopen/sdo"
	"github.com/otfabric/go-canopen/usdo"
)

func authCtx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// A refused NMT command changes nothing, and after a refused reset the
// node's SDO server answers again (it fenced itself at the command).
func TestNMTAuthorizerRefuses(t *testing.T) {
	r := newRig(t, 1)
	cmds := make(chan nmt.CommandEvent, 16)
	var resets atomic.Int32
	n := startNode(t, r.buses[1], nettest.Dict(t, 5, nil),
		node.WithNMTAuthorizer(func(context.Context, nmt.CommandRequest) error { return errors.New("no") }),
		node.WithNMTCommandHandler(func(ev nmt.CommandEvent) { cmds <- ev }),
		node.WithStateHandler(func(sc nmt.StateChange) {
			if sc.To == canopen.StateInitialising {
				resets.Add(1)
			}
		}))
	waitState(t, n, canopen.StatePreOperational)
	resets.Store(0)
	ctx := authCtx(t)
	c := mustSDO(t, r.m, 5)
	for _, cmd := range []canopen.NMTCommand{canopen.NMTStart, canopen.NMTStop, canopen.NMTResetCommunication, canopen.NMTResetNode, canopen.NMTEnterPreOperational} {
		if err := r.m.NMT(ctx, 5, cmd); err != nil {
			t.Fatal(err)
		}
		ev := <-cmds
		if !ev.Refused || ev.Command != cmd {
			t.Fatalf("%v: event %+v", cmd, ev)
		}
		// The SDO server answers after every refused command.
		if _, err := c.Upload(ctx, 0x1000, 0); err != nil {
			t.Fatalf("after refused %v: %v", cmd, err)
		}
		if n.State() != canopen.StatePreOperational || resets.Load() != 0 {
			t.Fatalf("after refused %v: state %v, resets %d", cmd, n.State(), resets.Load())
		}
	}
}

func TestNMTAuthorizerAllows(t *testing.T) {
	r := newRig(t, 1)
	var asked atomic.Int32
	n := startNode(t, r.buses[1], nettest.Dict(t, 5, nil),
		node.WithNMTAuthorizer(func(context.Context, nmt.CommandRequest) error { asked.Add(1); return nil }))
	waitState(t, n, canopen.StatePreOperational)
	ctx := authCtx(t)
	if err := r.m.NMT(ctx, 5, canopen.NMTStart); err != nil {
		t.Fatal(err)
	}
	waitState(t, n, canopen.StateOperational)
	if err := r.m.NMT(ctx, 0, canopen.NMTResetCommunication); err != nil {
		t.Fatal(err)
	}
	waitState(t, n, canopen.StatePreOperational)
	if _, err := mustSDO(t, r.m, 5).Upload(ctx, 0x1000, 0); err != nil {
		t.Fatal(err)
	}
	if asked.Load() != 2 {
		t.Fatalf("asked %d", asked.Load())
	}
}

// The command handler sees every command without an Authorizer, and a
// handler that does not return normally changes nothing.
func TestNMTCommandHandler(t *testing.T) {
	r := newRig(t, 1)
	var calls atomic.Int32
	n := startNode(t, r.buses[1], nettest.Dict(t, 5, nil), node.WithNMTCommandHandler(func(ev nmt.CommandEvent) {
		if ev.Refused {
			t.Errorf("refused without an Authorizer: %+v", ev)
		}
		if calls.Add(1) == 1 {
			runtime.Goexit()
		}
		panic("handler")
	}))
	waitState(t, n, canopen.StatePreOperational)
	ctx := authCtx(t)
	if err := r.m.NMT(ctx, 5, canopen.NMTStart); err != nil {
		t.Fatal(err)
	}
	waitState(t, n, canopen.StateOperational)
	if err := r.m.NMT(ctx, 5, canopen.NMTStop); err != nil {
		t.Fatal(err)
	}
	waitState(t, n, canopen.StateStopped)
}

// The SDO server's Authorizer is in force in a node: a refused download
// reaches nothing, an upload is allowed.
func TestSDOAuthorizerInNode(t *testing.T) {
	r := newRig(t, 1)
	d := nettest.Dict(t, 5, nil)
	var effects atomic.Int32
	d.OnWrite(nettest.IdxParam, 0, func(*od.Variable, []byte) error { effects.Add(1); return nil })
	startNode(t, r.buses[1], d, node.WithSDOServerOptions(sdo.WithAuthorizer(func(_ context.Context, req sdo.Request) error {
		if req.Op == sdo.OpDownload {
			return canopen.AbortLocalControl
		}
		return nil
	})))
	ctx := authCtx(t)
	c := mustSDO(t, r.m, 5)
	if err := c.Download(ctx, nettest.IdxParam, 0, []byte{1, 2, 3, 4}); !errors.Is(err, canopen.AbortLocalControl) {
		t.Fatalf("download: %v", err)
	}
	if _, err := c.Upload(ctx, nettest.IdxParam, 0); err != nil || effects.Load() != 0 {
		t.Fatalf("upload %v, write hook calls %d", err, effects.Load())
	}
}

// A dictionary hook that calls runtime.Goexit aborts its transfer, and the
// node's SDO server goes on.
func TestHookGoexitKeepsNode(t *testing.T) {
	r := newRig(t, 1)
	d := nettest.Dict(t, 5, nil)
	d.OnWrite(nettest.IdxParam, 0, func(*od.Variable, []byte) error { runtime.Goexit(); return nil })
	n := startNode(t, r.buses[1], d)
	ctx := authCtx(t)
	c := mustSDO(t, r.m, 5)
	if err := c.Download(ctx, nettest.IdxParam, 0, []byte{1, 2, 3, 4}); !errors.Is(err, canopen.AbortGeneral) {
		t.Fatalf("download: %v", err)
	}
	if _, err := c.Upload(ctx, 0x1000, 0); err != nil {
		t.Fatal(err)
	}
	if err := r.m.NMT(ctx, 5, canopen.NMTStart); err != nil {
		t.Fatal(err)
	}
	waitState(t, n, canopen.StateOperational)
}

func TestServerOptionsWithoutServer(t *testing.T) {
	r := newRig(t, 1)
	if _, err := node.New(r.buses[1], nettest.Dict(t, 5, nil), node.WithFD(false),
		node.WithSDOServerOptions(sdo.WithTimeout(time.Second))); err == nil {
		t.Error("SDO server options on an FD node")
	}
	if _, err := node.New(r.buses[1], nettest.Dict(t, 5, nil),
		node.WithUSDOServerOptions(usdo.WithTimeout(time.Second))); err == nil {
		t.Error("USDO server options on a classical node")
	}
}

// A refused reset of an unconfigured node (no SDO server) changes nothing.
func TestNMTAuthorizerRefusesUnconfigured(t *testing.T) {
	r := newRig(t, 1)
	cmds := make(chan nmt.CommandEvent, 4)
	n := startNode(t, r.buses[1], lssDict(t, 78), node.WithLSS(),
		node.WithNMTAuthorizer(func(context.Context, nmt.CommandRequest) error { return errors.New("no") }),
		node.WithNMTCommandHandler(func(ev nmt.CommandEvent) { cmds <- ev }))
	if err := r.m.NMT(authCtx(t), 0, canopen.NMTResetCommunication); err != nil {
		t.Fatal(err)
	}
	if ev := <-cmds; !ev.Refused || ev.Command != canopen.NMTResetCommunication {
		t.Fatalf("event %+v", ev)
	}
	if n.State() != canopen.StateInitialising || n.NodeID() != lss.Unconfigured {
		t.Fatal(n.State(), n.NodeID())
	}
}

// failBus is a bus whose Subscribe fails once fail is set.
type failBus struct {
	canopen.Bus
	fail atomic.Bool
}

func (b *failBus) Subscribe(opts ...canbus.SubscribeOption) (*canbus.Subscription, error) {
	if b.fail.Load() {
		return nil, errors.New("subscribe refused")
	}
	return b.Bus.Subscribe(opts...)
}

// When the SDO server cannot be renewed after a refused reset, the node
// goes on without it.
func TestNMTAuthorizerRenewFails(t *testing.T) {
	r := newRig(t, 1)
	bus := &failBus{Bus: r.buses[1]}
	cmds := make(chan nmt.CommandEvent, 4)
	n := startNode(t, bus, nettest.Dict(t, 5, nil),
		node.WithNMTAuthorizer(func(_ context.Context, r nmt.CommandRequest) error {
			if r.Command == canopen.NMTStart {
				return nil
			}
			return errors.New("no")
		}),
		node.WithNMTCommandHandler(func(ev nmt.CommandEvent) { cmds <- ev }))
	waitState(t, n, canopen.StatePreOperational)
	bus.fail.Store(true)
	ctx := authCtx(t)
	if err := r.m.NMT(ctx, 5, canopen.NMTResetNode); err != nil {
		t.Fatal(err)
	}
	if ev := <-cmds; !ev.Refused {
		t.Fatalf("event %+v", ev)
	}
	if _, err := mustSDO(t, r.m, 5).Upload(ctx, 0x1000, 0); !errors.Is(err, canopen.ErrTimeout) {
		t.Fatalf("upload without a server: %v", err)
	}
	if err := r.m.NMT(ctx, 5, canopen.NMTStart); err != nil {
		t.Fatal(err)
	}
	<-cmds
	waitState(t, n, canopen.StateOperational)
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
}
