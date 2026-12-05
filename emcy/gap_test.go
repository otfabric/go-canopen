// SPDX-License-Identifier: MIT

package emcy

import (
	"testing"
	"time"

	"github.com/otfabric/go-canopen/internal/testbus"
)

// TestConsumerFrameGap: frames the bus reports lost before a received one
// (canbus.Frame.LostBefore) are counted and announced with the next event
// the handler gets.
func TestConsumerFrameGap(t *testing.T) {
	_, b := testbus.Pair(t)
	ev := newEvents[Event]()
	c := NewConsumer(b, WithHandler(ev.add))
	defer func() { _ = c.Close() }()
	m := Message{Code: CodeVoltageMains, Register: RegGeneric | RegVoltage}
	f := m.Frame(0x85)
	c.onFrame(&f)
	f = m.Frame(0x86)
	f.LostBefore = 5
	c.onFrame(&f)
	first := ev.wait(t, time.Second, func(Event) bool { return true })
	second := ev.wait(t, time.Second, func(Event) bool { return true })
	if first.LostBefore != 0 || second.LostBefore != 5 || second.Node != 6 {
		t.Errorf("events %+v, %+v: want the gap of 5 announced with the second", first, second)
	}
	if st := c.Stats(); st.Dropped != 5 || st.Received != 2 {
		t.Errorf("stats %+v, want 5 dropped, 2 received", st)
	}
}
