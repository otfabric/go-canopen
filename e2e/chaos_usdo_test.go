// SPDX-License-Identifier: MIT

package e2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canbus/chaos"
	"github.com/otfabric/go-canbus/virtual"
	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/internal/nettest"
	"github.com/otfabric/go-canopen/nmt"
	"github.com/otfabric/go-canopen/node"
	"github.com/otfabric/go-canopen/od"
	"github.com/otfabric/go-canopen/usdo"
)

// TestMonkeyNodeUSDO is TestMonkeyNodeSDO for a CANopen FD node: a full
// node (NMT slave, heartbeat, USDO server with its stop fence, PDOs) and
// a USDO client through a chaos bridge that drops, duplicates, delays and
// reorders CAN FD frames, with random expedited, segmented and bulk
// transfers and NMT commands (stop, pre-operational, reset
// communication) in between. The node logs its state changes to Stopped
// slowly (up to 5 ms, drawn per seed), which widens the time between the state change
// and the node disabling its services: a node that served USDO in that
// time fails the stop invariant. Invariants:
//
//   - a transfer either succeeds with the right data or fails with an
//     abort or a timeout, never with another error, never a hang; the one
//     exception is the bus reordering of LIMITATIONS.md (a request of a
//     failed download, held back, stores its data after a later one);
//   - a stopped node never serves USDO, from the stop command on;
//   - after the faults, a client on the node's side of the bridge (no
//     faults) transfers correctly: the node still serves;
//   - everything shuts down without leaking goroutines.
//
// CANOPEN_CHAOS_SEED replays a run, as for TestMonkeyNodeSDO.
func TestMonkeyNodeUSDO(t *testing.T) {
	base := chaosBase()
	t.Logf("base seed %d (CANOPEN_CHAOS_SEED=%d replays)", base, base)
	seeds := rand.New(rand.NewPCG(base, 0x7F4A7C159E3779B9))
	for range chaosIterations(2) {
		seed := seeds.Uint64()
		rng := rand.New(rand.NewPCG(seed, 1))
		cfg := chaos.Config{
			Seed:      int64(seed & 0x7FFFFFFFFFFFFFFF),
			Drop:      rng.Float64() * 0.03,
			Duplicate: rng.Float64() * 0.03,
			Delay:     rng.Float64() * 0.05,
			DelayBy:   time.Duration(rng.IntN(3)+1) * time.Millisecond,
			Reorder:   rng.Float64() * 0.02,
		}
		t.Run(fmt.Sprintf("seed%d", seed), func(t *testing.T) {
			t.Logf("faults %+v", cfg)
			nettest.CheckLeaks(t)
			monkeyNodeUSDO(t, cfg, rng)
		})
	}
}

// slowStopLog is a log handler that takes delay to log an NMT state
// change to Stopped: the NMT slave logs it after it took the state and
// before the node disables its services for it.
type slowStopLog struct{ delay time.Duration }

func (slowStopLog) Enabled(context.Context, slog.Level) bool { return true }
func (h slowStopLog) Handle(_ context.Context, r slog.Record) error {
	if r.Message == "nmt state" {
		r.Attrs(func(a slog.Attr) bool {
			if a.Key == "to" && a.Value.String() == canopen.StateStopped.String() {
				time.Sleep(h.delay)
			}
			return true
		})
	}
	return nil
}
func (h slowStopLog) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h slowStopLog) WithGroup(string) slog.Handler      { return h }

// usdoClean reports the documented failures of a USDO transfer over a
// faulty bus: an abort (either side, a timeout included).
func usdoClean(err error) bool {
	var ae *usdo.AbortError
	return errors.As(err, &ae) || errors.Is(err, canopen.ErrTimeout)
}

func monkeyNodeUSDO(t *testing.T, cfg chaos.Config, rng *rand.Rand) {
	va := virtual.New(virtual.Config{Name: "monkey-usdo-client"})
	vn := virtual.New(virtual.Config{Name: "monkey-usdo-node"})
	t.Cleanup(func() { _ = va.Close(); _ = vn.Close() })
	ba, err := va.Open(virtual.WithFD())
	if err != nil {
		t.Fatal(err)
	}
	bn, err := vn.Open(virtual.WithFD())
	if err != nil {
		t.Fatal(err)
	}
	br, err := chaos.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = br.Both(ctx, ba, bn) }()
	t.Cleanup(func() { cancel(); <-done })
	open := func(vb *virtual.Bus) *canbus.Bus {
		p, err := vb.Open(virtual.WithFD())
		if err != nil {
			t.Fatal(err)
		}
		b, err := canbus.NewBus(p)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = b.Close() })
		return b
	}

	slow := slowStopLog{delay: time.Duration(1+rng.IntN(5000)) * time.Microsecond}
	d := nettest.Dict(t, hVictim, func(c *od.Config) { c.HeartbeatMs = 20 })
	n := startNode(t, open(vn), d, node.WithFD(true), node.WithLogger(slog.New(slow)),
		node.WithUSDOServerOptions(usdo.WithTimeout(80*time.Millisecond)))
	c, err := usdo.NewClient(open(va), hEvilCli, usdo.WithTimeout(60*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	nmtBus := open(va)
	tctx := nettest.Ctx(t)

	sendNMT := func(cmd canopen.NMTCommand) {
		// NMT is unconfirmed: send it until the node took the state.
		f, _ := canbus.NewStandard(canopen.FuncNMT, []byte{byte(cmd), byte(hVictim)})
		f = nmt.ToFD(f, false)
		want := canopen.StatePreOperational
		if cmd == canopen.NMTStop {
			want = canopen.StateStopped
		}
		nettest.Eventually(t, 5*time.Second, "node takes "+cmd.String(), func() bool {
			if n.State() == want {
				return true
			}
			_ = nmtBus.Send(tctx, &f)
			time.Sleep(5 * time.Millisecond)
			return n.State() == want
		})
	}

	var ok, failed, staleStop, late int
	var stopVal uint32 // the value of IdxOut32 for the current stop
	var lost [][]byte  // data of the domain downloads that failed
	check := func(what string, err error) bool {
		t.Helper()
		switch {
		case err == nil:
			ok++
			return true
		case usdoClean(err):
			failed++
			return false
		default:
			t.Fatalf("%s: unclean error %v", what, err)
			return false
		}
	}
	for i := range 30 {
		switch op := rng.IntN(10); {
		case op == 0:
			// Stopped: USDO is refused (no answer), never served. The read
			// is of an object only this operation reads, set to a new value
			// once the node is stopped, as in TestMonkeyNodeSDO: a
			// response the link held back from an earlier stop carries an
			// older value and is counted.
			sendNMT(canopen.NMTStop)
			stopVal++
			if err := d.SetUint(nettest.IdxOut32, 0, uint64(stopVal)); err != nil {
				t.Fatal(err)
			}
			got, err := c.Upload(tctx, hVictim, nettest.IdxOut32, 0)
			var v uint32
			if len(got) == 4 {
				v = uint32(got[0]) | uint32(got[1])<<8 | uint32(got[2])<<16 | uint32(got[3])<<24
			}
			switch {
			case err == nil && len(got) == 4 && v < stopVal:
				staleStop++
			case err == nil:
				t.Fatalf("op %d: a stopped node served an upload (% x)", i, got)
			case !usdoClean(err):
				t.Fatalf("op %d: upload from a stopped node: unclean error %v", i, err)
			}
			sendNMT(canopen.NMTEnterPreOperational)
		case op == 1:
			f, _ := canbus.NewStandard(canopen.FuncNMT, []byte{byte(canopen.NMTResetCommunication), byte(hVictim)})
			f = nmt.ToFD(f, false)
			_ = nmtBus.Send(tctx, &f)
			time.Sleep(10 * time.Millisecond)
			sendNMT(canopen.NMTEnterPreOperational)
		case op < 5:
			v := rng.Uint32()
			b := []byte{byte(v), byte(v >> 8), byte(v >> 16), byte(v >> 24)}
			err := c.Download(tctx, hVictim, nettest.IdxParam, 0, b)
			if check(fmt.Sprintf("op %d: write %x", i, v), err) {
				if got, _ := d.GetUint(nettest.IdxParam, 0); uint32(got) != v {
					t.Fatalf("op %d: write %x succeeded, node has %x", i, v, got)
				}
			}
			// A failed write may still land late (a delayed request):
			// the read returns the value from before or after it.
			before, _ := d.GetUint(nettest.IdxParam, 0)
			got, err := c.Upload(tctx, hVictim, nettest.IdxParam, 0)
			after, _ := d.GetUint(nettest.IdxParam, 0)
			if check(fmt.Sprintf("op %d: read", i), err) {
				var x uint64
				for j := len(got) - 1; j >= 0; j-- {
					x = x<<8 | uint64(got[j])
				}
				if x != before && x != after {
					t.Fatalf("op %d: read %x, node has %x/%x", i, x, before, after)
				}
			}
		default:
			bulk := rng.IntN(2) == 0
			want := make([]byte, 1+rng.IntN(600))
			for j := range want {
				want[j] = byte(rng.Uint32())
			}
			err := c.Download(tctx, hVictim, nettest.IdxDomain, 0, want, usdo.UseBulk(bulk))
			if !check(fmt.Sprintf("op %d: download of %d bytes (bulk %v)", i, len(want), bulk), err) {
				lost = append(lost, want)
				if err := d.Set(nettest.IdxDomain, 0, want); err != nil {
					t.Fatal(err)
				}
			} else if got, _ := d.Get(nettest.IdxDomain, 0); !bytes.Equal(got, want) {
				// Only a request of a failed download, applied late, stores
				// other data (LIMITATIONS.md).
				if !slices.ContainsFunc(lost, func(b []byte) bool { return bytes.Equal(b, got) }) {
					t.Fatalf("op %d: download succeeded with wrong data (%d bytes stored, %d sent)", i, len(got), len(want))
				}
				late++
			}
			stored, _ := d.Get(nettest.IdxDomain, 0)
			got, err := c.Upload(tctx, hVictim, nettest.IdxDomain, 0)
			if check(fmt.Sprintf("op %d: upload", i), err) && !bytes.Equal(got, stored) {
				if !slices.ContainsFunc(lost, func(b []byte) bool { return bytes.Equal(b, got) }) {
					t.Fatalf("op %d: upload succeeded with wrong data (%d bytes, %d stored)", i, len(got), len(stored))
				}
				late++
			}
		}
	}

	// The node's side, without faults: the node still serves correctly.
	clean, err := usdo.NewClient(open(vn), hEvilCli-1, usdo.WithTimeout(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if err := clean.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = clean.Close() })
	time.Sleep(100 * time.Millisecond) // let the faulty client's last frames and the server's timeout pass
	want := []byte("the node still serves after the monkey, over USDO")
	if err := clean.Download(tctx, hVictim, nettest.IdxDomain, 0, want, usdo.UseBulk(true)); err != nil {
		t.Fatalf("clean download: %v", err)
	}
	if got, err := clean.Upload(tctx, hVictim, nettest.IdxDomain, 0); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("clean upload: %q, %v", got, err)
	}
	t.Logf("%d ok, %d failed cleanly, %d stale responses while stopped, %d late requests of failed downloads; bridge %+v; client %+v",
		ok, failed, staleStop, late, br.Stats(), c.Stats())
}
