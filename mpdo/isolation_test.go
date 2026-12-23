// SPDX-License-Identifier: MIT

package mpdo

import (
	"testing"
	"time"

	"github.com/otfabric/go-canopen/internal/testbus"
)

// TestConsumerWhileHandlerBlocks (C1, C6): a receive handler that does not
// return holds up no MPDO: every one is applied, and the events the
// handler does not take are bounded and counted.
func TestConsumerWhileHandlerBlocks(t *testing.T) {
	a, b := testbus.Pair(t)
	da, db := device(t, 5), device(t, 6)
	setMPDO(t, da, true, 1, 0x281, ModeDAM)
	setMPDO(t, db, false, 1, 0x281, ModeDAM)
	p := newProducer(t, a, da, 1)
	hold, entered := make(chan struct{}), make(chan struct{}, 32)
	defer close(hold)
	c := newConsumer(t, b, db, 1, WithEventQueue(4), WithReceiveHandler(func(Event) { entered <- struct{}{}; <-hold }))
	send := func(v byte) {
		t.Helper()
		if err := p.SendDAM(ctx(t), 6, idxU8, 0, []byte{v}); err != nil {
			t.Fatal(err)
		}
	}
	send(0)
	<-entered
	const n = 20
	for i := range n {
		send(byte(i + 1))
	}
	for deadline := time.Now().Add(5 * time.Second); c.Stats().Applied < n+1; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("stats %+v: MPDOs are not applied while the handler blocks", c.Stats())
		}
	}
	for deadline := time.Now().Add(5 * time.Second); c.Stats().EventsDropped != n-4; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d events dropped, want %d", c.Stats().EventsDropped, n-4)
		}
	}
	if v, _ := db.GetUint(idxU8, 0); v != n {
		t.Errorf("value %d, want %d", v, n)
	}
}
