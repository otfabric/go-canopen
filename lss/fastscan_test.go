// SPDX-License-Identifier: MIT

package lss

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/internal/testbus"
)

func addresses(ss []*Slave) []Address {
	out := make([]Address, 0, len(ss))
	for _, s := range ss {
		out = append(out, s.Address())
	}
	slices.SortFunc(out, compareAddress)
	return out
}

func compareAddress(a, b Address) int {
	for p := PartVendor; p <= PartSerial; p++ {
		if a.Part(p) != b.Part(p) {
			if a.Part(p) < b.Part(p) {
				return -1
			}
			return 1
		}
	}
	return 0
}

func TestFastscanList(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := ctxT(t)
		ports := testbus.Ports(t, 5)
		m := startMaster(t, ports[0])
		ss := slaves(t, 1, ports[1:4])
		// A configured slave does not take part.
		startSlave(t, ports[4], Address{Vendor: 1, Product: 1, Revision: 1, Serial: 1}, 9)

		got, err := m.Fastscan(ctx, FastscanOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if want := addresses(ss); !slices.Equal(got, want) {
			t.Fatalf("found %v, want %v", got, want)
		}
		for _, s := range ss {
			if s.State() != Waiting {
				t.Fatal("fastscan list selected a slave")
			}
		}
		got, err = m.Fastscan(ctx, FastscanOptions{Max: 1, Known: map[Part]uint32{PartVendor: 0x29C, PartProduct: 0x1234}})
		if err != nil || len(got) != 1 || got[0] != addresses(ss)[0] {
			t.Fatalf("%v %v", got, err)
		}
		got, err = m.Fastscan(ctx, FastscanOptions{Known: map[Part]uint32{PartVendor: 0x29D}})
		if err != nil || len(got) != 0 {
			t.Fatalf("%v %v", got, err)
		}
	})
}

func TestFastscanNone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := ctxT(t)
		ports := testbus.Ports(t, 2)
		m := startMaster(t, ports[0])
		startSlave(t, ports[1], testAddr, 4)
		got, err := m.Fastscan(ctx, FastscanOptions{Retries: -1})
		if err != nil || len(got) != 0 {
			t.Fatalf("%v %v", got, err)
		}
		if _, ok, err := m.FastscanSelect(ctx, FastscanOptions{}); ok || err != nil {
			t.Fatalf("%v %v", ok, err)
		}
		as, err := m.AssignAll(ctx, 1)
		if err != nil || len(as) != 0 {
			t.Fatalf("%v %v", as, err)
		}
	})
}

func TestFastscanSelect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := ctxT(t)
		m, ss := network(t, 2, 3)
		a, ok, err := m.FastscanSelect(ctx, FastscanOptions{Timeout: testWindow})
		if err != nil || !ok {
			t.Fatalf("%v %v", ok, err)
		}
		if want := addresses(ss)[0]; a != want {
			t.Fatalf("selected %v, want the lowest %v", a, want)
		}
		for _, s := range ss {
			if (s.State() == Configuration) != (s.Address() == a) {
				t.Fatalf("%v in %v", s.Address(), s.State())
			}
		}
		got, err := m.InquireAddress(ctx)
		if err != nil || got != a {
			t.Fatalf("%v %v", got, err)
		}
		// With a known serial number only that slave is selected.
		if err := m.SwitchStateGlobal(ctx, Waiting); err != nil {
			t.Fatal(err)
		}
		last := addresses(ss)[2]
		a, ok, err = m.FastscanSelect(ctx, FastscanOptions{Known: map[Part]uint32{PartSerial: last.Serial, PartRevision: last.Revision}})
		if err != nil || !ok || a != last {
			t.Fatalf("%v %v %v", a, ok, err)
		}
	})
}

func TestAssignAll(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := ctxT(t)
		m, ss := network(t, 3, 4)
		var seen []Assignment
		var stored int
		for _, s := range ss {
			s.cfg.store = func(Settings) error { stored++; return nil }
		}
		as, err := m.AssignAll(ctx, 10, AssignAvoid(11), AssignStore(), AssignHandler(func(a Assignment) { seen = append(seen, a) }),
			AssignFastscan(FastscanOptions{Max: 1}))
		if err != nil {
			t.Fatal(err)
		}
		if len(as) != 4 || !slices.Equal(as, seen) {
			t.Fatalf("%v, handler %v", as, seen)
		}
		wantIDs := []canopen.NodeID{10, 12, 13, 14}
		byAddr := map[Address]canopen.NodeID{}
		for i, a := range as {
			if a.NodeID != wantIDs[i] {
				t.Fatalf("assignment %d: %v", i, a)
			}
			byAddr[a.Address] = a.NodeID
		}
		for _, s := range ss {
			if s.NodeID() != byAddr[s.Address()] || s.State() != Waiting {
				t.Fatalf("%v: node %d, state %v", s.Address(), s.NodeID(), s.State())
			}
		}
		if stored != 4 || m.Stats().Assigned != 4 {
			t.Fatalf("stored %d, %+v", stored, m.Stats())
		}
		// Nothing is left.
		if ok, err := m.IdentifyNonConfigured(ctx); err != nil || ok {
			t.Fatalf("%v %v", ok, err)
		}
	})
}

func TestAssignAllLimits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := ctxT(t)
		m, ss := network(t, 4, 3)
		as, err := m.AssignAll(ctx, 126, AssignMax(1))
		if err != nil || len(as) != 1 || as[0].NodeID != 126 {
			t.Fatalf("%v %v", as, err)
		}
		as, err = m.AssignAll(ctx, 127, nil)
		if !errors.Is(err, ErrNoNodeID) || len(as) != 1 || as[0].NodeID != 127 {
			t.Fatalf("%v %v", as, err)
		}
		if _, err := m.AssignAll(ctx, 0); !errors.Is(err, canopen.ErrInvalidNodeID) {
			t.Fatal(err)
		}
		// Store refused: the run stops, the node-ID is used up.
		for _, s := range ss {
			s.cfg.store = func(Settings) error { return errors.New("flash") }
		}
		as, err = m.AssignAll(ctx, 20, AssignStore())
		var ce *ConfigError
		if !errors.As(err, &ce) || ce.Code != CodeStoreFailed || len(as) != 0 {
			t.Fatalf("%v %v", as, err)
		}
	})
}

func TestAssignAllConflict(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := ctxT(t)
		ports := testbus.Ports(t, 3)
		m := startMaster(t, ports[0], WithRetries(0))
		// A slave that is stuck in the configuration state (it never leaves
		// it) makes AssignAll refuse to go on.
		stuck := startSlave(t, ports[1], testAddr, 5)
		stuck.cfg.state = func(st State) {
			if st == Waiting {
				stuck.mu.Lock()
				stuck.state = Configuration
				stuck.mu.Unlock()
			}
		}
		slaves(t, 5, ports[2:])
		if err := m.SwitchStateGlobal(ctx, Configuration); err != nil {
			t.Fatal(err)
		}
		eventually(t, time.Second, func() bool { return stuck.State() == Configuration })
		_, err := m.AssignAll(ctx, 1)
		if !errors.Is(err, ErrConflict) {
			t.Fatal(err)
		}
		if m.Stats().Conflicts == 0 {
			t.Fatal("not counted")
		}
	})
}

func TestCheckSelected(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := ctxT(t)
		m, ss := network(t, 6, 2)
		// Both slaves in the configuration state: the check fails.
		if err := m.SwitchStateGlobal(ctx, Configuration); err != nil {
			t.Fatal(err)
		}
		eventually(t, time.Second, func() bool { return ss[0].State() == Configuration && ss[1].State() == Configuration })
		if ok, err := m.checkSelected(ctx, FastscanOptions{}, ss[0].Address()); err != nil || ok {
			t.Fatalf("%v %v", ok, err)
		}
		if err := m.SwitchStateGlobal(ctx, Waiting); err != nil {
			t.Fatal(err)
		}
		// None: the check fails too.
		if ok, err := m.checkSelected(ctx, FastscanOptions{}, ss[0].Address()); err != nil || ok {
			t.Fatalf("%v %v", ok, err)
		}
		if err := m.SwitchStateSelective(ctx, ss[1].Address()); err != nil {
			t.Fatal(err)
		}
		if ok, err := m.checkSelected(ctx, FastscanOptions{}, ss[1].Address()); err != nil || !ok {
			t.Fatalf("%v %v", ok, err)
		}
	})
}

// responder answers master frames with reply (when it returns ok) until
// the test ends.
func responder(t *testing.T, bus *canbus.Bus, reply func(f canbus.Frame) (canbus.Frame, bool)) {
	t.Helper()
	sub, err := bus.Subscribe()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-sub.Done():
				return
			case <-sub.Ready():
				f, ok := sub.TryReceive()
				if !ok {
					break
				}
				if r, ok := reply(f); ok {
					_ = bus.Send(context.Background(), &r)
				}
			}
		}
	}()
	t.Cleanup(func() { _ = sub.Close(); <-done })
}

// noVerify behaves as an unconfigured slave with testAddr in Fastscan,
// except that it never acknowledges a verification (a query that would
// move it to another part).
func noVerify(f canbus.Frame) (canbus.Frame, bool) {
	if Command(f.Data[0]) != CmdFastscan {
		return canbus.Frame{}, false
	}
	ack := frame(SlaveID, CmdIdentifySlave)
	bit, sub, next := f.Data[5], Part(f.Data[6]), Part(f.Data[7])
	if bit == fastscanConfirm {
		return ack, true
	}
	if bit > 31 || sub > PartSerial || next != sub {
		return canbus.Frame{}, false
	}
	mask := ^uint32(0) << bit
	return ack, (u32(&f)^testAddr.Part(sub))&mask == 0
}

func TestFastscanVerifyLost(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := ctxT(t)
		ports := testbus.Ports(t, 2)
		m := startMaster(t, ports[0], WithFastscanRetries(-1))
		responder(t, ports[1], noVerify)
		got, err := m.Fastscan(ctx, FastscanOptions{Known: map[Part]uint32{PartVendor: testAddr.Vendor}})
		if err != nil || len(got) != 0 {
			t.Fatalf("%v %v", got, err)
		}
		if _, _, err := m.FastscanSelect(ctx, FastscanOptions{}); !errors.Is(err, ErrFastscan) {
			t.Fatal(err)
		}
		if _, err := m.AssignAll(ctx, 1); !errors.Is(err, ErrFastscan) {
			t.Fatal(err)
		}
		if m.Stats().Restarts == 0 {
			t.Fatalf("%+v", m.Stats())
		}
	})
}

func TestFastscanOnlyConfirm(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := ctxT(t)
		ports := testbus.Ports(t, 2)
		m := startMaster(t, ports[0], WithFastscanRetries(0))
		responder(t, ports[1], func(f canbus.Frame) (canbus.Frame, bool) {
			return frame(SlaveID, CmdIdentifySlave), Command(f.Data[0]) == CmdFastscan && f.Data[5] == fastscanConfirm
		})
		if _, _, err := m.FastscanSelect(ctx, FastscanOptions{}); !errors.Is(err, ErrFastscan) {
			t.Fatal(err)
		}
	})
}

func TestAssignAllWrongIdentity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := ctxT(t)
		ports := testbus.Ports(t, 3)
		m := startMaster(t, ports[0], WithRetries(0))
		s := startSlave(t, ports[1], testAddr, Unconfigured)
		// Another device answers every identity inquiry with a wrong value.
		responder(t, ports[2], func(f canbus.Frame) (canbus.Frame, bool) {
			cs := Command(f.Data[0])
			return frame32(SlaveID, cs, 0), cs >= CmdInquireVendor && cs <= CmdInquireSerial
		})
		_, err := m.AssignAll(ctx, 1)
		if !errors.Is(err, ErrConflict) {
			t.Fatal(err)
		}
		if s.NodeID() != Unconfigured || s.Pending().NodeID != Unconfigured {
			t.Fatal("assigned despite the conflict")
		}
	})
}

func TestAssignAllSetNodeIDFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := ctxT(t)
		ports := testbus.Ports(t, 2)
		m := startMaster(t, ports[0], WithRetries(0))
		startSlave(t, ports[1], testAddr, Unconfigured, WithNodeIDHandler(func(canopen.NodeID) error { return errors.New("no") }))
		_, err := m.AssignAll(ctx, 7)
		var ae *AssignError
		var ce *ConfigError
		if !errors.As(err, &ae) || ae.NodeID != 7 || ae.Address != testAddr || !errors.As(err, &ce) {
			t.Fatal(err)
		}
		if !strings.Contains(ae.Error(), "node-ID 7") {
			t.Fatal(ae.Error())
		}
	})
}

// TestAssignAllLastNodeID: the last device takes the last free node-ID
// (127) and no device is left: AssignAll succeeds. Regression: it failed
// with ErrNoNodeID before looking for a further device (found against
// CANopenNode's LSS slaves in the interop suite).
func TestAssignAllLastNodeID(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := ctxT(t)
		m, ss := network(t, 7, 2)
		as, err := m.AssignAll(ctx, 126)
		if err != nil || len(as) != 2 || as[0].NodeID != 126 || as[1].NodeID != 127 {
			t.Fatalf("%v %v", as, err)
		}
		for _, s := range ss {
			if s.NodeID() == Unconfigured {
				t.Fatalf("%v not assigned", s.Address())
			}
		}
	})
}

// lelyNetwork is network with slaves that answer Fastscan whatever their
// node-ID, as Lely lely-core's LSS slave does; the node-IDs each slave
// was given are counted.
func lelyNetwork(t *testing.T, seed int64, n int) (*Master, []*Slave, func() [][]canopen.NodeID) {
	t.Helper()
	m, ss := network(t, seed, n)
	var mu sync.Mutex
	got := make([][]canopen.NodeID, n)
	for i, s := range ss {
		s.cfg.fastscanAny = true
		s.cfg.nodeID = func(id canopen.NodeID) error {
			mu.Lock()
			got[i] = append(got[i], id)
			mu.Unlock()
			return nil
		}
	}
	return m, ss, func() [][]canopen.NodeID {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(got)
	}
}

// TestAssignAllLelySlaves: devices that keep answering Fastscan after they
// were given a node-ID get one node-ID each, and the devices with higher
// addresses are still found. Regression: AssignAll identified the device
// with the lowest address again and again and gave it every node-ID
// (found against Lely's LSS slaves in the interop suite).
func TestAssignAllLelySlaves(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := ctxT(t)
		m, ss, got := lelyNetwork(t, 9, 3)
		as, err := m.AssignAll(ctx, 30)
		if err != nil || len(as) != 3 {
			t.Fatalf("%v %v", as, err)
		}
		ids, addrs := map[canopen.NodeID]bool{}, map[Address]bool{}
		for _, a := range as {
			ids[a.NodeID], addrs[a.Address] = true, true
		}
		if len(ids) != 3 || len(addrs) != 3 || !ids[30] || !ids[31] || !ids[32] {
			t.Fatalf("assignments %v", as)
		}
		for i, g := range got() {
			if len(g) != 1 {
				t.Fatalf("%v was given node-IDs %v", ss[i].Address(), g)
			}
		}
	})
}

// TestAssignAllLelySlavesLimits: the node-ID range, AssignMax and the
// conflict check hold when the remaining devices are listed.
func TestAssignAllLelySlavesLimits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := ctxT(t)
		m, _, got := lelyNetwork(t, 10, 3)
		as, err := m.AssignAll(ctx, 126)
		if !errors.Is(err, ErrNoNodeID) || len(as) != 2 {
			t.Fatalf("%v %v", as, err)
		}
		n := 0
		for _, g := range got() {
			n += len(g)
		}
		if n != 2 {
			t.Fatalf("node-IDs given %v", got())
		}
		as, err = m.AssignAll(ctx, 40, AssignMax(2))
		if err != nil || len(as) != 2 || as[0].NodeID != 40 || as[1].NodeID != 41 {
			t.Fatalf("%v %v", as, err)
		}
	})
}

// matcher answers Fastscan as an unconfigured slave with address a,
// stateless: a query is acknowledged when its value matches a's part in
// the bits it checks. With one slave on the bus the master's own
// positioning keeps that equivalent to the slave's state machine.
func matcher(a Address) func(f canbus.Frame) (canbus.Frame, bool) {
	return func(f canbus.Frame) (canbus.Frame, bool) {
		if Command(f.Data[0]) != CmdFastscan {
			return canbus.Frame{}, false
		}
		ack := frame(SlaveID, CmdIdentifySlave)
		bit, sub := f.Data[5], Part(f.Data[6])
		if bit == fastscanConfirm {
			return ack, true
		}
		if bit > 31 || sub > PartSerial {
			return canbus.Frame{}, false
		}
		mask := ^uint32(0) << bit
		return ack, (u32(&f)^a.Part(sub))&mask == 0
	}
}

// TestFastscanListLostAnswer: an acknowledgement lost below an
// acknowledged prefix (here with no re-send of silent queries) is a
// contradiction the listing repeats the step for, so the device is still
// listed. Before, the silence hid the device; on a loaded host the same
// happened to answers that came after a 4 ms window.
func TestFastscanListLostAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := ctxT(t)
		ports := testbus.Ports(t, 2)
		m := startMaster(t, ports[0], WithFastscanRetries(-1))
		match := matcher(testAddr)
		var mu sync.Mutex
		dropped := 0
		responder(t, ports[1], func(f canbus.Frame) (canbus.Frame, bool) {
			r, ok := match(f)
			mu.Lock()
			defer mu.Unlock()
			// Drop the first two acknowledgements of serial-number bit 20 and
			// of the serial number's final confirmation.
			if ok && Part(f.Data[6]) == PartSerial && (f.Data[5] == 20 || f.Data[5] == 0) && dropped < 4 {
				dropped++
				if dropped%2 == 1 {
					return canbus.Frame{}, false
				}
			}
			return r, ok
		})
		known := map[Part]uint32{PartVendor: testAddr.Vendor, PartProduct: testAddr.Product, PartRevision: testAddr.Revision}
		got, err := m.Fastscan(ctx, FastscanOptions{Known: known})
		if err != nil || len(got) != 1 || got[0] != testAddr {
			t.Fatalf("%v %v, want [%v]", got, err, testAddr)
		}
		if st := m.Stats(); st.Retries < 2 {
			t.Fatalf("no repeated step: %+v", st)
		}
	})
}

// TestFastscanWidened: a repeated step doubles the window up to
// maxWiden times the configured one, and widened(0) restores it.
func TestFastscanWidened(t *testing.T) {
	fs := &fastscan{base: 10 * time.Millisecond}
	for n, want := range []time.Duration{10, 20, 40, 80, 80, 80} {
		fs.widened(n)
		if fs.window != want*time.Millisecond {
			t.Errorf("widened(%d): %v, want %v", n, fs.window, want*time.Millisecond)
		}
	}
	fs.widened(0)
	if fs.window != fs.base {
		t.Errorf("widened(0): %v", fs.window)
	}
}

// late answers Fastscan as matcher(a) does, each acknowledgement after
// delay: a slave (or a host) slower than the listening window.
func late(t *testing.T, bus *canbus.Bus, a Address, delay time.Duration) {
	t.Helper()
	match := matcher(a)
	var wg sync.WaitGroup
	t.Cleanup(wg.Wait)
	responder(t, bus, func(f canbus.Frame) (canbus.Frame, bool) {
		if r, ok := match(f); ok {
			wg.Go(func() {
				time.Sleep(delay)
				_ = bus.Send(context.Background(), &r)
			})
		}
		return canbus.Frame{}, false
	})
}

// TestFastscanSelectLateSlave: a slave that answers every query after one
// and a half windows is still identified. The first attempt fails (its
// answers come in the next query's window); the restart measures the
// answer time with its reset and listens twice that.
func TestFastscanSelectLateSlave(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := ctxT(t)
		ports := testbus.Ports(t, 2)
		m := startMaster(t, ports[0])
		late(t, ports[1], testAddr, testWindow*3/2)
		a, ok, err := m.FastscanSelect(ctx, FastscanOptions{})
		if err != nil || !ok || a != testAddr {
			t.Fatalf("%v %v %v, want %v", a, ok, err, testAddr)
		}
		if st := m.Stats(); st.Restarts == 0 {
			t.Fatalf("found without a restart: %+v", st)
		}
	})
}

// TestFastscanRemeasure: the reset of a restarted identification sets the
// window of the attempt from the answer times: the configured window for
// a slave that answers in time (a restart after lost frames costs nothing
// more), twice the longest answer time for a late one (the reset's, or an
// earlier answer's, here slowest), at most maxWiden windows, and no
// answer within maxWiden windows is no slave.
func TestFastscanRemeasure(t *testing.T) {
	const base = 5 * time.Millisecond
	for _, tc := range []struct {
		name     string
		delay    time.Duration
		slowest  time.Duration
		ok       bool
		min, max time.Duration
	}{
		{"in time", 0, 0, true, base, base},
		{"late", 3 * base, 0, true, 6 * base, maxWiden * base},
		{"late before", 0, base * 3 / 2, true, 3 * base, 3 * base},
		{"bounded", 0, maxWiden * base, true, maxWiden * base, maxWiden * base},
		{"beyond the bound", 3 * maxWiden * base, 0, false, base, base},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				ctx := ctxT(t)
				ports := testbus.Ports(t, 2)
				m := startMaster(t, ports[0])
				late(t, ports[1], testAddr, tc.delay)
				s, err := m.begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer s.end()
				fs := m.newFastscan(s, FastscanOptions{Timeout: base, Retries: -1})
				fs.slowest = tc.slowest
				ok, err := fs.remeasure()
				if err != nil || ok != tc.ok {
					t.Fatalf("%v %v, want %v", ok, err, tc.ok)
				}
				if fs.window < tc.min || fs.window > tc.max {
					t.Fatalf("window %v, want %v..%v", fs.window, tc.min, tc.max)
				}
			})
		})
	}
}

// spread answers Fastscan for a peer that acknowledges every vendor,
// product and revision query matching one of the values given for that
// part, under any prefix, and never a serial-number query: values spread
// across prefixes without ever completing an address.
func spread(vals map[Part][]uint32) func(f canbus.Frame) (canbus.Frame, bool) {
	return func(f canbus.Frame) (canbus.Frame, bool) {
		if Command(f.Data[0]) != CmdFastscan {
			return canbus.Frame{}, false
		}
		ack := frame(SlaveID, CmdIdentifySlave)
		bit, sub := f.Data[5], Part(f.Data[6])
		if bit == fastscanConfirm {
			return ack, true
		}
		if bit > 31 {
			return canbus.Frame{}, false
		}
		mask := ^uint32(0) << bit
		for _, v := range vals[sub] {
			if (u32(&f)^v)&mask == 0 {
				return ack, true
			}
		}
		return canbus.Frame{}, false
	}
}

func seq(n int) []uint32 {
	out := make([]uint32, n)
	for i := range out {
		out[i] = uint32(i)
	}
	return out
}

// TestFastscanBoundPerPart: more than 127 values of one part across all
// prefixes cannot belong to a network of at most 127 devices, so the
// listing ends with ErrFastscan, even when no address is ever completed.
// Here 64 revisions under each of two products: before, every revision
// was walked down to the serial number (128 serial scans) and the
// listing ended without error; now the second revision scan ends it,
// after the 64 serial scans below the first product.
func TestFastscanBoundPerPart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := ctxT(t)
		ports := testbus.Ports(t, 2)
		m := startMaster(t, ports[0], WithFastscanTimeout(2*time.Millisecond))
		responder(t, ports[1], spread(map[Part][]uint32{PartVendor: {0}, PartProduct: {0, 1}, PartRevision: seq(64)}))
		got, err := m.Fastscan(ctx, FastscanOptions{})
		if !errors.Is(err, ErrFastscan) || len(got) != 0 {
			t.Fatalf("%v %v", got, err)
		}
		if q := m.Stats().Queries; q > 2500 {
			t.Fatalf("%d queries", q)
		}
	})
}
