// SPDX-License-Identifier: MIT

package emcy

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/internal/testbus"
)

// TestConsumerWhileHandlerBlocks (C1, C6): the handler blocks on node 2's
// emergency; node 3's 3000 emergencies are still received, Last reports
// the latest, and the events the handler does not get are counted.
func TestConsumerWhileHandlerBlocks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := testbus.Pair(t)
		var arm atomic.Bool
		entered, release := make(chan struct{}), make(chan struct{})
		c := NewConsumer(a, WithHandler(func(e Event) {
			if e.Node == 2 && arm.CompareAndSwap(true, false) {
				close(entered)
				<-release
			}
		}))
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		arm.Store(true)
		f := Message{Code: 0x1000, Register: 1}.Frame(canopen.COBID(canopen.FuncEMCY + 2))
		_ = b.Send(context.Background(), &f)
		<-entered
		const n = 3000
		for i := 1; i <= n; i++ {
			m := Message{Code: uint16(0x1000 + i%2), Register: 1, MSEF: [5]byte{byte(i), byte(i >> 8)}}
			f := m.Frame(canopen.COBID(canopen.FuncEMCY + 3))
			_ = b.Send(context.Background(), &f)
			if i%256 == 0 {
				synctest.Wait() // the consumer keeps up with the virtual bus
			}
		}
		synctest.Wait()
		close(release)
		time.Sleep(time.Second)
		synctest.Wait()
		e, _ := c.Last(3)
		got := int(e.MSEF[0]) | int(e.MSEF[1])<<8
		st := c.Stats()
		if got != n {
			t.Errorf("Last(3) is message %d of %d after the handler blocked on node 2 (received %d, invalid %d)", got, n, st.Received, st.Invalid)
		}
		if st.Received+st.Dropped != n+1 || st.EventsDropped == 0 {
			t.Errorf("counters %+v: want every emergency received or counted as dropped, events dropped counted", st)
		}
	})
}
