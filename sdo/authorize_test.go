// SPDX-License-Identifier: MIT

package sdo

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/internal/callback"
	"github.com/otfabric/go-canopen/internal/testbus"
	"github.com/otfabric/go-canopen/od"
)

// transfer drives one complete transfer of kind through a machine with
// raw client frames and returns the last frame the server sent.
func transfer(m *machine, r *recorder, kind string, idx uint16, sub uint8, data []byte) frame {
	r.take()
	switch kind {
	case "expedited":
		f := muxFrame(ccsInitiateDownload<<5|byte(4-len(data))<<2|3, idx, sub, 0)
		copy(f[4:], data)
		m.handle(f)
	case "segmented":
		m.handle(muxFrame(ccsInitiateDownload<<5|1, idx, sub, uint32(len(data))))
		var toggle byte
		for pos := 0; ; pos += segData {
			end := min(pos+segData, len(data))
			var f frame
			f[0] = toggle<<4 | byte(segData-(end-pos))<<1
			if end == len(data) {
				f[0] |= 1
			}
			copy(f[1:], data[pos:end])
			m.handle(f)
			toggle ^= 1
			if end == len(data) || !m.active() {
				break
			}
		}
	case "block download":
		m.handle(muxFrame(ccsBlockDownload<<5|2, idx, sub, uint32(len(data))))
		if !m.active() {
			break
		}
		n := 0
		for seq, pos := byte(1), 0; pos < len(data) || seq == 1; seq, pos = seq+1, pos+segData {
			end := min(pos+segData, len(data))
			var f frame
			f[0] = seq
			if end == len(data) {
				f[0] |= 0x80
			}
			copy(f[1:], data[pos:end])
			n = segData - (end - pos)
			m.handle(f)
			if end == len(data) {
				break
			}
		}
		m.handle(frame{ccsBlockDownload<<5 | byte(n)<<2 | blkEnd})
	case "upload":
		m.handle(muxFrame(ccsInitiateUpload<<5, idx, sub, 0))
	case "block upload":
		m.handle(frame{ccsBlockUpload << 5, byte(idx), byte(idx >> 8), sub, 127, 0})
	}
	out := r.take()
	if len(out) == 0 {
		return frame{}
	}
	return out[len(out)-1]
}

// TestAuthorizeRefusesEveryTransfer is the refuse-all sweep: every
// sub-object of a dictionary with the communication profile and every
// transfer type, against an Authorizer that refuses everything. No read
// hook runs, no value changes, and every transfer the dictionary would
// allow is asked about and aborted with the refusal's code.
func TestAuthorizeRefusesEveryTransfer(t *testing.T) {
	d, err := od.Standard(od.Config{
		NodeID: testNode, DeviceType: 0x191, VendorID: 1, ProductCode: 2, Revision: 3, SerialNumber: 4,
		DeviceName: "sweep", HardwareVersion: "1", SoftwareVersion: "2", HeartbeatMs: 100, HeartbeatConsumers: 2,
		ErrorHistory: 4, RPDOs: 2, TPDOs: 2, MappingEntries: 4, SDOClients: 1, NodeGuarding: true, Time: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range testDict(t).Objects() {
		if o.Index >= 0x2000 {
			_ = d.Add(o)
		}
	}
	var effects atomic.Int64
	d.Watch(func(*od.Variable, []byte) { effects.Add(1) })
	for _, o := range d.Objects() {
		d.OnRead(o.Index, -1, func(_ *od.Variable, b []byte) ([]byte, error) { effects.Add(1); return b, nil })
		d.OnWrite(o.Index, -1, func(*od.Variable, []byte) error { effects.Add(1); return nil })
	}
	m, r := newMachine(d, 1<<16, 16)
	asked := map[string]int{}
	m.decide = func(req Request) error {
		asked[fmt.Sprintf("%s %s", req.Op, req.Transfer)]++
		if req.ID == 0 || req.Index == 0 && req.SubIndex == 0 {
			t.Errorf("request %+v", req)
		}
		return canopen.AbortLocalControl
	}
	n := 0
	for _, o := range d.Objects() {
		for _, v := range o.Subs {
			if v == nil {
				continue
			}
			data, err := d.Get(v.Index, v.SubIndex)
			if err != nil {
				t.Fatal(err)
			}
			kinds := []string{"upload", "block upload", "segmented", "block download"}
			if len(data) >= 1 && len(data) <= 4 {
				kinds = append(kinds, "expedited")
			}
			for _, kind := range kinds {
				last := transfer(m, r, kind, v.Index, v.SubIndex, data)
				m.reset()
				upload := kind == "upload" || kind == "block upload"
				allowed := upload && v.Access.Readable() || !upload && v.Access.Writable() && od.Validate(v, data) == nil
				if !allowed {
					continue
				}
				n++
				if !last.isAbort() || canopen.AbortCode(last.u32()) != canopen.AbortLocalControl {
					t.Errorf("%s %s: last frame % X, want abort %v", kind, v.Key(), last[:], canopen.AbortLocalControl)
				}
			}
		}
	}
	if effects.Load() != 0 {
		t.Errorf("%d hooks or watchers ran under a refuse-all Authorizer", effects.Load())
	}
	total := 0
	for _, c := range asked {
		total += c
	}
	t.Logf("%d transfers asked about: %v", n, asked)
	if total != n || len(asked) != 5 || n < 150 {
		t.Errorf("asked %v (%d), want %d over the five transfer types", asked, total, n)
	}
}

// TestAuthorizeAllows: an allowed transfer of each type reaches the
// dictionary, with the request describing it; the download's data is the
// complete data.
func TestAuthorizeAllows(t *testing.T) {
	d := testDict(t)
	m, r := newMachine(d, 1<<16, 16)
	var got []Request
	m.decide = func(req Request) error {
		req.Data = append([]byte(nil), req.Data...)
		got = append(got, req)
		return nil
	}
	m.c2s, m.s2c = 0x605, 0x585
	long := pattern(100)
	if f := transfer(m, r, "block download", idxDomain, 0, long); f.isAbort() {
		t.Fatalf("block download aborted: % X", f[:])
	}
	if f := transfer(m, r, "segmented", idxDomain, 0, long[:20]); f.isAbort() {
		t.Fatalf("segmented download aborted: % X", f[:])
	}
	if f := transfer(m, r, "expedited", idxU8, 0, []byte{9}); f.isAbort() {
		t.Fatalf("expedited download aborted: % X", f[:])
	}
	if v, _ := d.GetUint(idxU8, 0); v != 9 {
		t.Errorf("0x%04X = %d", idxU8, v)
	}
	if f := transfer(m, r, "upload", idxString, 0, nil); f.isAbort() {
		t.Fatalf("upload aborted: % X", f[:])
	}
	if len(got) != 4 {
		t.Fatalf("decisions %d, want 4", len(got))
	}
	if got[0].Op != OpDownload || got[0].Transfer != TransferBlock || len(got[0].Data) != 100 || got[0].ClientToServer != 0x605 || got[0].ServerToClient != 0x585 {
		t.Errorf("block download request %+v", got[0])
	}
	if got[1].Transfer != TransferSegmented || len(got[1].Data) != 20 || got[2].Transfer != TransferExpedited {
		t.Errorf("requests %+v %+v", got[1], got[2])
	}
	if got[3].Op != OpUpload || got[3].Data != nil || got[3].Index != idxString {
		t.Errorf("upload request %+v", got[3])
	}
	if got[0].ID == got[1].ID || got[1].ID == got[2].ID {
		t.Error("transfer IDs repeat")
	}
}

// TestAuthorizeAfterChecks: the checks of the dictionary come first; a
// transfer they refuse is not asked about.
func TestAuthorizeAfterChecks(t *testing.T) {
	d := testDict(t)
	m, r := newMachine(d, 1<<16, 16)
	m.decide = func(req Request) error { t.Errorf("asked about %+v", req); return nil }
	for _, tc := range []struct {
		kind string
		idx  uint16
		data []byte
		code canopen.AbortCode
	}{
		{"upload", idxWO, nil, canopen.AbortWriteOnly},
		{"upload", 0x5555, nil, canopen.AbortNoObject},
		{"expedited", idxString, []byte{1}, canopen.AbortReadOnly},
		{"segmented", idxLimited, []byte{1, 2, 3, 4, 5}, canopen.AbortLengthHigh},
		{"expedited", idxLimited, []byte{1, 0, 0, 0}, canopen.AbortValueLow},
	} {
		last := transfer(m, r, tc.kind, tc.idx, 0, tc.data)
		m.reset()
		if !last.isAbort() || canopen.AbortCode(last.u32()) != tc.code {
			t.Errorf("%s 0x%04X: % X, want abort %v", tc.kind, tc.idx, last[:], tc.code)
		}
	}
}

// TestRefusalCodes: the code a refusal is answered with.
func TestRefusalCodes(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want canopen.AbortCode
	}{
		{canopen.AbortReadOnly, canopen.AbortReadOnly},
		{fmt.Errorf("policy: %w", canopen.AbortDeviceState), canopen.AbortDeviceState},
		{errors.New("no"), canopen.AbortUnsupported},
		{canopen.AbortCode(0), canopen.AbortUnsupported},
		{fmt.Errorf("%w: x", canopen.ErrDecisionFailed), canopen.AbortGeneral},
		{fmt.Errorf("%w: x", canopen.ErrLateDecision), canopen.AbortTimeout},
	} {
		if got := refusal(tc.err); got != tc.want {
			t.Errorf("refusal(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
	for _, s := range []fmt.Stringer{OpUpload, OpDownload, Operation(9), TransferExpedited, TransferSegmented, TransferBlock, TransferType(9),
		EventDecided, EventAbortSent, EventAbortReceived, EventCompleted, EventKind(9)} {
		if s.String() == "" {
			t.Error("empty name")
		}
	}
}

// TestEvents: the facts of a server, each with its stage, from a real
// exchange: decided, completed, abort sent, abort received.
func TestEvents(t *testing.T) {
	var mu sync.Mutex
	var evs []Event
	refuse := atomic.Bool{}
	c, s, d := setup(t, []ServerOption{
		WithAuthorizer(func(_ context.Context, req Request) error {
			if refuse.Load() {
				return canopen.AbortLocalControl
			}
			return nil
		}),
		WithEvents(func(ev Event) { mu.Lock(); evs = append(evs, ev); mu.Unlock() }),
	})
	_ = d
	ctx := ctxT(t)
	if err := c.WriteUint8(ctx, idxU8, 0, 7); err != nil {
		t.Fatal(err)
	}
	refuse.Store(true)
	wantAbort(t, c.WriteUint8(ctx, idxU8, 0, 8), canopen.AbortLocalControl, true)
	_, err := c.Upload(ctx, 0x5555, 0)
	wantAbort(t, err, canopen.AbortNoObject, true)
	take := func() []Event {
		mu.Lock()
		defer mu.Unlock()
		out := evs
		evs = nil
		return out
	}
	eventually(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(evs) >= 5 })
	got := take()
	kinds := []EventKind{EventDecided, EventCompleted, EventDecided, EventAbortSent, EventAbortSent}
	for i, k := range kinds {
		if got[i].Kind != k {
			t.Fatalf("event %d = %+v, want %s (all %+v)", i, got[i], k, got)
		}
	}
	if got[0].ID == 0 || got[0].ID != got[1].ID || got[2].ID != got[3].ID || got[0].ID == got[2].ID {
		t.Errorf("transfer IDs do not join: %+v", got)
	}
	if got[2].Code != canopen.AbortLocalControl || got[2].Err == nil || got[3].Code != canopen.AbortLocalControl || got[3].Err != nil {
		t.Errorf("refusal events %+v %+v", got[2], got[3])
	}
	if got[4].Code != canopen.AbortNoObject || got[4].Op != OpUpload {
		t.Errorf("abort event %+v", got[4])
	}
	if s.Stats().AbortsSent != 2 {
		t.Errorf("stats %+v", s.Stats())
	}
	for _, k := range []EventKind{EventDecided, EventAbortSent, EventAbortReceived, EventCompleted, 0} {
		if k.String() == "" {
			t.Error("empty name")
		}
	}
}

// TestEventAbortReceivedAndSendError: a client's abort, and an abort the
// bus refused, are reported as such.
func TestEventAbortReceivedAndSendError(t *testing.T) {
	d := testDict(t)
	var evs []Event
	m, _ := newMachine(d, 1<<16, 16)
	m.event = func(ev Event) { evs = append(evs, ev) }
	errBus := errors.New("bus off")
	m.out = func(frame) error { return errBus }
	m.handle(muxFrame(ccsInitiateDownload<<5|1, idxDomain, 0, 20))
	m.handle(abortFrame(idxDomain, 0, canopen.AbortGeneral))
	m.handle(muxFrame(ccsInitiateUpload<<5, 0x5555, 0, 0))
	if len(evs) != 2 || evs[0].Kind != EventAbortReceived || evs[0].Code != canopen.AbortGeneral ||
		evs[1].Kind != EventAbortSent || !errors.Is(evs[1].Err, errBus) {
		t.Errorf("events %+v", evs)
	}
}

// TestAuthorizerFailures: an Authorizer that panics, ends its goroutine
// or allows after the server's timeout refuses, and the server goes on.
func TestAuthorizerFailures(t *testing.T) {
	var mode atomic.Int32
	var evs []Event
	var mu sync.Mutex
	c, _, d := setup(t, []ServerOption{
		WithTimeout(200 * time.Millisecond),
		WithAuthorizer(func(ctx context.Context, req Request) error {
			switch mode.Load() {
			case 1:
				panic("authorizer")
			case 2:
				runtime.Goexit()
			case 3:
				<-ctx.Done()
			}
			return nil
		}),
		WithEvents(func(ev Event) {
			if ev.Kind == EventDecided {
				mu.Lock()
				evs = append(evs, ev)
				mu.Unlock()
			}
		}),
	}, WithTimeout(time.Second))
	ctx := ctxT(t)
	for i, tc := range []struct {
		mode int32
		code canopen.AbortCode
		err  error
	}{{1, canopen.AbortGeneral, canopen.ErrDecisionFailed}, {2, canopen.AbortGeneral, canopen.ErrDecisionFailed}, {3, canopen.AbortTimeout, canopen.ErrLateDecision}} {
		mode.Store(tc.mode)
		wantAbort(t, c.WriteUint8(ctx, idxU8, 0, 3), tc.code, true)
		mode.Store(0)
		if err := c.WriteUint8(ctx, idxU8, 0, 4); err != nil {
			t.Fatalf("mode %d: the server did not go on: %v", tc.mode, err)
		}
		// The events are delivered on a goroutine of their own.
		eventually(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(evs) >= 2*(i+1) })
		mu.Lock()
		if !errors.Is(evs[2*i].Err, tc.err) {
			t.Errorf("mode %d: decisions %+v", tc.mode, evs)
		}
		mu.Unlock()
	}
	if v, _ := d.GetUint(idxU8, 0); v != 4 {
		t.Errorf("value %d", v)
	}
}

// TestAuthorizerLateAfterClose: Close does not wait for a pending
// decision, and one that allows after the server was closed refuses:
// nothing is written.
func TestAuthorizerLateAfterClose(t *testing.T) {
	checkLeaks(t)
	buses := testbus.Ports(t, 2)
	d := testDict(t)
	asked, release := make(chan struct{}), make(chan struct{})
	srv := startServer(t, buses[0], d, WithAuthorizer(func(ctx context.Context, req Request) error {
		close(asked)
		<-release
		return nil
	}))
	c := newClient(t, buses[1], WithTimeout(300*time.Millisecond))
	done := make(chan error, 1)
	go func() { done <- c.WriteUint8(context.Background(), idxU8, 0, 42) }()
	<-asked
	closed := make(chan struct{})
	go func() { _ = srv.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close waits for the pending decision")
	}
	close(release)
	<-done
	if v, _ := d.GetUint(idxU8, 0); v == 42 {
		t.Error("a late allow after Close wrote the value")
	}
}

// TestAuthorizerClosesServer: an Authorizer may close its server; the
// transfer is refused and Close does not wait for itself.
func TestAuthorizerClosesServer(t *testing.T) {
	buses := testbus.Ports(t, 2)
	d := testDict(t)
	var srv *Server
	srv = startServer(t, buses[0], d, WithAuthorizer(func(ctx context.Context, req Request) error {
		_ = srv.Close()
		return nil
	}))
	c := newClient(t, buses[1], WithTimeout(200*time.Millisecond))
	_ = c.WriteUint8(ctxT(t), idxU8, 0, 42)
	if v, _ := d.GetUint(idxU8, 0); v == 42 {
		t.Error("written after the Authorizer closed the server")
	}
}

// TestHookGoexitKeepsServer: a dictionary hook that calls runtime.Goexit
// (as t.FailNow does) aborts its transfer with AbortGeneral, and the
// server answers the next request.
func TestHookGoexitKeepsServer(t *testing.T) {
	c, _, d := setup(t, nil)
	d.OnWrite(idxU8, 0, func(*od.Variable, []byte) error { runtime.Goexit(); return nil })
	ctx := ctxT(t)
	wantAbort(t, c.WriteUint8(ctx, idxU8, 0, 1), canopen.AbortGeneral, true)
	if _, err := c.ReadUint(ctx, 0x1000, 0); err != nil {
		t.Fatalf("the server stopped: %v", err)
	}
}

// TestEventHandlerFailureChangesNothing: an event handler that panics or
// ends its goroutine changes nothing the server does.
func TestEventHandlerFailureChangesNothing(t *testing.T) {
	var n atomic.Int32
	c, _, d := setup(t, []ServerOption{WithEvents(func(Event) {
		if n.Add(1)%2 == 0 {
			panic("events")
		}
		runtime.Goexit()
	})})
	ctx := ctxT(t)
	for i := range 3 {
		if err := c.WriteUint8(ctx, idxU8, 0, uint8(i+1)); err != nil {
			t.Fatal(err)
		}
	}
	// The completed event follows the confirmation the client waited for.
	deadline := time.Now().Add(2 * time.Second)
	for n.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if v, _ := d.GetUint(idxU8, 0); v != 3 || n.Load() < 3 {
		t.Errorf("value %d, events %d", v, n.Load())
	}
}

// TestUnsetPathAllocations pins the allocations of an expedited upload
// and download through the server's machine with no Authorizer and no
// events: the decision points add nothing to the path, and a dictionary
// access that runs no hook or watcher of the application runs on the
// server's goroutine, allocating less than v0.6.4's (measured with
// go1.27.4 darwin/arm64).
// The budgets of TestUnsetPathAllocations; v0.6.4 made 5 and 4.
const (
	allocsUpload   = 2
	allocsDownload = 2
)

func TestUnsetPathAllocations(t *testing.T) {
	d := testDict(t)
	m, r := newMachine(d, 1<<16, 16)
	log := slog.New(slog.DiscardHandler)
	m.guarded(context.Background(), log, new(callback.Slot), new(callback.Term))
	up := muxFrame(ccsInitiateUpload<<5, idxU8, 0, 0)
	down := muxFrame(ccsInitiateDownload<<5|3<<2|3, idxU8, 0, 5)
	r.out = make([]frame, 0, 4)
	upload := testing.AllocsPerRun(200, func() { m.handle(up); r.out = r.out[:0] })
	download := testing.AllocsPerRun(200, func() { m.handle(down); r.out = r.out[:0] })
	t.Logf("allocations: upload %.0f, download %.0f", upload, download)
	if upload > allocsUpload || download > allocsDownload {
		t.Errorf("allocations: upload %.0f (budget %d), download %.0f (budget %d)", upload, allocsUpload, download, allocsDownload)
	}
}

// TestCloseAbandonsEventHandler: Close abandons an event handler that
// blocks and counts it.
func TestCloseAbandonsEventHandler(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	var once atomic.Bool
	c, s, _ := setup(t, []ServerOption{WithEvents(func(Event) {
		if once.CompareAndSwap(false, true) {
			close(entered)
			<-release
		}
	})})
	go func() { _ = c.WriteUint8(ctxT(t), idxU8, 0, 1) }()
	<-entered
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if st := s.Stats(); st.HandlerAbandoned != 1 {
		t.Errorf("abandoned %d, want 1", st.HandlerAbandoned)
	}
}
