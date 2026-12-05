// SPDX-License-Identifier: MIT

package usdo

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/od"
)

// TestServerAccessesBoundedBySessions (C5): accesses that run the
// application's code take a slot of WithMaxSessions while they run; one
// more is refused with AbortBusy, and the slot is free again once the
// access returned.
func TestServerAccessesBoundedBySessions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := fdPorts(t, 3)
		s, d := startServer(t, p[0], 5, WithMaxSessions(1))
		c1 := startClient(t, p[1], 1, WithTimeout(time.Hour))
		c2 := startClient(t, p[2], 2, WithTimeout(time.Hour))
		entered, release := make(chan struct{}), make(chan struct{})
		first := true
		d.OnRead(idxU8, 0, func(_ *od.Variable, stored []byte) ([]byte, error) {
			if first {
				first = false
				close(entered)
				<-release
			}
			return stored, nil
		})
		done := make(chan error, 1)
		go func() { _, err := c1.Upload(context.Background(), 5, idxU8, 0); done <- err }()
		<-entered
		_, err := c2.Upload(context.Background(), 5, idxU8, 0)
		var ae *AbortError
		if !errors.As(err, &ae) || ae.Code != AbortBusy {
			t.Errorf("second access while one runs: %v, want AbortBusy", err)
		}
		close(release)
		if err := <-done; err != nil {
			t.Errorf("first access: %v", err)
		}
		if _, err := c2.Upload(context.Background(), 5, idxU8, 0); err != nil {
			t.Errorf("access after the first returned: %v", err)
		}
		if s.Stats().Busy != 1 {
			t.Errorf("busy %d, want 1", s.Stats().Busy)
		}
	})
}

// TestServerSegmentedDownloadBoundedBySessions: the limit holds for a
// segmented download too. Its last segment, whose write runs the
// application's hook, is refused with AbortBusy while another access
// runs, and the object keeps its value.
func TestServerSegmentedDownloadBoundedBySessions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := fdPorts(t, 3)
		s, d := startServer(t, p[0], 5, WithMaxSessions(1))
		c1 := startClient(t, p[1], 1, WithTimeout(time.Hour))
		c2 := startClient(t, p[2], 2, WithTimeout(time.Hour))
		entered, release := make(chan struct{}), make(chan struct{})
		d.OnRead(idxU8, 0, func(_ *od.Variable, stored []byte) ([]byte, error) {
			close(entered)
			<-release
			return stored, nil
		})
		written := 0
		d.OnWrite(idxDomain, 0, func(*od.Variable, []byte) error { written++; return nil })
		before, _ := d.Get(idxDomain, 0)
		done := make(chan error, 1)
		go func() { _, err := c1.Upload(context.Background(), 5, idxU8, 0); done <- err }()
		<-entered
		data := bytes.Repeat([]byte{0xA5}, 200)
		err := c2.Download(context.Background(), 5, idxDomain, 0, data)
		var ae *AbortError
		if !errors.As(err, &ae) || ae.Code != AbortBusy {
			t.Errorf("segmented download while an access runs: %v, want AbortBusy", err)
		}
		close(release)
		if err := <-done; err != nil {
			t.Errorf("first access: %v", err)
		}
		if after, _ := d.Get(idxDomain, 0); written != 0 || !bytes.Equal(after, before) {
			t.Errorf("refused download wrote: hook %d, value %x", written, after)
		}
		if s.Stats().Busy != 1 {
			t.Errorf("busy %d, want 1", s.Stats().Busy)
		}
	})
}

// TestServerRestartDropsRunningAccess (C7): a client restarts its session
// while the access of the first request still runs; the first request's
// result is dropped (no answer for it) and the new request is answered.
func TestServerRestartDropsRunningAccess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := fdPorts(t, 2)
		s, d := startServer(t, p[0], 5)
		r := newRaw(t, p[1])
		entered, release := make(chan struct{}), make(chan struct{})
		first := true
		d.OnRead(idxU8, 0, func(_ *od.Variable, stored []byte) ([]byte, error) {
			if first {
				first = false
				close(entered)
				<-release
			}
			return stored, nil
		})
		req := Message{Dest: 5, Session: 1, Cmd: CmdUpload, Index: idxU8}
		r.send(7, req)
		<-entered
		r.send(7, req) // the same session again: a restart
		synctest.Wait()
		from, m := r.recv(time.Second)
		if from != 5 || m.Cmd != CmdUploadExpedited {
			t.Fatalf("answer to the restarted request: %v from %d", m, from)
		}
		close(release)
		synctest.Wait()
		r.none(time.Second)
		if s.Stats().Restarts != 1 {
			t.Errorf("restarts %d, want 1", s.Stats().Restarts)
		}
	})
}

// TestServerAccessResults: the result of an access that runs on a
// goroutine of its own is answered as one on the server's goroutine: a
// refusal of the Authorizer, a hook's error, a hook that panics, and
// segmented and bulk downloads written by a hook.
func TestServerAccessResults(t *testing.T) {
	p := fdPorts(t, 2)
	_, d := startServer(t, p[0], 5, WithAuthorizer(func(_ context.Context, req Request) error {
		if req.Index == idxRO {
			return canopen.AbortNoData
		}
		return nil
	}))
	c := startClient(t, p[1], 1, WithTimeout(5*time.Second))
	ctx := tctx(t)
	d.OnRead(idxU32, 0, func(*od.Variable, []byte) ([]byte, error) { return nil, canopen.AbortNoData })
	d.OnWrite(idxU8, 0, func(*od.Variable, []byte) error { panic("write hook") })
	var written []byte
	d.OnWrite(idxDomain, 0, func(_ *od.Variable, b []byte) error { written = append([]byte(nil), b...); return nil })
	code := func(err error) AbortCode {
		var ae *AbortError
		if errors.As(err, &ae) {
			return ae.Code
		}
		return 0
	}
	if _, err := c.Upload(ctx, 5, idxRO, 0); code(err) == 0 {
		t.Errorf("upload refused by the Authorizer: %v", err)
	}
	if _, err := c.Upload(ctx, 5, idxU32, 0); code(err) == 0 {
		t.Errorf("upload whose read hook fails: %v", err)
	}
	if err := c.Download(ctx, 5, idxU8, 0, []byte{1}); code(err) != FromSDO(canopen.AbortGeneral) {
		t.Errorf("download whose write hook panics: %v, want the abort of AbortGeneral", err)
	}
	data := pattern(300, 3)
	if err := c.Download(ctx, 5, idxDomain, 0, data); err != nil || !equal(written, data) {
		t.Errorf("segmented download through a write hook: %v (%d bytes written)", err, len(written))
	}
	written = nil
	if err := c.Download(ctx, 5, idxDomain, 0, pattern(5000, 4), UseBulk(true)); err != nil || len(written) != 5000 {
		t.Errorf("bulk download through a write hook: %v (%d bytes written)", err, len(written))
	}
}
