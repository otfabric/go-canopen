// SPDX-License-Identifier: MIT

package node_test

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/internal/nettest"
	"github.com/otfabric/go-canopen/internal/testbus"
	"github.com/otfabric/go-canopen/node"
)

// TestNoSDOAnswerAfterResetCommand: an SDO request that arrives right
// after an NMT reset command is not answered from the state before the
// reset (CiA 301: the node is Initialising until its boot-up message).
// Regression: the SDO server ran on its own subscription and answered
// such a request while the NMT slave started the reset, then lost the
// next request while the server was renewed; Lely's CiA 302 boot master,
// which uploads 0x1000 and 0x1018 right after its reset communication,
// then took the lost upload for a wrong identity (error status M; found
// by the interop suite).
func TestNoSDOAnswerAfterResetCommand(t *testing.T) {
	ports := testbus.Ports(t, 2)
	d := nettest.Dict(t, 5, nil)
	raw := ports[1]
	// Subscribe before the start: the start's own boot-up message must not
	// be taken for the boot-up of the first reset.
	sub, err := raw.Subscribe()
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// The state handler runs on a goroutine of its own and does not hold
	// the reset: a request the test sends right after the command can
	// arrive after the boot-up message, where an answer is correct. The
	// request after the boot-up uploads another object (0x1001), so that
	// its answer is told apart from a late answer to the first.
	startNode(t, ports[0], d)
	for {
		rctx, rcancel := context.WithTimeout(ctx, 5*time.Second)
		f, err := sub.Receive(rctx)
		rcancel()
		if err != nil {
			t.Fatalf("no boot-up at the start: %v", err)
		}
		if f.ID == 0x705 && f.Len == 1 && f.Data[0] == 0 {
			break
		}
	}
	send := func(id canbus.ID, data ...byte) {
		t.Helper()
		f, err := canbus.NewStandard(id, data)
		if err != nil {
			t.Fatal(err)
		}
		if err := raw.Send(ctx, &f); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 50 {
		// Reset communication, then an upload of 0x1000 at once.
		send(0x000, byte(canopen.NMTResetCommunication), 5)
		send(0x605, 0x40, 0x00, 0x10, 0x00, 0, 0, 0, 0)
		// Every frame of the node up to its boot-up message.
		for booted := false; !booted; {
			rctx, rcancel := context.WithTimeout(ctx, 5*time.Second)
			f, err := sub.Receive(rctx)
			rcancel()
			if err != nil {
				t.Fatalf("round %d: no boot-up: %v", i, err)
			}
			switch {
			case f.ID == 0x585:
				t.Fatalf("round %d: SDO response %x before the boot-up message", i, f.Data[:f.Len])
			case f.ID == 0x705 && f.Len == 1 && f.Data[0] == 0:
				booted = true
			}
		}
		// After the boot-up the node answers.
		send(0x605, 0x40, 0x01, 0x10, 0x00, 0, 0, 0, 0)
		for answered := false; !answered; {
			rctx, rcancel := context.WithTimeout(ctx, 5*time.Second)
			f, err := sub.Receive(rctx)
			rcancel()
			if err != nil {
				t.Fatalf("round %d: no SDO response after the boot-up: %v", i, err)
			}
			answered = f.ID == 0x585 && f.Len == 8 && f.Data[1] == 0x01 && f.Data[2] == 0x10 && f.Data[3] == 0x00
		}
	}
}

// slowStop is a log handler that takes long to log the NMT state change
// to Stopped: the NMT slave logs it after it took the state and before
// the node disables its services for it.
type slowStop struct{}

func (slowStop) Enabled(context.Context, slog.Level) bool { return true }
func (slowStop) Handle(_ context.Context, r slog.Record) error {
	if r.Message == "nmt state" {
		r.Attrs(func(a slog.Attr) bool {
			if a.Key == "to" && a.Value.String() == canopen.StateStopped.String() {
				time.Sleep(100 * time.Millisecond)
			}
			return true
		})
	}
	return nil
}
func (h slowStop) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h slowStop) WithGroup(string) slog.Handler      { return h }

// TestNoSDOAnswerAfterStopCommand: an SDO request that arrives after an
// NMT stop command is not answered (CiA 301: no SDO in Stopped), also
// when the node reports Stopped before its state change disabled the
// SDO server (here a slow log handler between the two). Regression: the
// SDO server followed the state change only, and answered such a request
// (found by the e2e chaos test on a loaded host, TestMonkeyNodeSDO: "a
// stopped node served an upload").
func TestNoSDOAnswerAfterStopCommand(t *testing.T) {
	ports := testbus.Ports(t, 2)
	n := startNode(t, ports[0], nettest.Dict(t, 5, nil), node.WithLogger(slog.New(slowStop{})))
	raw := ports[1]
	sub, err := raw.Subscribe(canbus.WithFilters(canbus.FilterSet{Filters: []canbus.Filter{canbus.ExactStandard(0x585)}}))
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	waitState(t, n, canopen.StatePreOperational)
	send := func(id canbus.ID, data ...byte) {
		t.Helper()
		f, err := canbus.NewStandard(id, data)
		if err != nil {
			t.Fatal(err)
		}
		if err := raw.Send(ctx, &f); err != nil {
			t.Fatal(err)
		}
	}
	answer := func() bool {
		rctx, rcancel := context.WithTimeout(ctx, 50*time.Millisecond)
		defer rcancel()
		_, err := sub.Receive(rctx)
		return err == nil
	}
	// The command and a request right after it, on a later clock tick
	// than the boot-up enabled the server (a stop at the time the server
	// was enabled cannot be ordered against it; Windows ticks coarsely).
	t0 := time.Now()
	for !time.Now().After(t0) {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(time.Millisecond)
	send(0x000, byte(canopen.NMTStop), 5)
	send(0x605, 0x40, 0x00, 0x10, 0x00, 0, 0, 0, 0)
	if answer() {
		t.Fatal("SDO response to a request after the stop command")
	}
	// A request once the node reports Stopped.
	waitState(t, n, canopen.StateStopped)
	send(0x605, 0x40, 0x00, 0x10, 0x00, 0, 0, 0, 0)
	if answer() {
		t.Fatal("SDO response while Stopped")
	}
	// Pre-operational: the node answers again.
	send(0x000, byte(canopen.NMTEnterPreOperational), 5)
	waitState(t, n, canopen.StatePreOperational)
	for !answer() {
		send(0x605, 0x40, 0x00, 0x10, 0x00, 0, 0, 0, 0)
	}
}
