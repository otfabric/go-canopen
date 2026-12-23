// SPDX-License-Identifier: MIT

package usdo

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/internal/callback"
	"github.com/otfabric/go-canopen/internal/deliver"
	"github.com/otfabric/go-canopen/internal/lifecycle"
	"github.com/otfabric/go-canopen/internal/odcode"
	"github.com/otfabric/go-canopen/nmt"
	"github.com/otfabric/go-canopen/od"
)

// ServerStats counts what a [Server] did.
type ServerStats struct {
	Requests        uint64 `json:"requests"`        // messages addressed to the server while enabled
	Uploads         uint64 `json:"uploads"`         // uploads completed
	Downloads       uint64 `json:"downloads"`       // downloads completed
	Segmented       uint64 `json:"segmented"`       // segmented transfers completed (also counted above)
	Bulk            uint64 `json:"bulk"`            // bulk transfers completed (also counted in Downloads)
	BytesUploaded   uint64 `json:"bytesUploaded"`   // data bytes of completed uploads
	BytesDownloaded uint64 `json:"bytesDownloaded"` // data bytes of completed downloads
	AbortsSent      uint64 `json:"abortsSent"`      // aborts sent (refusals, protocol errors, timeouts)
	AbortsReceived  uint64 `json:"abortsReceived"`  // transfers the client aborted
	Timeouts        uint64 `json:"timeouts"`        // transfers aborted for inactivity
	Restarts        uint64 `json:"restarts"`        // sessions replaced by a new request with the same session-ID
	Busy            uint64 `json:"busy"`            // transfers refused: too many sessions
	Duplicates      uint64 `json:"duplicates"`      // repeated segments or segment requests answered again or ignored
	Remote          uint64 `json:"remote"`          // remote (routed) requests ignored: not supported
	Ignored         uint64 `json:"ignored"`         // messages ignored: malformed, from no valid node, while disabled
	SendErrors      uint64 `json:"sendErrors"`      // responses the bus failed to send
	// Abandoned counts the calls of the application's code the server
	// stopped waiting for and left running: decisions past their deadline,
	// and decisions, dictionary accesses (hooks) and event handlers
	// overtaken by Close, by the end of their transfer (a client's abort,
	// a new request of the session) or by the server being disabled.
	Abandoned uint64 `json:"abandoned"`
	// EventsDropped counts the events of [WithEvents] dropped because the
	// handler's queue was full, or discarded by Close.
	EventsDropped uint64 `json:"eventsDropped"`
	// UploadEventsDropped counts, apart from EventsDropped, the events of
	// ordinary uploads (allowed by the Authorizer, completed) dropped or
	// discarded: they wait in 256 places of their own ([WithEvents]).
	UploadEventsDropped uint64 `json:"uploadEventsDropped"`
}

type serverStats struct {
	requests, uploads, downloads, segmented, bulk, bytesUp, bytesDown        atomic.Uint64
	abortsSent, abortsReceived, timeouts, restarts, busy, dups, remote, ignr atomic.Uint64
	sendErrors, abandoned                                                    atomic.Uint64
}

// job is the decision and dictionary access of a transfer that runs the
// application's code (the Authorizer, a hook), done on a goroutine of its
// own so that the server goes on with the other clients: its result
// (pre) is taken up by replay on the server's goroutine.
type job struct {
	k   sessKey
	x   transfer
	gen uint64 // the server's generation the request was taken in
	pre *prepared
	// fate revokes the job when its transfer ends before it does; it is
	// also what identifies the job in inflight.
	fate   *callback.Fate
	slot   *slot
	fail   *callback.Failure
	replay func() []reply
}

// running is the job in progress of a session.
type running struct {
	fate *callback.Fate
	x    transfer
}

// slot is a job's place among the WithMaxSessions jobs. It is held by the
// job and by a decision of the application the job abandoned, and free
// again when both let go: code that does not return keeps its place.
type slot struct {
	held atomic.Int32
	jobs *atomic.Int64
}

func (s *Server) newSlot() *slot {
	s.jobs.Add(1)
	sl := &slot{jobs: &s.jobs}
	sl.held.Store(1)
	return sl
}

func (sl *slot) hold() { sl.held.Add(1) }

func (sl *slot) release() {
	if sl.held.Add(-1) == 0 {
		sl.jobs.Add(-1)
	}
}

// prepared is the result of a job: while replay runs, decide, dictRead,
// dictWrite and checkDownload answer from it instead of deciding and
// accessing again.
type prepared struct {
	code      AbortCode
	data      []byte
	err       error // an AbortCode or canopen.AbortCode: inspected where the access ran
	abandoned bool  // the decision was abandoned
}

// sessKey identifies a transfer: the client and its session-ID.
type sessKey struct {
	client canopen.NodeID
	id     uint8
}

// session kinds.
const (
	kindDownload = iota + 1 // segmented download
	kindBulk                // bulk download
	kindUpload              // segmented upload
)

type session struct {
	id       uint64 // the transfer's Request.ID
	gen      uint64 // the server's generation it was opened in
	kind     int
	index    uint16
	sub      uint8
	size     int
	buf      []byte // download data, or upload data
	seq      int    // segments accepted (download) or sent (upload)
	dest     Address
	deadline time.Time
}

// Server is a USDO server (CiA 1301): it serves an object dictionary to
// every USDO client of the network, several transfers at once, each
// identified by the client's node-ID and the session-ID. It receives on
// 601h..67Fh (client to server, CAN-ID 600h + client node-ID) the
// messages addressed to its node-ID, to broadcast (00h) and to its groups
// ([WithGroups]), and answers on 580h + its node-ID with the client's
// node-ID as destination.
//
// Remote accesses go through [od.Dictionary.Read] and
// [od.Dictionary.Write], so access rights, limits and hooks apply; a
// refusal reaches the client as the USDO abort code of the dictionary's
// SDO abort code ([FromSDO]). Downloads of more than [MaxExpedited] bytes
// are buffered and written once, when complete.
//
// A transfer whose access runs the application's code (a hook of the
// object, the Authorizer) runs that access on a goroutine of its own, so
// that the server goes on answering the other clients and sessions; at
// most [WithMaxSessions] such accesses run at once, those the server
// stopped waiting for included, and one more is refused with [AbortBusy].
// An access whose transfer ends first (the client aborts it or starts a
// new one with the session, the server aborts the session for another
// message of it, or is disabled) writes nothing any
// more; what a hook did before cannot be undone. An access without application code runs on
// the server's goroutine. A hook may call the server's methods and
// [Server.Close] (see there). A hook that does not return normally is
// logged with its stack ("callback did not return normally"), the
// transfer is aborted, and the server goes on. The dictionary's
// watchers run on its own goroutine (od.Watcher).
type Server struct {
	bus canopen.Bus
	d   *od.Dictionary
	cfg config
	lc  lifecycle.Service

	enabled atomic.Bool
	node    atomic.Uint32

	enMu      sync.Mutex // orders SetEnabled and a stop command (WithStopFence)
	enabledAt time.Time  // the last SetEnabled(true), under enMu

	st serverStats

	// sessions are only used by the service goroutine (or a test calling
	// handle).
	sessions map[sessKey]*session
	now      func() time.Time
	// cur is the transfer the message being handled belongs to (for the
	// events of its aborts); only the service goroutine uses it.
	cur transfer
	// curGen is the generation that message was taken in; only the service
	// goroutine uses it.
	curGen uint64

	// The accesses running on goroutines of their own (job): the latest
	// one of each session (inflight, under jobMu, which SetEnabled takes
	// too), how many run (slot), and their results.
	jobMu    sync.Mutex
	gen      uint64 // under jobMu: counts the times the server was disabled; an older transfer has ended
	active   int    // under jobMu: sessions of gen
	inflight map[sessKey]running
	pre      *prepared // the result replay takes up (finish)
	jobs     atomic.Int64
	jobsWG   sync.WaitGroup // the job goroutines until their access returned or was abandoned
	results  chan job
	evq      *deliver.Queue[Event]
}

// transfer identifies a transfer for its events.
type transfer struct {
	id    uint64
	op    Operation
	index uint16
	sub   uint8
}

// of returns the transfer of a session.
func (ss *session) of() transfer {
	t := transfer{id: ss.id, op: OpDownload, index: ss.index, sub: ss.sub}
	if ss.kind == kindUpload {
		t.op = OpUpload
	}
	return t
}

// NewServer returns a USDO server for d. It does not receive until
// [Server.Start]. Options: [WithLogger], [WithTimeout], [WithBRS],
// [WithNodeID], [WithGroups], [WithMaxSessions], [WithMaxSize],
// [WithProcessingTime], [WithTProcUnit], [WithAuthorizer], [WithEvents],
// [WithStopFence].
func NewServer(bus canopen.Bus, d *od.Dictionary, opts ...Option) (*Server, error) {
	if bus == nil || d == nil {
		return nil, errors.New("usdo: NewServer needs a bus and a dictionary")
	}
	cfg := newConfig(opts)
	if err := cfg.check(); err != nil {
		return nil, err
	}
	s := &Server{bus: bus, d: d, cfg: cfg, sessions: map[sessKey]*session{}, now: time.Now,
		inflight: map[sessKey]running{}, results: make(chan job, cfg.sessions)}
	if h := cfg.events; h != nil {
		s.evq = deliver.NewLanes("usdo event handler", eventQueue, eventQueue, cfg.log, func(ev Event, lost uint64) {
			ev.LostBefore = lost
			h(ev)
		})
	}
	s.enabled.Store(true)
	return s, nil
}

// NodeID returns the server's node-ID (0 before Start without
// [WithNodeID]).
func (s *Server) NodeID() canopen.NodeID {
	if id := canopen.NodeID(s.node.Load() & 0xFF); id != 0 {
		return id
	}
	return s.cfg.node
}

// SetNodeID changes the node-ID (after an NMT reset with a new node-ID);
// running transfers continue.
func (s *Server) SetNodeID(id canopen.NodeID) error {
	if err := id.Check(); err != nil {
		return err
	}
	s.node.Store(uint32(id))
	return nil
}

// SetEnabled enables or disables the server (the node disables it while
// NMT stopped). A disabled server ignores requests and drops its
// transfers: once SetEnabled(false) returned, none of them writes the
// dictionary, also one whose decision or hook still runs, and also when
// the server is enabled again (its next message is refused with
// [AbortSession]). None is answered either, except that an answer already
// being sent can still go out. With [WithStopFence], a stop command received before
// SetEnabled(true) does not disable the server again, however late the
// server gets to it.
func (s *Server) SetEnabled(on bool) {
	s.enMu.Lock()
	defer s.enMu.Unlock()
	if on {
		s.enabledAt = time.Now()
	}
	s.enabled.Store(on)
	if !on {
		s.revokeAll()
	}
}

// revoke ends the job in progress of session k, if any: its decision and
// access are abandoned, it writes nothing from then on, and its result is
// dropped. It returns the job's transfer and whether there was one.
func (s *Server) revoke(k sessKey) (transfer, bool) {
	s.jobMu.Lock()
	r, ok := s.inflight[k]
	delete(s.inflight, k)
	s.jobMu.Unlock()
	if ok {
		r.fate.Revoke()
	}
	return r.x, ok
}

// revokeAll starts a new generation: it ends every job in progress, and
// every session and request of the generation before.
func (s *Server) revokeAll() {
	s.jobMu.Lock()
	s.gen++
	s.active = 0
	fs := make([]*callback.Fate, 0, len(s.inflight))
	for _, r := range s.inflight {
		fs = append(fs, r.fate)
	}
	clear(s.inflight)
	s.jobMu.Unlock()
	for _, f := range fs {
		f.Revoke()
	}
}

// generation returns the current generation.
func (s *Server) generation() uint64 {
	s.jobMu.Lock()
	defer s.jobMu.Unlock()
	return s.gen
}

// track makes fate the job in progress of session k, unless the server was
// disabled since the message being handled was taken.
func (s *Server) track(k sessKey, fate *callback.Fate) bool {
	s.jobMu.Lock()
	defer s.jobMu.Unlock()
	if s.gen != s.curGen {
		return false
	}
	s.inflight[k] = running{fate, s.cur}
	return true
}

// untrack ends track and reports whether the job was still in progress.
func (s *Server) untrack(k sessKey, fate *callback.Fate) bool {
	s.jobMu.Lock()
	defer s.jobMu.Unlock()
	if s.inflight[k].fate != fate {
		return false
	}
	delete(s.inflight, k)
	return true
}

// dropStale drops the sessions opened before the server was last disabled.
func (s *Server) dropStale(gen uint64) {
	for k, ss := range s.sessions {
		if ss.gen != gen {
			s.drop(k)
		}
	}
}

// stopped disables the server for a stop command received at (its
// receive timestamp), unless the server was enabled after it: the
// command is stale, the state that enabled it followed the command. A
// command with the time of the last SetEnabled(true) (a clock that
// ticks coarsely) cannot be ordered and leaves the server to the state
// change: a stale command must not disable a server enabled after it.
func (s *Server) stopped(at time.Time) bool {
	s.enMu.Lock()
	defer s.enMu.Unlock()
	if !at.After(s.enabledAt) {
		return false
	}
	s.enabled.Store(false)
	s.revokeAll()
	return true
}

// Enabled reports whether the server answers requests.
func (s *Server) Enabled() bool { return s.enabled.Load() }

// Sessions returns the number of transfers in progress.
func (s *Server) Sessions() int {
	s.jobMu.Lock()
	defer s.jobMu.Unlock()
	return s.active
}

// Start resolves the node-ID ([WithNodeID] or the dictionary's),
// subscribes to the client requests and starts serving. Once it returns
// no request is missed.
func (s *Server) Start() error {
	return s.lc.Start(func(context.Context) (func(context.Context), error) {
		id := s.NodeID()
		if id == 0 {
			id = s.d.NodeID()
		}
		if err := s.SetNodeID(id); err != nil {
			return nil, fmt.Errorf("usdo: server: %w", err)
		}
		filters := filter(canopen.FuncSDORx)
		if s.cfg.stopFence {
			filters.Filters = append(filters.Filters, canbus.ExactStandard(canopen.FuncNMT))
		}
		sub, err := s.bus.Subscribe(canbus.WithFilters(filters), canbus.WithOverflow(canbus.DropNewest))
		if err != nil {
			return nil, fmt.Errorf("usdo: subscribe: %w", err)
		}
		return func(ctx context.Context) { s.run(ctx, sub) }, nil
	})
}

// Close stops the server and waits for its goroutine. It is safe to call
// more than once and from several goroutines, and from a hook. A
// dictionary access or decision of the application still running is
// abandoned (it goes on on its own goroutine, the dictionary refuses its
// writes) and counted (ServerStats.Abandoned). Close waits at most one
// second for the queued events of [WithEvents].
func (s *Server) Close() error {
	s.lc.Close()
	s.jobsWG.Wait() // each returns at once: its context ended
	if s.evq != nil {
		s.evq.Close(0)
	}
	return nil
}

// eventQueue is how many events wait at most for the handler of
// WithEvents.
const eventQueue = 256

// runsApp reports whether a transfer of an object runs the application's
// code: the Authorizer, or a hook (a read hook for an upload, a write hook
// for a download) of the object.
func (s *Server) runsApp(index uint16, sub uint8, write bool) bool {
	return s.cfg.authorize != nil || odcode.Runs(s.d, index, sub, write)
}

// offload runs the decision and the dictionary access of a transfer of
// session k on a goroutine of its own when they run the application's
// code, and replay on the server's goroutine with their result; it
// reports false when they run here instead: no application code, or
// replay itself. The end of the transfer meanwhile (an abort of the
// client, a new request of the session, the server disabled or closed)
// revokes the job: from then on it writes nothing, and its result is
// dropped. At most WithMaxSessions jobs run, counting those whose code
// was abandoned and still runs; one more is refused with AbortBusy.
func (s *Server) offload(k sessKey, refuse func(AbortCode) []reply, dest Address, xfer TransferType, index uint16, sub uint8, data []byte, replay func() []reply) ([]reply, bool) {
	write := s.cur.op == OpDownload
	if s.pre != nil || !s.runsApp(index, sub, write) {
		return nil, false
	}
	if s.jobs.Load() >= int64(s.cfg.sessions) {
		s.st.busy.Add(1)
		return refuse(AbortBusy), true
	}
	ctx, fate := callback.NewFate(s.lc.Context())
	if !s.track(k, fate) {
		fate.Release()
		return nil, true // disabled since the request was taken
	}
	j := job{k: k, x: s.cur, gen: s.curGen, pre: &prepared{}, replay: replay, fate: fate, slot: s.newSlot()}
	p, x := j.pre, s.cur
	s.jobsWG.Add(1)
	go func() {
		defer s.jobsWG.Done()
		defer fate.Release()
		fail, r := fate.Call(ctx, "dictionary hook", callback.Func(func() {
			if p.code, p.abandoned = s.decideFor(ctx, j.slot, x, k, dest, xfer, index, sub, data); p.code != 0 || fate.Revoked() {
				return
			}
			p.err = canopen.AbortGeneral // unless the access returns
			var err error
			if write {
				err = s.d.Write(index, sub, data)
			} else {
				p.data, err = s.d.Read(index, sub)
			}
			if p.err = err; err != nil {
				p.err = codeOf(err) // a hook's error is the application's: inspected here
			}
		}), j.slot.release)
		switch r {
		case callback.Refused: // revoked before it started
			j.slot.release()
			return
		case callback.Abandoned:
			s.st.abandoned.Add(1)
			return // the slot is released when the access returns
		case callback.Returned:
		}
		// Counted once: the access, or the decision it abandoned (p is
		// read only once the access returned).
		if p.abandoned {
			s.st.abandoned.Add(1)
		}
		j.fail = fail
		// Room for every job: one in results holds its slot until
		// finish, and at most WithMaxSessions slots are held.
		s.results <- j
	}()
	return nil, true
}

// finish takes up a job's result on the server's goroutine: the replies
// of its session, unless the job was revoked.
func (s *Server) finish(j job) []reply {
	j.slot.release()
	current := s.untrack(j.k, j.fate)
	j.fail.Report(s.cfg.log)
	if !current {
		return nil
	}
	s.cur, s.curGen, s.pre = j.x, j.gen, j.pre
	defer func() { s.pre = nil }()
	return j.replay()
}

// dictRead is a remote read by the server. The dictionary's read hooks
// are the application's code: one that does not return normally is
// logged, and the read fails with [canopen.AbortGeneral].
func (s *Server) dictRead(index uint16, sub uint8) (data []byte, err error) {
	if p := s.pre; p != nil {
		return p.data, p.err
	}
	err = canopen.AbortGeneral
	callback.Access(s.cfg.log, s.d, index, sub, false, func() { data, err = s.d.Read(index, sub) })
	return data, err
}

// dictWrite is a remote write by the server for session k: the result of
// its job, or, for an object without a hook, the write itself. ended
// reports that the server was disabled before it took effect: nothing was
// written, and nothing is answered.
func (s *Server) dictWrite(k sessKey, index uint16, sub uint8, data []byte) (ended bool, err error) {
	if p := s.pre; p != nil {
		return false, p.err
	}
	_, fate := callback.NewFate(context.Background())
	defer fate.Release()
	if !s.track(k, fate) {
		return true, nil
	}
	err = canopen.AbortGeneral
	fail, _ := fate.Inline("dictionary hook", callback.Func(func() { err = s.d.Write(index, sub, data) }))
	fail.Report(s.cfg.log)
	return !s.untrack(k, fate) && err != nil, err
}

// Stats returns a snapshot of the counters.
func (s *Server) Stats() ServerStats {
	st := &s.st
	out := ServerStats{
		Requests: st.requests.Load(), Uploads: st.uploads.Load(), Downloads: st.downloads.Load(),
		Segmented: st.segmented.Load(), Bulk: st.bulk.Load(), BytesUploaded: st.bytesUp.Load(),
		BytesDownloaded: st.bytesDown.Load(), AbortsSent: st.abortsSent.Load(), AbortsReceived: st.abortsReceived.Load(),
		Timeouts: st.timeouts.Load(), Restarts: st.restarts.Load(), Busy: st.busy.Load(), Duplicates: st.dups.Load(),
		Remote: st.remote.Load(), Ignored: st.ignr.Load(), SendErrors: st.sendErrors.Load(),
		Abandoned: st.abandoned.Load(),
	}
	if s.evq != nil {
		q := s.evq.Stats()
		out.EventsDropped = q.Dropped + q.Discarded
		out.UploadEventsDropped = q.LowLost
		out.Abandoned += q.Abandoned
	}
	return out
}

// reply is a response to send to a client.
type reply struct {
	to canopen.NodeID
	m  Message
	// x and done: the transfer the reply belongs to, and whether it
	// completes it (for the events).
	x    transfer
	done bool
}

func (s *Server) run(ctx context.Context, sub *canbus.Subscription) {
	defer func() { _ = sub.Close() }()
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	for {
		next := s.expire(ctx)
		wait := time.Hour
		if !next.IsZero() {
			wait = max(time.Until(next), 0)
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(wait)
		select {
		case <-ctx.Done():
			return
		case <-sub.Done():
			s.cfg.log.Error("usdo server: subscription ended", "error", sub.Err())
			return
		case <-timer.C:
		case <-sub.Ready():
			// One frame per wake-up: Ready has another while frames remain.
			if f, ok := sub.TryReceive(); ok {
				for _, r := range s.handle(&f) {
					s.send(ctx, r)
				}
			}
		case j := <-s.results:
			for _, r := range s.finish(j) {
				s.send(ctx, r)
			}
		}
	}
}

// expire aborts the transfers whose deadline passed and returns the next
// deadline (zero: none). The aborts are sent with the service's ctx, so
// Close does not wait for a blocked bus.
func (s *Server) expire(ctx context.Context) time.Time {
	s.dropStale(s.generation())
	now := s.now()
	var next time.Time
	for k, ss := range s.sessions {
		if !now.Before(ss.deadline) {
			s.st.timeouts.Add(1)
			s.cur = ss.of()
			s.drop(k)
			s.send(ctx, s.abort(k.client, k.id, ss.index, ss.sub, AbortTimeout))
			continue
		}
		if next.IsZero() || ss.deadline.Before(next) {
			next = ss.deadline
		}
	}
	return next
}

// send transmits a response.
func (s *Server) send(ctx context.Context, r reply) {
	f, err := Frame(r.m, s.NodeID(), true, s.cfg.brs)
	if err != nil {
		s.st.sendErrors.Add(1)
		return
	}
	sctx, cancel := sendCtx(ctx)
	defer cancel()
	err = s.bus.Send(sctx, &f)
	if err != nil {
		s.st.sendErrors.Add(1)
		s.cfg.log.Debug("usdo server send", "error", err)
	}
	if s.cfg.events == nil {
		return
	}
	switch {
	case r.m.Cmd == CmdAbort:
		s.emit(Event{Kind: EventAbortSent, ID: r.x.id, Op: r.x.op, Client: r.to, Session: r.m.Session, Index: r.m.Index, SubIndex: r.m.SubIndex, Code: r.m.Abort, Err: err})
	case r.done:
		s.emit(Event{Kind: EventCompleted, ID: r.x.id, Op: r.x.op, Client: r.to, Session: r.m.Session, Index: r.x.index, SubIndex: r.x.sub, Err: err})
	}
}

// addressed reports whether the server takes messages to a.
func (s *Server) addressed(a Address) bool {
	return a.IsBroadcast() || a == Address(s.NodeID()) || s.cfg.groups[a]
}

func (s *Server) abort(to canopen.NodeID, sid uint8, index uint16, sub uint8, code AbortCode) reply {
	s.st.abortsSent.Add(1)
	return reply{to: to, m: Message{Dest: Address(to), Cmd: CmdAbort, Session: sid, Index: index, SubIndex: sub, Abort: code}, x: s.cur}
}

// completes marks the reply of rs as the one that completes the current
// transfer.
func (s *Server) completes(rs []reply) []reply {
	for i := range rs {
		rs[i].x, rs[i].done = s.cur, true
	}
	return rs
}

// emit reports an event to the handler of WithEvents, through its queue.
func (s *Server) emit(ev Event) {
	switch {
	case s.evq == nil:
	case ev.ordinary():
		s.evq.PushLow(ev)
	default:
		s.evq.Push(ev)
	}
}

// decision returns the abort code of the job's refusal (0: allowed, or no
// Authorizer: offload runs every decision).
func (s *Server) decision() AbortCode {
	if p := s.pre; p != nil {
		return p.code
	}
	return 0
}

// decideFor asks the Authorizer about transfer x, on a job's goroutine; a
// decision it abandons keeps the job's slot until it returns. ctx is the
// job's.
func (s *Server) decideFor(ctx context.Context, sl *slot, x transfer, k sessKey, dest Address, xfer TransferType, index uint16, sub uint8, data []byte) (AbortCode, bool) {
	a := s.cfg.authorize
	if a == nil {
		return 0, false
	}
	v, err := s.d.Variable(index, sub)
	switch {
	case err != nil:
		return codeOf(err), false
	case x.op == OpUpload && !v.Access.Readable():
		return AbortWriteOnly, false
	case x.op == OpDownload:
		if err := od.Validate(v, data); err != nil {
			return codeOf(err), false
		}
	default:
		data = nil
	}
	req := Request{ID: x.id, Op: x.op, Transfer: xfer, Client: k.client, Session: k.id, Dest: dest, Index: index, SubIndex: sub, Data: data}
	ctx, cancel := context.WithTimeout(ctx, s.cfg.timeout)
	defer cancel()
	judged := new(AbortCode)
	sl.hold()
	verdict := callback.Decide(ctx, s.cfg.log, "usdo authorizer", func(ctx context.Context) error {
		err := a(ctx, req)
		if err != nil {
			*judged = refusal(err) // inspects the application's error
		}
		return err
	}, sl.release)
	abandoned := verdict.Result == callback.Abandoned
	if !abandoned {
		sl.release()
	}
	err = verdict.Err
	var code AbortCode
	switch {
	case verdict.App:
		code = *judged
	case err != nil:
		code = refusal(err)
	}
	s.emit(Event{Kind: EventDecided, ID: req.ID, Op: req.Op, Client: k.client, Session: k.id, Index: index, SubIndex: sub, Code: code, Err: err})
	return code, abandoned
}

func (s *Server) respond(to canopen.NodeID, m Message) []reply {
	m.Dest = Address(to)
	return []reply{{to: to, m: m}}
}

// drop ends a session.
func (s *Server) drop(k sessKey) {
	if ss, ok := s.sessions[k]; ok {
		delete(s.sessions, k)
		s.jobMu.Lock()
		if ss.gen == s.gen {
			s.active--
		}
		s.jobMu.Unlock()
	}
}

// end is a reply that ends whatever transfer session k has, with an abort:
// the open session, or the decision or access in progress, which writes
// nothing from then on.
func (s *Server) end(k sessKey, index uint16, sub uint8, code AbortCode) []reply {
	s.drop(k)
	if x, ok := s.revoke(k); ok {
		s.cur = x
	}
	return []reply{s.abort(k.client, k.id, index, sub, code)}
}

// open starts a session, replacing one with the same key.
func (s *Server) open(k sessKey, ss *session) {
	s.drop(k)
	ss.deadline, ss.gen = s.now().Add(s.cfg.timeout), s.curGen
	s.sessions[k] = ss
	s.jobMu.Lock()
	if ss.gen == s.gen {
		s.active++
	}
	s.jobMu.Unlock()
}

// handle processes one received frame and returns the responses.
func (s *Server) handle(f *canbus.Frame) []reply {
	if s.cfg.stopFence && f.ID == canopen.FuncNMT && f.Flags&canbus.FlagExtended == 0 {
		// A frame without a receive timestamp cannot be ordered against
		// SetEnabled: the state change disables the server.
		if s.stopCommand(f) && !f.Timestamp.IsZero() && s.stopped(f.Timestamp) {
			s.dropStale(s.generation())
		}
		return nil
	}
	client, ok := sender(f, canopen.FuncSDORx)
	if !ok {
		s.st.ignr.Add(1)
		return nil
	}
	m, err := Decode(f.Payload())
	if err != nil && len(f.Payload()) < 3 {
		s.st.ignr.Add(1)
		return nil
	}
	if !s.addressed(m.Dest) {
		return nil
	}
	if m.Cmd.Remote() {
		s.st.remote.Add(1)
		return nil
	}
	// Read before enabled: a request taken belongs to the generation the
	// server was enabled in.
	s.curGen = s.generation()
	s.dropStale(s.curGen)
	if !s.enabled.Load() {
		s.st.ignr.Add(1)
		return nil
	}
	s.st.requests.Add(1)
	k := sessKey{client, m.Session}
	s.cur = transfer{}
	if ss := s.sessions[k]; ss != nil {
		s.cur = ss.of()
	}
	if err != nil {
		ss := s.sessions[k]
		code := AbortDLC
		if errors.Is(err, ErrCommand) {
			code = AbortCommand
		}
		if ss != nil {
			return s.end(k, ss.index, ss.sub, code)
		}
		return s.end(k, m.Index, m.SubIndex, code)
	}
	switch m.Cmd {
	case CmdDownloadExpedited, CmdUpload, CmdDownloadInit, CmdBulkInit:
		if _, ok := s.sessions[k]; ok {
			s.st.restarts.Add(1)
			s.drop(k)
		} else if _, ok := s.revoke(k); ok {
			s.st.restarts.Add(1)
		}
		s.cur = transfer{id: transferIDs.Add(1), op: OpDownload, index: m.Index, sub: m.SubIndex}
		if m.Cmd == CmdUpload {
			s.cur.op = OpUpload
		}
		return s.initiate(k, m)
	case CmdDownloadSegment, CmdBulkSegment, CmdDownloadLast, CmdBulkLast:
		return s.segment(k, m)
	case CmdUploadSegment:
		return s.uploadSegment(k, m)
	case CmdAbort:
		x, ok := s.revoke(k)
		if ok {
			s.cur = x
		} else {
			_, ok = s.sessions[k]
		}
		if ok {
			s.st.abortsReceived.Add(1)
			s.drop(k)
			s.emit(Event{Kind: EventAbortReceived, ID: s.cur.id, Op: s.cur.op, Client: client, Session: m.Session, Index: m.Index, SubIndex: m.SubIndex, Code: m.Abort})
		}
		return nil
	default: // a response command sent to a server
		return s.end(k, m.Index, m.SubIndex, AbortCommand)
	}
}

// initiate starts a transfer: expedited ones complete at once.
func (s *Server) initiate(k sessKey, m Message) []reply {
	refuse := func(code AbortCode) []reply { return []reply{s.abort(k.client, m.Session, m.Index, m.SubIndex, code)} }
	obj := Message{Session: m.Session, Index: m.Index, SubIndex: m.SubIndex}
	switch m.Cmd {
	case CmdUpload:
		if r, ok := s.offload(k, refuse, m.Dest, TransferExpedited, m.Index, m.SubIndex, nil, func() []reply { return s.initiate(k, m) }); ok {
			return r
		}
		if code := s.decision(); code != 0 {
			return refuse(code)
		}
		data, err := s.dictRead(m.Index, m.SubIndex)
		if err != nil {
			return refuse(codeOf(err))
		}
		obj.DataType = s.dataType(m.Index, m.SubIndex)
		if len(data) <= MaxExpedited {
			obj.Cmd, obj.Data = CmdUploadExpedited, data
			s.st.uploads.Add(1)
			s.st.bytesUp.Add(uint64(len(data)))
			return s.completes(s.respond(k.client, obj))
		}
		if len(s.sessions) >= s.cfg.sessions {
			s.st.busy.Add(1)
			return refuse(AbortBusy)
		}
		size, ok := sizeField(len(data))
		if !ok {
			return refuse(AbortOutOfMemory)
		}
		s.open(k, &session{id: s.cur.id, kind: kindUpload, index: m.Index, sub: m.SubIndex, size: len(data), buf: data})
		obj.Cmd, obj.Size = CmdUploadInit, size
		return s.respond(k.client, obj)
	case CmdDownloadExpedited:
		if code := s.checkDownload(k, m, len(m.Data)); code != 0 {
			return refuse(code)
		}
		if r, ok := s.offload(k, refuse, m.Dest, TransferExpedited, m.Index, m.SubIndex, m.Data, func() []reply { return s.initiate(k, m) }); ok {
			return r
		}
		if code := s.decision(); code != 0 {
			return refuse(code)
		}
		if ended, err := s.dictWrite(k, m.Index, m.SubIndex, m.Data); ended {
			return nil
		} else if err != nil {
			return refuse(codeOf(err))
		}
		s.st.downloads.Add(1)
		s.st.bytesDown.Add(uint64(len(m.Data)))
		obj.Cmd = CmdDownloadExpeditedOK
		return s.completes(s.respond(k.client, obj))
	default: // segmented or bulk download
	}
	if s.cfg.maxSize > 0 && int64(m.Size) > int64(s.cfg.maxSize) {
		return refuse(AbortOutOfMemory)
	}
	size, ok := sizeInt(m.Size)
	if !ok {
		return refuse(AbortOutOfMemory)
	}
	if code := s.checkDownload(k, m, size); code != 0 {
		return refuse(code)
	}
	if len(s.sessions) >= s.cfg.sessions {
		s.st.busy.Add(1)
		return refuse(AbortBusy)
	}
	ss := &session{id: s.cur.id, kind: kindDownload, dest: m.Dest, index: m.Index, sub: m.SubIndex, size: size, buf: make([]byte, 0, min(size, 1<<16))}
	obj.Cmd = CmdDownloadInitOK
	if m.Cmd == CmdBulkInit {
		ss.kind, obj.Cmd = kindBulk, CmdBulkInitOK
		obj.TProc = uint16(max(min(s.cfg.tproc/s.cfg.tunit, 0xFFFF), 0))
	}
	s.open(k, ss)
	return s.respond(k.client, obj)
}

// dataType returns the data type byte of an object (0 when unknown or
// above FFh).
func (s *Server) dataType(index uint16, sub uint8) uint8 {
	v, err := s.d.Variable(index, sub)
	if err != nil || v.DataType > 0xFF {
		return 0
	}
	return uint8(v.DataType)
}

// checkDownload checks a download request before data is accepted: the
// object exists and is writable, the data type matches, and no other
// transfer writes it.
func (s *Server) checkDownload(k sessKey, m Message, size int) AbortCode {
	if s.pre != nil {
		return 0 // checked when the request arrived
	}
	v, err := s.d.Variable(m.Index, m.SubIndex)
	if err != nil {
		return codeOf(err)
	}
	if !v.Access.Writable() {
		return AbortReadOnly
	}
	if m.DataType != 0 && (v.DataType > 0xFF || uint8(v.DataType) != m.DataType) {
		return AbortLength
	}
	if n := v.DataType.Size(); n > 0 && size != n {
		switch {
		case size > n:
			return AbortLengthHigh
		default:
			return AbortLengthLow
		}
	}
	for ok, o := range s.sessions {
		if ok != k && o.kind != kindUpload && o.index == m.Index && o.sub == m.SubIndex {
			return AbortParallel
		}
	}
	return 0
}

// segment handles a download segment.
func (s *Server) segment(k sessKey, m Message) []reply {
	ss := s.sessions[k]
	bulk := m.Cmd == CmdBulkSegment || m.Cmd == CmdBulkLast
	if ss == nil || ss.kind == kindUpload || (ss.kind == kindBulk) != bulk {
		return s.end(k, 0, 0, AbortSession)
	}
	fail := func(code AbortCode) []reply { return s.end(k, ss.index, ss.sub, code) }
	ss.deadline = s.now().Add(s.cfg.timeout)
	last := m.Cmd == CmdDownloadLast || m.Cmd == CmdBulkLast
	if !last {
		switch {
		case m.Counter == counter(ss.seq+1):
		case ss.seq > 0 && m.Counter == counter(ss.seq):
			// a repeated segment: confirm it again (segmented) or ignore it
			s.st.dups.Add(1)
			if bulk {
				return nil
			}
			return s.respond(k.client, Message{Cmd: CmdDownloadSegmentOK, Session: m.Session, Counter: m.Counter})
		default:
			return fail(AbortCounter)
		}
		ss.seq++
	}
	if len(ss.buf)+len(m.Data) > ss.size {
		return fail(AbortSize)
	}
	ss.buf = append(ss.buf, m.Data...)
	if !last {
		if bulk {
			return nil
		}
		return s.respond(k.client, Message{Cmd: CmdDownloadSegmentOK, Session: m.Session, Counter: m.Counter})
	}
	if len(ss.buf) != ss.size {
		return fail(AbortSize)
	}
	s.drop(k)
	xfer := TransferSegmented
	if bulk {
		xfer = TransferBulk
	}
	refuse := func(code AbortCode) []reply { return []reply{s.abort(k.client, m.Session, ss.index, ss.sub, code)} }
	if r, ok := s.offload(k, refuse, ss.dest, xfer, ss.index, ss.sub, ss.buf, func() []reply { return s.written(k, m, ss, xfer, bulk) }); ok {
		return r
	}
	return s.written(k, m, ss, xfer, bulk)
}

// written completes a segmented or bulk download whose data is complete:
// the decision, the write and the confirmation.
func (s *Server) written(k sessKey, m Message, ss *session, xfer TransferType, bulk bool) []reply {
	if code := s.decision(); code != 0 {
		return []reply{s.abort(k.client, m.Session, ss.index, ss.sub, code)}
	}
	if ended, err := s.dictWrite(k, ss.index, ss.sub, ss.buf); ended {
		return nil
	} else if err != nil {
		return []reply{s.abort(k.client, m.Session, ss.index, ss.sub, codeOf(err))}
	}
	s.st.downloads.Add(1)
	s.st.bytesDown.Add(uint64(len(ss.buf)))
	if bulk {
		s.st.bulk.Add(1)
		return s.completes(s.respond(k.client, Message{Cmd: CmdBulkLastOK, Session: m.Session}))
	}
	s.st.segmented.Add(1)
	return s.completes(s.respond(k.client, Message{Cmd: CmdDownloadLastOK, Session: m.Session}))
}

// counter returns the counter byte of segment n (1-based): n modulo 256.
func counter(n int) uint8 { return uint8(n & 0xFF) }

// uploadSegment answers a request for an upload segment: the next one, or
// the last one sent again when the request repeats.
func (s *Server) uploadSegment(k sessKey, m Message) []reply {
	ss := s.sessions[k]
	if ss == nil || ss.kind != kindUpload {
		return s.end(k, 0, 0, AbortSession)
	}
	n := ss.seq + 1
	switch {
	case m.Counter == counter(n):
		ss.seq = n
	case ss.seq > 0 && m.Counter == counter(ss.seq):
		s.st.dups.Add(1)
		n = ss.seq
	default:
		return s.end(k, ss.index, ss.sub, AbortCounter)
	}
	ss.deadline = s.now().Add(s.cfg.timeout)
	off := (n - 1) * SegmentSize
	end := min(off+SegmentSize, ss.size)
	out := Message{Session: m.Session, Data: ss.buf[off:end], Cmd: CmdUploadSegmentData, Counter: m.Counter}
	if end == ss.size {
		out.Cmd, out.Counter = CmdUploadLast, 0
		s.drop(k)
		s.st.uploads.Add(1)
		s.st.segmented.Add(1)
		s.st.bytesUp.Add(u64(ss.size))
		return s.completes(s.respond(k.client, out))
	}
	return s.respond(k.client, out)
}

// stopCommand reports whether an NMT frame is a stop command for the
// server's node-ID or all nodes (WithStopFence). It accepts exactly the
// frames the NMT slave of a CANopen FD node executes
// (nmt.ParseCommandFD): a frame the slave ignores must not disable the
// server, as no state change would follow to enable it again.
func (s *Server) stopCommand(f *canbus.Frame) bool {
	cmd, node, err := nmt.ParseCommandFD(f)
	return err == nil && cmd == canopen.NMTStop && (node == 0 || node == s.NodeID())
}
