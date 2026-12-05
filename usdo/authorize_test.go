// SPDX-License-Identifier: MIT

package usdo

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/od"
)

// authPair starts a server of node 3 with opts and a client of node 9.
func authPair(t *testing.T, opts ...Option) (*Server, *od.Dictionary, *Client) {
	t.Helper()
	p := fdPorts(t, 2)
	s, d := startServer(t, p[0], 3, append([]Option{WithTimeout(500 * time.Millisecond)}, opts...)...)
	c := startClient(t, p[1], 9, WithTimeout(time.Second))
	return s, d, c
}

// watch counts every hook and watcher call of d.
func watch(d *od.Dictionary) *atomic.Int64 {
	var effects atomic.Int64
	d.Watch(func(*od.Variable, []byte) { effects.Add(1) })
	for _, o := range d.Objects() {
		d.OnRead(o.Index, -1, func(_ *od.Variable, b []byte) ([]byte, error) { effects.Add(1); return b, nil })
		d.OnWrite(o.Index, -1, func(*od.Variable, []byte) error { effects.Add(1); return nil })
	}
	return &effects
}

func TestAuthorizeRefusesEveryTransfer(t *testing.T) {
	var mu sync.Mutex
	asked := map[string]int{}
	d, err := od.Standard(od.Config{
		NodeID: 3, DeviceType: 0x191, VendorID: 1, ProductCode: 2, Revision: 3, SerialNumber: 4,
		DeviceName: "sweep", HardwareVersion: "1", SoftwareVersion: "2", HeartbeatMs: 100, HeartbeatConsumers: 2,
		ErrorHistory: 4, RPDOs: 2, TPDOs: 2, MappingEntries: 4, SDOClients: 1, NodeGuarding: true, Time: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range device(t, 3).Objects() {
		if o.Index >= 0x2000 {
			_ = d.Add(o)
		}
	}
	p := fdPorts(t, 2)
	c := startClient(t, p[1], 9, WithTimeout(time.Second))
	s, err := NewServer(p[0], d, WithAuthorizer(func(_ context.Context, r Request) error {
		mu.Lock()
		asked[fmt.Sprintf("%s %s", r.Op, r.Transfer)]++
		mu.Unlock()
		if r.ID == 0 || r.Client != 9 || r.Dest != 3 {
			t.Errorf("request %+v", r)
		}
		return AbortHardware
	}))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	effects := watch(d)
	ctx := tctx(t)
	n := 0
	try := func(what string, v *od.Variable, err error) {
		t.Helper()
		n++
		if !errors.Is(err, AbortHardware) {
			t.Errorf("%s %s: %v, want %v", what, v.Key(), err, AbortHardware)
		}
	}
	for _, o := range d.Objects() {
		for _, v := range o.Subs {
			if v == nil {
				continue
			}
			if v.Access.Readable() {
				_, err := c.Upload(ctx, 3, v.Index, v.SubIndex)
				try("upload", v, err)
			}
			data, err := d.Get(v.Index, v.SubIndex)
			if err != nil {
				t.Fatal(err)
			}
			if !v.Access.Writable() || od.Validate(v, data) != nil {
				continue
			}
			if len(data) > 0 {
				try("expedited download", v, c.Download(ctx, 3, v.Index, v.SubIndex, data))
			}
			if v.DataType == canopen.Domain || v.DataType == canopen.VisibleString || v.DataType == canopen.OctetString {
				long := pattern(MaxExpedited+40, 'a')
				if od.Validate(v, long) != nil {
					continue
				}
				try("segmented download", v, c.Download(ctx, 3, v.Index, v.SubIndex, long))
				try("bulk download", v, c.Download(ctx, 3, v.Index, v.SubIndex, long, UseBulk(true)))
			}
		}
	}
	if effects.Load() != 0 {
		t.Errorf("%d hooks or watchers ran under a refuse-all Authorizer", effects.Load())
	}
	total := 0
	for _, k := range asked {
		total += k
	}
	t.Logf("%d transfers asked about: %v", n, asked)
	if total != n || len(asked) != 4 || n < 150 {
		t.Errorf("asked %v (%d), want %d over the four transfer types", asked, total, n)
	}
}

func TestAuthorizeAllows(t *testing.T) {
	reqs := make(chan Request, 8)
	_, d, c := authPair(t, WithAuthorizer(func(_ context.Context, r Request) error {
		r.Data = append([]byte(nil), r.Data...)
		reqs <- r
		return nil
	}))
	ctx := tctx(t)
	long := pattern(MaxExpedited+40, 1)
	if err := c.Download(ctx, 3, idxDomain, 0, long, UseBulk(true)); err != nil {
		t.Fatal(err)
	}
	if r := <-reqs; r.Op != OpDownload || r.Transfer != TransferBulk || !equal(r.Data, long) || r.Session == 0 && r.ID == 0 {
		t.Fatalf("request %+v", r)
	}
	if err := c.Download(ctx, 3, idxDomain, 0, long[:MaxExpedited+1]); err != nil {
		t.Fatal(err)
	}
	if r := <-reqs; r.Transfer != TransferSegmented || len(r.Data) != MaxExpedited+1 {
		t.Fatalf("request %+v", r)
	}
	if err := c.Download(ctx, 3, idxU8, 0, []byte{7}); err != nil {
		t.Fatal(err)
	}
	if r := <-reqs; r.Transfer != TransferExpedited || r.Index != idxU8 || !equal(r.Data, []byte{7}) {
		t.Fatalf("request %+v", r)
	}
	got, err := c.Upload(ctx, 3, idxU8, 0)
	if err != nil || !equal(got, []byte{7}) {
		t.Fatal(got, err)
	}
	if r := <-reqs; r.Op != OpUpload || r.Data != nil || r.Transfer != TransferExpedited {
		t.Fatalf("request %+v", r)
	}
	if b, _ := d.Get(idxDomain, 0); len(b) != MaxExpedited+1 {
		t.Fatalf("domain %d bytes", len(b))
	}
}

// The Authorizer is not asked about what the server refuses anyway.
func TestAuthorizeAfterChecks(t *testing.T) {
	var asked atomic.Int32
	_, d, c := authPair(t, WithAuthorizer(func(context.Context, Request) error { asked.Add(1); return nil }))
	lim := od.NewVar(0x2100, "limited", canopen.Unsigned8, od.AccessRW, uint8(1))
	lim.Subs[0].High = []byte{10}
	if err := d.Add(lim); err != nil {
		t.Fatal(err)
	}
	ctx := tctx(t)
	if err := c.Download(ctx, 3, 0x2100, 0, []byte{11}); !errors.Is(err, AbortValueHigh) {
		t.Fatalf("over the limit: %v", err)
	}
	for _, err := range []error{
		c.Download(ctx, 3, 0x2FFF, 0, []byte{1}),
		c.Download(ctx, 3, idxRO, 0, []byte{1, 2}),
		c.Download(ctx, 3, idxU8, 0, []byte{1, 2}),
		func() error { _, err := c.Upload(ctx, 3, idxWO, 0); return err }(),
		func() error { _, err := c.Upload(ctx, 3, 0x2FFF, 0); return err }(),
	} {
		if !errors.As(err, new(*AbortError)) {
			t.Fatalf("not an abort: %v", err)
		}
	}
	if asked.Load() != 0 {
		t.Fatalf("asked %d times", asked.Load())
	}
}

func TestRefusalCodes(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want AbortCode
	}{
		{AbortReadOnly, AbortReadOnly},
		{fmt.Errorf("wrapped: %w", AbortValueHigh), AbortValueHigh},
		{canopen.AbortLocalControl, codeOf(canopen.AbortLocalControl)},
		{errors.New("no"), AbortTransfer},
		{fmt.Errorf("%w: x", canopen.ErrDecisionFailed), AbortUnknown},
		{fmt.Errorf("%w: x", canopen.ErrLateDecision), AbortTimeout},
		{AbortCode(0), AbortTransfer},
	} {
		if got := refusal(tc.err); got != tc.want {
			t.Errorf("refusal(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
	for _, s := range []fmt.Stringer{OpUpload, OpDownload, Operation(9), TransferExpedited, TransferSegmented, TransferBulk, TransferType(9),
		EventDecided, EventAbortSent, EventAbortReceived, EventCompleted, EventKind(9)} {
		if s.String() == "" {
			t.Error("empty name")
		}
	}
}

func TestEvents(t *testing.T) {
	evs := make(chan Event, 32)
	var refuse atomic.Bool
	_, _, c := authPair(t, WithEvents(func(e Event) { evs <- e }), WithAuthorizer(func(context.Context, Request) error {
		if refuse.Load() {
			return AbortHardware
		}
		return nil
	}))
	ctx := tctx(t)
	next := func(kind EventKind) Event {
		t.Helper()
		for {
			select {
			case e := <-evs:
				if e.Kind == kind {
					return e
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("no %v event", kind)
			}
		}
	}
	if err := c.Download(ctx, 3, idxU8, 0, []byte{1}); err != nil {
		t.Fatal(err)
	}
	dec := next(EventDecided)
	done := next(EventCompleted)
	if dec.Code != 0 || dec.ID == 0 || done.ID != dec.ID || done.Op != OpDownload || done.Client != 9 || done.Index != idxU8 {
		t.Fatalf("decided %+v, completed %+v", dec, done)
	}
	refuse.Store(true)
	if _, err := c.Upload(ctx, 3, idxU8, 0); !errors.Is(err, AbortHardware) {
		t.Fatal(err)
	}
	dec = next(EventDecided)
	sent := next(EventAbortSent)
	if dec.Code != AbortHardware || dec.Err == nil || sent.ID != dec.ID || sent.Code != AbortHardware || sent.Op != OpUpload {
		t.Fatalf("decided %+v, abort %+v", dec, sent)
	}
}

func TestEventAbortReceived(t *testing.T) {
	evs := make(chan Event, 32)
	p := fdPorts(t, 2)
	startServer(t, p[0], 3, WithEvents(func(e Event) { evs <- e }))
	r := newRaw(t, p[1])
	// A segmented download started, then aborted by the client.
	r.send(9, Message{Dest: 3, Cmd: CmdDownloadInit, Session: 1, Index: idxDomain, Size: 200})
	if _, m := r.recv(2 * time.Second); m.Cmd != CmdDownloadInitOK {
		t.Fatalf("response %v", m)
	}
	r.send(9, Message{Dest: 3, Cmd: CmdAbort, Session: 1, Index: idxDomain, Abort: AbortUnknown})
	for {
		select {
		case e := <-evs:
			if e.Kind == EventAbortReceived {
				if e.ID == 0 || e.Index != idxDomain || e.Op != OpDownload {
					t.Fatalf("event %+v", e)
				}
				return
			}
		case <-time.After(2 * time.Second):
			t.Fatal("no abort-received event")
		}
	}
}

func TestAuthorizerFailures(t *testing.T) {
	for _, tc := range []struct {
		name   string
		decide func(context.Context) error
		want   AbortCode
	}{
		{"panic", func(context.Context) error { panic("boom") }, AbortUnknown},
		{"goexit", func(context.Context) error { runtime.Goexit(); return nil }, AbortUnknown},
		{"late", func(ctx context.Context) error { <-ctx.Done(); return nil }, AbortTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			_, d, c := authPair(t, WithTimeout(100*time.Millisecond), WithAuthorizer(func(ctx context.Context, _ Request) error {
				if calls.Add(1) == 1 {
					return tc.decide(ctx)
				}
				return nil
			}))
			effects := watch(d)
			ctx := tctx(t)
			if err := c.Download(ctx, 3, idxU8, 0, []byte{5}); !errors.Is(err, tc.want) {
				t.Fatalf("%v, want %v", err, tc.want)
			}
			if effects.Load() != 0 {
				t.Fatal("refused download reached the dictionary")
			}
			// The server goes on.
			if err := c.Download(ctx, 3, idxU8, 0, []byte{6}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestAuthorizerLateAfterClose(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	evs := make(chan Event, 8)
	s, d, c := authPair(t, WithEvents(func(e Event) { evs <- e }), WithAuthorizer(func(ctx context.Context, _ Request) error {
		close(entered)
		<-ctx.Done()
		<-release // still deciding when Close returns: abandoned
		return nil
	}))
	effects := watch(d)
	go func() { <-entered; _ = s.Close() }()
	_ = c.Download(tctx(t), 3, idxU8, 0, []byte{5}, WithCallTimeout(300*time.Millisecond))
	// Close abandoned the decision (counted); the events after Close are
	// not delivered, one delivered before it reports the late decision.
	if got := s.Stats().Abandoned; got != 1 {
		t.Fatalf("%d abandoned, want 1", got)
	}
	close(release) // the late allow
	for quiet := false; !quiet; {
		select {
		case e := <-evs:
			if e.Kind == EventDecided && (!errors.Is(e.Err, canopen.ErrLateDecision) || e.Code != AbortTimeout) {
				t.Fatalf("event %+v", e)
			}
		case <-time.After(200 * time.Millisecond):
			quiet = true
		}
	}
	if effects.Load() != 0 {
		t.Fatal("late allow reached the dictionary")
	}
}

func TestAuthorizerClosesServer(t *testing.T) {
	var s *Server
	closed := make(chan error, 1)
	s, _, c := authPair(t, WithAuthorizer(func(context.Context, Request) error {
		closed <- s.Close()
		return nil
	}))
	_ = c.Download(tctx(t), 3, idxU8, 0, []byte{5}, WithCallTimeout(300*time.Millisecond))
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close from the authorizer did not return")
	}
}

func TestEventHandlerFailureChangesNothing(t *testing.T) {
	for _, fail := range []func(){func() { panic("boom") }, runtime.Goexit} {
		_, _, c := authPair(t, WithEvents(func(Event) { fail() }))
		ctx := tctx(t)
		if err := c.Download(ctx, 3, idxU8, 0, []byte{5}); err != nil {
			t.Fatal(err)
		}
		if got, err := c.Upload(ctx, 3, idxU8, 0); err != nil || !equal(got, []byte{5}) {
			t.Fatal(got, err)
		}
	}
}

// A dictionary hook that calls runtime.Goexit refuses its transfer; the
// server goes on.
func TestHookGoexitKeepsServer(t *testing.T) {
	_, d, c := authPair(t)
	var calls atomic.Int32
	d.OnWrite(idxU8, 0, func(*od.Variable, []byte) error {
		if calls.Add(1) == 1 {
			runtime.Goexit()
		}
		return nil
	})
	ctx := tctx(t)
	if err := c.Download(ctx, 3, idxU8, 0, []byte{5}); !errors.As(err, new(*AbortError)) {
		t.Fatalf("hook Goexit: %v", err)
	}
	if err := c.Download(ctx, 3, idxU8, 0, []byte{6}); err != nil {
		t.Fatal(err)
	}
}

func TestClientRefusesServerOptions(t *testing.T) {
	p := fdPorts(t, 1)
	for _, opt := range []Option{
		WithAuthorizer(func(context.Context, Request) error { return nil }),
		WithEvents(func(Event) {}),
	} {
		if _, err := NewClient(p[0], 9, opt); !errors.Is(err, errServerOnly) {
			t.Fatal(err)
		}
	}
}
