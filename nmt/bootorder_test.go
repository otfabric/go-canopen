// SPDX-License-Identifier: MIT

package nmt

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/internal/testbus"
)

// stalledBootUp holds the send of a node's boot-up message until
// released; every other frame passes.
type stalledBootUp struct {
	canopen.Bus
	node    canopen.NodeID
	stalled chan struct{} // closed when the boot-up send is held
	release chan struct{}
}

func newStalledBootUp(bus canopen.Bus, node canopen.NodeID) *stalledBootUp {
	return &stalledBootUp{Bus: bus, node: node, stalled: make(chan struct{}), release: make(chan struct{})}
}

func (b *stalledBootUp) Send(ctx context.Context, f *canbus.Frame) error {
	if f.ID == canopen.FuncHeartbeat+canbus.ID(b.node) && f.Len == 1 && f.Data[0] == 0 {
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

// TestNoHeartbeatBeforeBootUp: the boot-up message is the first error
// control message a node sends after Initialising. While its send is
// held, after the boot-up handler enabled the node's servers, the slave
// is still Initialising and the heartbeat producer, which reports the
// slave's state, sends nothing; once it is sent, the heartbeats follow it
// with Pre-operational.
func TestNoHeartbeatBeforeBootUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := testbus.Pair(t)
		sub := subscribe(t, b)
		bus := newStalledBootUp(a, 5)
		bootedUp := make(chan struct{})
		s, err := NewSlave(bus, 5, WithBootUpHandler(func() { close(bootedUp) }))
		if err != nil {
			t.Fatal(err)
		}
		p, err := NewHeartbeatProducer(bus, 5, s.State, WithHeartbeatPeriod(10*time.Millisecond))
		if err != nil {
			t.Fatal(err)
		}
		if err := p.Start(); err != nil {
			t.Fatal(err)
		}
		started := make(chan error, 1)
		go func() { started <- s.Start() }()
		<-bus.stalled
		<-bootedUp
		time.Sleep(55 * time.Millisecond)
		synctest.Wait()
		if st := s.State(); st != canopen.StateInitialising {
			t.Errorf("slave state %s while the boot-up message is held, want initialising", st)
		}
		if st := p.Stats(); st.Sent != 0 || st.Skipped != 5 {
			t.Errorf("heartbeat producer %+v while the boot-up message is held, want 5 periods skipped", st)
		}
		close(bus.release)
		if err := <-started; err != nil {
			t.Fatal(err)
		}
		time.Sleep(25 * time.Millisecond)
		_ = p.Close()
		_ = s.Close()
		sent := sentBefore(t, a, sub)
		if len(sent) < 3 {
			t.Fatalf("frames sent %v, want the boot-up message and two heartbeats", sent)
		}
		for i, f := range sent {
			want := byte(canopen.StatePreOperational)
			if i == 0 {
				want = 0 // boot-up
			}
			if f.ID != 0x705 || f.Len != 1 || f.Data[0] != want {
				t.Errorf("frame %d: %v, want error control %#02x", i, f, want)
			}
		}
	})
}
