// SPDX-License-Identifier: MIT

package sdo

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/internal/callback"
	"github.com/otfabric/go-canopen/od"
)

// TestServerCloseAbandonsHook: Close does not wait for a dictionary hook
// the server is running: every Close returns, the hook is counted as
// abandoned, and the value it was writing is not stored when it returns.
func TestServerCloseAbandonsHook(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, s, d := setup(t, nil)
		entered, held := make(chan struct{}), make(chan struct{})
		release := sync.OnceFunc(func() { close(held) })
		defer release()
		d.OnWrite(idxU8, 0, func(*od.Variable, []byte) error {
			close(entered)
			<-held
			return nil
		})
		download := make(chan error, 1)
		go func() { download <- c.Download(context.Background(), idxU8, 0, []byte{1}) }()
		<-entered

		const callers = 3
		returned := make(chan struct{}, callers)
		for range callers {
			go func() {
				_ = s.Close()
				returned <- struct{}{}
			}()
		}
		for range callers {
			<-returned
		}
		if n := s.Stats().HandlerAbandoned; n != 1 {
			t.Errorf("%d hooks abandoned, want 1", n)
		}
		release()
		synctest.Wait()
		if v, _ := d.GetUint(idxU8, 0); v == 1 {
			t.Error("the abandoned hook's write was stored")
		}
		_ = c.Close()
		<-download
	})
}

// TestServerHookClosesServer: a dictionary hook may call the server's
// methods and Close, which returns to the hook; a Close on another
// goroutine returns too, abandoning the hook.
func TestServerHookClosesServer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, s, d := setup(t, nil)
		closed, held := make(chan struct{}), make(chan struct{})
		d.OnWrite(idxU8, 0, func(*od.Variable, []byte) error {
			if !s.Enabled() || s.Stats().Requests == 0 {
				t.Error("the hook sees a disabled server, or no request")
			}
			_ = s.Close()
			close(closed)
			<-held
			return nil
		})
		download := make(chan error, 1)
		go func() { download <- c.Download(context.Background(), idxU8, 0, []byte{1}) }()
		select {
		case <-closed:
		case <-time.After(5 * time.Second):
			t.Fatal("Close called from the hook did not return")
		}
		other := make(chan struct{})
		go func() {
			_ = s.Close()
			close(other)
		}()
		select {
		case <-other:
		case <-time.After(5 * time.Second):
			t.Fatal("Close on another goroutine waits for the hook")
		}
		close(held)
		_ = c.Close()
		<-download
	})
}

// TestServerHookDoesNotReturnNormally: a read hook and a write hook that
// do not return normally are stopped where the server called them. The
// transfer is aborted, the failure is logged with its stack, and the
// server serves the next request. A watcher's failure is the dictionary's
// (it runs after the write).
func TestServerHookDoesNotReturnNormally(t *testing.T) {
	var buf bytes.Buffer
	var mu sync.Mutex
	log := slog.New(slog.NewTextHandler(lockedWriter{&mu, &buf}, nil))
	c, _, d := setup(t, []ServerOption{WithLogger(log)}, WithTimeout(10*time.Second))
	ctx := ctxT(t)
	var fail atomic.Bool
	fail.Store(true)
	d.OnRead(idxI16, 0, func(_ *od.Variable, stored []byte) ([]byte, error) {
		if fail.Load() {
			panic("read hook of the application")
		}
		return stored, nil
	})
	d.OnWrite(idxU8, 0, func(*od.Variable, []byte) error {
		if fail.Load() {
			panic("write hook of the application")
		}
		return nil
	})
	d.Watch(func(v *od.Variable, _ []byte) {
		if fail.Load() && v.Index == idxReal {
			panic("watcher of the application")
		}
	})
	_, err := c.Upload(ctx, idxI16, 0)
	wantAbort(t, err, canopen.AbortGeneral, true)
	wantAbort(t, c.Download(ctx, idxU8, 0, []byte{1}), canopen.AbortGeneral, true)
	// The application's watchers run on the dictionary's own goroutine,
	// after the write: their failure is counted there.
	if err := c.Download(ctx, idxReal, 0, []byte{0, 0, 0x80, 0x3F}); err != nil {
		t.Errorf("download of an object with a failing watcher: %v", err)
	}
	if err := d.SyncWatchers(ctx); err != nil || d.WatcherStats().Failed != 1 {
		t.Errorf("watcher failures %+v (%v), want 1", d.WatcherStats(), err)
	}
	if err := c.Download(ctx, idxDomain, 0, pattern(100)); err != nil { // an object without failing hooks
		t.Errorf("download between the failures: %v", err)
	}
	callback.SettleLogs(5 * time.Second)
	mu.Lock()
	entries := buf.String()
	mu.Unlock()
	for _, want := range []string{"read hook of the application", "write hook of the application"} {
		if !strings.Contains(entries, want) {
			t.Errorf("no log entry for the %s", want)
		}
	}
	if n := strings.Count(entries, `msg="callback did not return normally"`); n != 2 {
		t.Errorf("%d entries \"callback did not return normally\", want 2:\n%s", n, entries)
	}
	if !strings.Contains(entries, "level=ERROR") || !strings.Contains(entries, "stack=") || !strings.Contains(entries, `callback="dictionary hook"`) {
		t.Errorf("entries lack the level, the callback or the stack:\n%s", entries)
	}
	// The server goes on.
	fail.Store(false)
	if _, err := c.Upload(ctx, idxI16, 0); err != nil {
		t.Errorf("upload after the failures: %v", err)
	}
	if err := c.Download(ctx, idxU8, 0, []byte{2}); err != nil {
		t.Errorf("download after the failures: %v", err)
	}
}

// lockedWriter serialises the writes of a log handler with the test's
// reads.
type lockedWriter struct {
	mu *sync.Mutex
	b  *bytes.Buffer
}

func (w lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

// TestLoggerDoesNotReturnNormally: a log handler that does not return
// normally loses its entry; the server and the client go on.
func TestLoggerDoesNotReturnNormally(t *testing.T) {
	log := slog.New(failingHandler{})
	c, _, _ := setup(t, []ServerOption{WithLogger(log)}, WithLogger(log), WithTimeout(10*time.Second))
	ctx := ctxT(t)
	// An abort makes the server and the client write a debug entry each.
	_, err := c.Upload(ctx, 0x5FFF, 0)
	wantAbort(t, err, canopen.AbortNoObject, true)
	if err := c.Download(ctx, idxU8, 0, []byte{3}); err != nil {
		t.Errorf("download after the logger failed: %v", err)
	}
}

// failingHandler is a log handler none of whose calls returns normally.
type failingHandler struct{}

func (failingHandler) Enabled(context.Context, slog.Level) bool { return true }
func (failingHandler) Handle(context.Context, slog.Record) error {
	panic("log handler of the application")
}
func (h failingHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h failingHandler) WithGroup(string) slog.Handler      { return h }
