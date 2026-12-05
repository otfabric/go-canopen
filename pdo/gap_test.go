// SPDX-License-Identifier: MIT

package pdo

import (
	"testing"

	"github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canopen/internal/testbus"
)

// TestRPDOFrameGap: frames the bus reports lost before a received PDO
// (canbus.Frame.LostBefore) are counted and announced with the next
// receive event; the PDO itself is applied.
func TestRPDOFrameGap(t *testing.T) {
	a, _ := testbus.Pair(t)
	d := device(t, 5)
	configure(t, d, false, 1, Config{COBID: 0x205, TransmissionType: 255, Mapping: Mapping{{idxU8, 0, 8}}})
	events := make(chan ReceiveEvent, 4)
	rp := newRPDO(t, a, d, 1, WithReceiveEventHandler(func(ev ReceiveEvent) { events <- ev }))
	rp.SetEnabled(true)
	for i, lost := range []uint64{0, 7} {
		f, _ := canbus.NewStandard(0x205, []byte{byte(i + 1)})
		f.LostBefore = lost
		rp.onFrame(&f)
		ev := <-events
		if ev.LostBefore != lost || ev.Data[0] != byte(i+1) || ev.PDO != 1 {
			t.Errorf("event %+v, want data %d with %d lost before", ev, i+1, lost)
		}
	}
	if st := rp.Stats(); st.Dropped != 7 || st.Applied != 2 {
		t.Errorf("stats %+v, want 7 dropped, 2 applied", st)
	}
	if v := u8(d, idxU8, 0); v != 2 {
		t.Errorf("object %d, want the latest PDO's 2", v)
	}
}
