// SPDX-License-Identifier: MIT

package deliver

import (
	"testing"
	"testing/synctest"
	"time"
)

// TestQueue: values are delivered in order; a full queue drops its oldest
// value and announces the loss with the next value; a nil logger and a
// capacity below 1 are usable; a nil queue counts nothing.
func TestQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var got []int
		var lost []uint64
		hold := make(chan struct{})
		q := New("h", 0, nil, func(v int, l uint64) {
			if v == 1 {
				<-hold
			}
			got = append(got, v)
			lost = append(lost, l)
		})
		q.Push(1)
		synctest.Wait() // the handler holds 1
		q.Push(2)
		q.Push(3) // replaces 2
		close(hold)
		synctest.Wait()
		if len(got) != 2 || got[0] != 1 || got[1] != 3 || lost[1] != 1 {
			t.Errorf("delivered %v, lost %v; want [1 3] with 1 lost before 3", got, lost)
		}
		if st := q.Stats(); st.Delivered != 2 || st.Dropped != 1 {
			t.Errorf("stats %+v", st)
		}
		q.Close(time.Second)
		q.Push(4)
		if st := q.Stats(); st.Discarded != 1 {
			t.Errorf("a value pushed after Close: stats %+v, want 1 discarded", st)
		}
		var none *Queue[int]
		if none.Stats() != (Stats{}) {
			t.Error("a nil queue counts")
		}
	})
}
