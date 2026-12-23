// SPDX-License-Identifier: MIT

package deliver

import (
	"context"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type goexitValue struct{}

func (goexitValue) String() string { runtime.Goexit(); return "" }

type heldValue chan struct{}

func (v heldValue) String() string { <-v; return "held" }

// TestPanicValue (C1, C2): the text of a panic's value is part of the
// handler's call: one that ends the goroutine does not end the delivery,
// and one that blocks is abandoned by Close.
func TestPanicValue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var got atomic.Int32
		q := New("h", 4, nil, func(v int, _ uint64) {
			if v == 1 {
				panic(goexitValue{})
			}
			got.Store(int32(v))
		})
		q.Push(1)
		q.Push(2)
		synctest.Wait()
		if got.Load() != 2 {
			t.Error("the delivery ended with the goroutine of the failed handler")
		}
		q.Close(time.Second)

		hold := make(heldValue)
		q = New("h", 4, nil, func(int, uint64) { panic(hold) })
		q.Push(1)
		synctest.Wait()
		q.Close(time.Second)
		if st := q.Stats(); st.Abandoned != 1 {
			t.Errorf("stats %+v, want the handler abandoned", st)
		}
		close(hold)
	})
}

// TestCloseCtx: CloseCtx waits for the handler until its context ends.
func TestCloseCtx(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hold := make(chan struct{})
		q := New("h", 4, nil, func(int, uint64) { <-hold })
		q.Push(1)
		q.Push(2)
		ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
		defer cancel()
		start := time.Now()
		q.CloseCtx(ctx)
		if d := time.Since(start); d != time.Hour {
			t.Errorf("CloseCtx returned after %v", d)
		}
		if st := q.Stats(); st.Abandoned != 1 || st.Discarded != 1 {
			t.Errorf("stats %+v", st)
		}
		close(hold)
	})
}

// TestLanes: the values of the low lane displace none of the other lane's,
// have a loss count of their own, and are delivered in the order pushed.
func TestLanes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		type got struct {
			v    int
			lost uint64
		}
		hold := make(chan struct{})
		var out []got
		q := NewLanes("h", 2, 2, nil, func(v int, lost uint64) { <-hold; out = append(out, got{v, lost}) })
		q.Push(0)
		synctest.Wait() // held
		q.Push(1)
		for v := 10; v < 15; v++ {
			q.PushLow(v)
		}
		q.Push(2)
		if st := q.Stats(); st.Dropped != 0 || st.LowLost != 3 || q.Idle() {
			t.Errorf("%+v, want 3 lost of the low lane", st)
		}
		close(hold)
		synctest.Wait()
		want := []got{{0, 0}, {1, 0}, {13, 3}, {14, 0}, {2, 0}}
		if !slices.Equal(out, want) {
			t.Errorf("delivered %v, want %v", out, want)
		}
		if q.Over() {
			t.Error("over before it was closed")
		}
		q.Finish()
		q.PushLow(9)
		q.Push(9)
		if st := q.Stats(); st.LowLost != 4 || st.Discarded != 1 || !q.Over() {
			t.Errorf("after Finish: %+v", st)
		}
	})
}
