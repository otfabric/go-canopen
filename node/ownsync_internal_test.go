// SPDX-License-Identifier: MIT

package node

import (
	"testing"

	"github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/internal/nettest"
	"github.com/otfabric/go-canopen/internal/testbus"
	"github.com/otfabric/go-canopen/od"
)

// TestOwnSyncAllocations (C12): the SYNC producer's hand-off of a SYNC to
// the PDOs' processing allocates nothing, with and without a synchronous
// window, also when it coalesces.
func TestOwnSyncAllocations(t *testing.T) {
	bus, _ := testbus.Pair(t)
	d := nettest.Dict(t, 5, nil)
	_ = d.SetUint(od.IndexCOBIDSync, 0, uint64(canopen.COBGenerate|0x80))
	_ = d.SetUint(od.IndexCyclePeriod, 0, 10_000)
	n, err := New(bus, d)
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	f, _ := canbus.NewStandard(0x80, []byte{3})
	for _, window := range []uint64{0, 5_000} {
		_ = d.SetUint(od.IndexSyncWindow, 0, window)
		if allocs := testing.AllocsPerRun(200, func() { n.ownSync(&f) }); allocs != 0 {
			t.Errorf("window %d µs: %v allocations per SYNC, want 0", window, allocs)
		}
	}
	if n.Stats().OwnSYNCCoalesced == 0 {
		t.Error("no SYNC coalesced: nothing processes them before Start")
	}
}
