// SPDX-License-Identifier: MIT

package deliver

import (
	"context"
	"runtime"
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
