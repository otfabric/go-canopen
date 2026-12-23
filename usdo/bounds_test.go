// SPDX-License-Identifier: MIT

package usdo

import (
	"context"
	"runtime"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/od"
)

// TestAbandonedDecisionKeepsPlace (C1, C6): a decision past its deadline
// keeps its place among the WithMaxSessions accesses until it returns:
// further transfers are refused with AbortBusy.
func TestAbandonedDecisionKeepsPlace(t *testing.T) {
	hold := make(chan struct{})
	var running, most atomic.Int64
	var free atomic.Bool
	s, d, c := authPair(t, WithTimeout(20*time.Millisecond), WithMaxSessions(2), WithAuthorizer(func(context.Context, Request) error {
		if free.Load() {
			return nil
		}
		most.Store(max(most.Load(), running.Add(1)))
		defer running.Add(-1)
		<-hold
		return nil
	}))
	ctx := tctx(t)
	for range 10 {
		if err := c.Download(ctx, 3, idxU8, 0, []byte{1}); err == nil {
			t.Fatal("a download without a decision succeeded")
		}
	}
	if n := most.Load(); n > 2 {
		t.Errorf("%d decisions ran at once, want at most 2", n)
	}
	if st := s.Stats(); st.Busy != 8 || st.Abandoned != 2 {
		t.Errorf("busy %d, abandoned %d, want 8 and 2", st.Busy, st.Abandoned)
	}
	free.Store(true)
	close(hold)
	deadline := time.Now().Add(5 * time.Second)
	for c.Download(ctx, 3, idxU8, 0, []byte{5}) != nil {
		if time.Now().After(deadline) {
			t.Fatal("the places are not free after the decisions returned")
		}
	}
	if v, _ := d.GetUint(idxU8, 0); v != 5 {
		t.Errorf("value %d, want 5", v)
	}
}

// TestEndedTransferWritesNothing: once a transfer ended (the client
// aborted it or started another with the session, the server was disabled
// or got a stop command), neither its decision nor a hook that still runs
// lets it write.
func TestEndedTransferWritesNothing(t *testing.T) {
	end := map[string]func(s *Server, r *raw){
		"restart": func(_ *Server, r *raw) {
			r.send(7, Message{Dest: 5, Session: 1, Cmd: CmdUpload, Index: idxU8})
		},
		"abort": func(_ *Server, r *raw) {
			r.send(7, Message{Dest: 5, Session: 1, Cmd: CmdAbort, Index: idxU8, Abort: AbortTimeout})
		},
		"disable": func(s *Server, _ *raw) { s.SetEnabled(false); s.SetEnabled(true) },
		"stop": func(_ *Server, r *raw) {
			f := canbus.Frame{ID: canopen.FuncNMT, Len: 2, Flags: canbus.FlagFD}
			f.Data[0], f.Data[1] = byte(canopen.NMTStop), 5
			if err := r.bus.Send(context.Background(), &f); err != nil {
				r.t.Fatal(err)
			}
		},
	}
	for name, end := range end {
		for _, stage := range []string{"decision", "hook"} {
			t.Run(name+" in "+stage, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					p := fdPorts(t, 2)
					entered, hold := make(chan struct{}), make(chan struct{})
					var n atomic.Int32
					block := func() {
						if n.Add(1) == 1 {
							close(entered)
							<-hold
						}
					}
					opts := []Option{WithTimeout(time.Second), WithStopFence()}
					if stage == "decision" {
						opts = append(opts, WithAuthorizer(func(context.Context, Request) error { block(); return nil }))
					}
					s, d := startServer(t, p[0], 5, opts...)
					if stage == "hook" {
						d.OnWrite(idxU8, 0, func(*od.Variable, []byte) error { block(); return nil })
					}
					before, _ := d.GetUint(idxU8, 0)
					r := newRaw(t, p[1])
					time.Sleep(time.Millisecond) // the stop command is after the server was enabled
					r.send(7, Message{Dest: 5, Session: 1, Cmd: CmdDownloadExpedited, Index: idxU8, Data: []byte{0x5A}})
					<-entered
					end(s, r)
					synctest.Wait()
					close(hold)
					synctest.Wait()
					if v, _ := d.GetUint(idxU8, 0); v != before {
						t.Errorf("value 0x%X written after the transfer ended", v)
					}
				})
			})
		}
	}
}

// TestAbortOfRunningTransfer: the client's abort of a transfer whose
// decision runs is counted and reported, with the transfer's ID.
func TestAbortOfRunningTransfer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := fdPorts(t, 2)
		entered := make(chan struct{})
		ids := make(chan uint64, 1)
		evs := make(chan Event, 8)
		s, _ := startServer(t, p[0], 5, WithTimeout(time.Second), WithAuthorizer(func(ctx context.Context, r Request) error {
			ids <- r.ID
			close(entered)
			<-ctx.Done()
			return nil
		}), WithEvents(func(ev Event) { evs <- ev }))
		r := newRaw(t, p[1])
		r.send(7, Message{Dest: 5, Session: 1, Cmd: CmdDownloadExpedited, Index: idxU8, Data: []byte{1}})
		<-entered
		r.send(7, Message{Dest: 5, Session: 1, Cmd: CmdAbort, Index: idxU8, Abort: AbortTimeout})
		synctest.Wait()
		id := <-ids
		seen := map[EventKind]Event{}
		for len(evs) > 0 {
			ev := <-evs
			seen[ev.Kind] = ev
		}
		if ev := seen[EventAbortReceived]; ev.ID != id || ev.Op != OpDownload {
			t.Errorf("abort event %+v, want transfer %d", ev, id)
		}
		if ev := seen[EventDecided]; ev.Code == 0 {
			t.Errorf("decided event %+v, want a refusal", ev)
		}
		if st := s.Stats(); st.AbortsReceived != 1 || st.Downloads != 0 || st.AbortsSent != 0 {
			t.Errorf("stats %+v", st)
		}
	})
}

// TestAbortLoopKeepsPlaces (C1, C5, C6): a client that starts and aborts
// transfers of one session, while the Authorizer ignores its context,
// never gets more decisions running than WithMaxSessions. On one
// processor the abort often comes before the waiter sees it.
func TestAbortLoopKeepsPlaces(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	hold := make(chan struct{})
	var running atomic.Int64
	p := fdPorts(t, 2)
	s, _ := startServer(t, p[0], 5, WithTimeout(time.Second), WithMaxSessions(2), WithAuthorizer(func(context.Context, Request) error {
		running.Add(1)
		<-hold
		return nil
	}))
	r := newRaw(t, p[1])
	for range 1000 {
		r.send(7, Message{Dest: 5, Session: 1, Cmd: CmdDownloadExpedited, Index: idxU8, Data: []byte{1}})
		time.Sleep(100 * time.Microsecond)
		r.send(7, Message{Dest: 5, Session: 1, Cmd: CmdAbort, Index: idxU8, Abort: AbortTimeout})
		time.Sleep(100 * time.Microsecond)
	}
	if n := running.Load(); n > 2 {
		t.Errorf("%d decisions run, want at most 2", n)
	}
	close(hold)
	for deadline := time.Now().Add(5 * time.Second); s.jobs.Load() != 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d places held after every decision returned", s.jobs.Load())
		}
	}
	done := make(chan struct{})
	go func() { _ = s.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return")
	}
}

// TestServerAbortEndsAccess: a transfer the server aborts for another
// message of its session, while its hook runs, writes nothing.
func TestServerAbortEndsAccess(t *testing.T) {
	for name, m := range map[string]Message{
		"last segment":   {Dest: 5, Session: 1, Cmd: CmdDownloadLast, Data: []byte{1}},
		"upload segment": {Dest: 5, Session: 1, Cmd: CmdUploadSegment, Counter: 1},
		"response":       {Dest: 5, Session: 1, Cmd: CmdDownloadExpeditedOK, Index: idxU8},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := fdPorts(t, 2)
				entered, hold := make(chan struct{}), make(chan struct{})
				s, d := startServer(t, p[0], 5, WithTimeout(time.Second))
				d.OnWrite(idxU8, 0, func(*od.Variable, []byte) error { close(entered); <-hold; return nil })
				before, _ := d.GetUint(idxU8, 0)
				r := newRaw(t, p[1])
				r.send(7, Message{Dest: 5, Session: 1, Cmd: CmdDownloadExpedited, Index: idxU8, Data: []byte{0x5A}})
				<-entered
				r.send(7, m)
				synctest.Wait()
				if n := s.Stats().AbortsSent; n != 1 {
					t.Errorf("%d aborts sent, want 1", n)
				}
				close(hold)
				synctest.Wait()
				if v, _ := d.GetUint(idxU8, 0); v != before || s.Stats().Downloads != 0 {
					t.Errorf("value 0x%X written after the server aborted the transfer", v)
				}
			})
		})
	}
}

// TestDisableEndsSessions: a transfer open when the server is disabled has
// ended, also when no message arrived before it was enabled again.
func TestDisableEndsSessions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := fdPorts(t, 2)
		s, d := startServer(t, p[0], 5, WithTimeout(time.Second))
		before, _ := d.GetUint(idxU8, 0)
		r := newRaw(t, p[1])
		r.send(7, Message{Dest: 5, Session: 1, Cmd: CmdDownloadInit, Index: idxU8, Size: 1})
		synctest.Wait()
		if n := s.Sessions(); n != 1 {
			t.Fatalf("%d sessions, want 1", n)
		}
		s.SetEnabled(false)
		if n := s.Sessions(); n != 0 {
			t.Errorf("%d sessions after SetEnabled(false)", n)
		}
		s.SetEnabled(true)
		r.send(7, Message{Dest: 5, Session: 1, Cmd: CmdDownloadLast, Data: []byte{0x5A}})
		synctest.Wait()
		if v, _ := d.GetUint(idxU8, 0); v != before || s.Stats().Downloads != 0 || s.Stats().AbortsSent != 1 {
			t.Errorf("value 0x%X, stats %+v: want no write and an abort", v, s.Stats())
		}
	})
}

// TestDisabledRequestWritesNothing: a request taken before the server was
// disabled starts no access after it, with a hook or without.
func TestDisabledRequestWritesNothing(t *testing.T) {
	for _, hook := range []bool{false, true} {
		p := fdPorts(t, 2)
		s, d := startServer(t, p[0], 5)
		_ = s.Close() // the test is the service goroutine
		if hook {
			d.OnWrite(idxU8, 0, func(*od.Variable, []byte) error { t.Error("hook called"); return nil })
		}
		k := sessKey{7, 1}
		before, _ := d.GetUint(idxU8, 0)
		s.curGen = s.generation()
		s.cur = transfer{id: 1, op: OpDownload, index: idxU8}
		s.SetEnabled(false)
		s.SetEnabled(true)
		if rs := s.initiate(k, Message{Dest: 5, Session: 1, Cmd: CmdDownloadExpedited, Index: idxU8, Data: []byte{0x5A}}); rs != nil {
			t.Errorf("hook %v: answered %v", hook, rs)
		}
		if v, _ := d.GetUint(idxU8, 0); v != before || s.jobs.Load() != 0 {
			t.Errorf("hook %v: value 0x%X, %d places held", hook, v, s.jobs.Load())
		}
		s.open(k, &session{gen: 0})
		if n := s.Sessions(); n != 0 {
			t.Errorf("hook %v: %d sessions of a request taken before", hook, n)
		}
	}
}

// TestPollingKeepsRefusals (OBS-R03): the events of ordinary uploads
// displace no refusal and are counted apart.
func TestPollingKeepsRefusals(t *testing.T) {
	hold := make(chan struct{})
	got := make(chan Event, 4*eventQueue)
	s, _, c := authPair(t, WithAuthorizer(func(_ context.Context, r Request) error {
		if r.Op == OpDownload {
			return AbortReadOnly
		}
		return nil
	}), WithEvents(func(ev Event) { <-hold; got <- ev }))
	ctx := tctx(t)
	if err := c.Download(ctx, 3, idxU8, 0, []byte{1}); err == nil {
		t.Fatal("a refused download succeeded")
	}
	for range eventQueue + 50 {
		if _, err := c.Upload(ctx, 3, idxU8, 0); err != nil {
			t.Fatal(err)
		}
	}
	if st := s.Stats(); st.EventsDropped != 0 || st.UploadEventsDropped == 0 {
		t.Errorf("events dropped %d, of uploads %d", st.EventsDropped, st.UploadEventsDropped)
	}
	close(hold)
	first, second := <-got, <-got
	if first.Kind != EventDecided || first.Code != AbortReadOnly || second.Kind != EventAbortSent {
		t.Errorf("first events %+v, %+v, want the refusal", first, second)
	}
}
