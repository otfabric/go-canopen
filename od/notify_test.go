// SPDX-License-Identifier: MIT

package od

import (
	"context"
	"errors"
	"runtime"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

// TestWatcherGoexit: a watcher that calls runtime.Goexit is counted as
// failed and the delivery goes on: the watchers see the next change.
func TestWatcherGoexit(t *testing.T) {
	d := testDict(t)
	var seen atomic.Int32
	d.Watch(func(_ *Variable, data []byte) {
		if data[0] == 1 {
			runtime.Goexit()
		}
		seen.Add(1)
	})
	if err := d.Set(0x2000, 0, []byte{1}); err != nil {
		t.Fatal(err)
	}
	if err := d.SyncWatchers(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := d.Set(0x2000, 0, []byte{2}); err != nil {
		t.Fatal(err)
	}
	if err := d.SyncWatchers(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st := d.WatcherStats(); st.Failed != 1 || st.Delivered != 2 || seen.Load() != 1 {
		t.Errorf("stats %+v, seen %d: want 1 failed, 2 delivered, the second change seen", st, seen.Load())
	}
}

// TestSyncWatchersContext: SyncWatchers returns its context's error while
// a watcher blocks.
func TestSyncWatchersContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := testDict(t)
		hold := make(chan struct{})
		d.Watch(func(*Variable, []byte) { <-hold })
		if err := d.Set(0x2000, 0, []byte{1}); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := d.SyncWatchers(ctx); !errors.Is(err, context.Canceled) {
			t.Errorf("SyncWatchers = %v, want context.Canceled", err)
		}
		close(hold)
		synctest.Wait()
	})
}
