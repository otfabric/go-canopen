// SPDX-License-Identifier: MIT

package node_test

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/internal/nettest"
	"github.com/otfabric/go-canopen/internal/testbus"
	"github.com/otfabric/go-canopen/node"
	"github.com/otfabric/go-canopen/od"
	"github.com/otfabric/go-canopen/program"
	"github.com/otfabric/go-canopen/sdo"
)

// stalledBootUp holds the send of node 5's boot-up message until
// released; every other frame passes.
type stalledBootUp struct {
	canopen.Bus
	stalled chan struct{} // closed when the boot-up send is held
	release chan struct{}
}

func (b *stalledBootUp) Send(ctx context.Context, f *canbus.Frame) error {
	if f.ID == canopen.FuncHeartbeat+5 && f.Len == 1 && f.Data[0] == 0 {
		select {
		case <-b.stalled:
		default:
			close(b.stalled)
		}
		select {
		case <-b.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return b.Bus.Send(ctx, f)
}

// bootStalled starts node 5 on a bus that holds its boot-up message and
// returns once the send is held: the node's servers answer, the boot-up
// message is not on the bus yet. release sends it and waits for Start.
func bootStalled(t *testing.T, bus canopen.Bus, d *od.Dictionary, opts ...node.Option) (n *node.Node, release func()) {
	t.Helper()
	sb := &stalledBootUp{Bus: bus, stalled: make(chan struct{}), release: make(chan struct{})}
	n, err := node.New(sb, d, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = n.Close() })
	started := make(chan error, 1)
	go func() { started <- n.Start() }()
	<-sb.stalled
	return n, func() {
		t.Helper()
		close(sb.release)
		if err := <-started; err != nil {
			t.Fatal(err)
		}
	}
}

// TestProgramControlBeforeBootUpSent: a master that answers the node's
// boot-up at once may reach program control (0x1F51) before the node
// took Pre-operational after sending it. The request is served in
// Pre-operational: the node's servers answer from just before the
// boot-up message, in the node's service state.
func TestProgramControlBeforeBootUpSent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		buses := testbus.Ports(t, 2)
		f := &flasher{}
		_, release := bootStalled(t, buses[0], nettest.Dict(t, 5, nil), node.WithProgram(program.Config{Handler: f}))
		c, err := sdo.NewClient(buses[1], 5, sdo.WithTimeout(100*time.Millisecond))
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		if err := c.Download(context.Background(), program.IndexControl, 1, []byte{byte(program.Stop)}); err != nil {
			t.Errorf("program control before the boot-up message was sent: %v", err)
		}
		if got := f.seq(); got != "stop" {
			t.Errorf("program handler calls %q, want stop", got)
		}
		release()
	})
}

// TestStateBeforeBootUpSent: the two states of a booting node. Node.State
// reports Pre-operational from the moment the node's servers answer, just
// before the boot-up message; the NMT slave and so the heartbeat follow
// the boot-up message: no heartbeat precedes it.
func TestStateBeforeBootUpSent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		buses := testbus.Ports(t, 2)
		sub, err := buses[1].Subscribe(canbus.WithFilters(canbus.FilterSet{Filters: []canbus.Filter{{ID: 0x705, Mask: 0x7FF}}}))
		if err != nil {
			t.Fatal(err)
		}
		defer sub.Close()
		d := nettest.Dict(t, 5, func(c *od.Config) { c.HeartbeatMs = 10 })
		n, release := bootStalled(t, buses[0], d)
		if st := n.State(); st != canopen.StatePreOperational {
			t.Errorf("Node.State %s while the boot-up message is held, want pre-operational", st)
		}
		time.Sleep(55 * time.Millisecond)
		synctest.Wait()
		if got := len(queued(sub)); got != 0 {
			t.Errorf("%d error control frames before the boot-up message", got)
		}
		release()
		time.Sleep(25 * time.Millisecond)
		synctest.Wait()
		fs := queued(sub)
		if got := len(fs); got < 3 {
			t.Errorf("%d error control frames after the release, want the boot-up message and two heartbeats", got)
		}
		for i, f := range fs {
			want := byte(canopen.StatePreOperational)
			if i == 0 {
				want = 0 // boot-up
			}
			if f.Len != 1 || f.Data[0] != want {
				t.Errorf("error control frame %d: %v, want %#02x", i, f, want)
			}
		}
		if st := n.State(); st != canopen.StatePreOperational {
			t.Errorf("Node.State %s after the boot-up, want pre-operational", st)
		}
	})
}

// queued takes the frames queued for sub.
func queued(sub *canbus.Subscription) []canbus.Frame {
	var fs []canbus.Frame
	for f, ok := sub.TryReceive(); ok; f, ok = sub.TryReceive() {
		fs = append(fs, f)
	}
	return fs
}
