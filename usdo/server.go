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
	// Abandoned counts the dictionary accesses (hooks, watchers) and
	// decisions Close did not wait for.
	Abandoned uint64 `json:"abandoned"`
	// EventsDropped counts the events of [WithEvents] dropped because the
	// handler's queue was full, or discarded by Close.
	EventsDropped uint64 `json:"eventsDropped"`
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
	k      sessKey
	gen    uint64
	x      transfer
	pre    *prepared
	fail   *callback.Failure
	replay func() []reply
}

// prepared is the result of a job: while replay runs, decide, dictRead,
// dictWrite and checkDownload answer from it instead of deciding and
// accessing again.
type prepared struct {
	code      AbortCode
	data      []byte
	err       error
	abandoned bool // the decision was abandoned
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
// most [WithMaxSessions] such accesses run at once, and one more is
// refused with [AbortBusy]. An access without application code runs on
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

	active atomic.Int64
	st     serverStats

	// sessions are only used by the service goroutine (or a test calling
	// handle).
	sessions map[sessKey]*session
	now      func() time.Time
	// cur is the transfer the message being handled belongs to (for the
	// events of its aborts); only the service goroutine uses it.
	cur transfer

	// The accesses running on goroutines of their own (job): the latest
	// one of each session (inflight, by generation), how many run, and
	// their results. Only the service goroutine uses inflight and jobs.
	inflight map[sessKey]uint64
	pre      *prepared // the result replay takes up (finish)
	gen      uint64
	jobs     int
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
		inflight: map[sessKey]uint64{}, results: make(chan job, cfg.sessions)}
	if h := cfg.events; h != nil {
		s.evq = deliver.New("usdo event handler", eventQueue, cfg.log, func(ev Event, lost uint64) {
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
// transfers. With [WithStopFence], a stop command received before
// SetEnabled(true) does not disable the server again, however late the
// server gets to it.
func (s *Server) SetEnabled(on bool) {
	s.enMu.Lock()
	defer s.enMu.Unlock()
	if on {
		s.enabledAt = time.Now()
	}
	s.enabled.Store(on)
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
	return true
}

// Enabled reports whether the server answers requests.
func (s *Server) Enabled() bool { return s.enabled.Load() }

// Sessions returns the number of transfers in progress.
func (s *Server) Sessions() int { return int(s.active.Load()) }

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
// session k on a goroutine of its own (bounded by the server's context:
// Close abandons it) when they run the application's code, and replay on
// the server's goroutine with their result; it reports false when they
// run here instead: no application code, or replay itself. A new request
// of the session meanwhile replaces the job: its result is dropped. At
// most WithMaxSessions jobs run; one more is refused with AbortBusy.
func (s *Server) offload(k sessKey, refuse func(AbortCode) []reply, dest Address, xfer TransferType, index uint16, sub uint8, data []byte, replay func() []reply) ([]reply, bool) {
	write := s.cur.op == OpDownload
	if s.pre != nil || !s.runsApp(index, sub, write) {
		return nil, false
	}
	if s.jobs >= s.cfg.sessions {
		s.st.busy.Add(1)
		return refuse(AbortBusy), true
	}
	s.jobs++
	s.gen++
	j := job{k: k, gen: s.gen, x: s.cur, pre: &prepared{}, replay: replay}
	s.inflight[k] = j.gen
	ctx, p, x := s.lc.Context(), j.pre, s.cur
	s.jobsWG.Add(1)
	go func() {
		defer s.jobsWG.Done()
		fail, r := callback.CallCtx(ctx, 0, "dictionary hook", callback.Func(func() {
			if p.code, p.abandoned = s.decideFor(x, k, dest, xfer, index, sub, data); p.code != 0 {
				return
			}
			p.err = canopen.AbortGeneral // unless the access returns
			if write {
				p.err = s.d.Write(index, sub, data)
			} else {
				p.data, p.err = s.d.Read(index, sub)
			}
		}), nil)
		// Counted once: the access, or the decision it abandoned (p is
		// read only once the access returned).
		if r == callback.Abandoned || p.abandoned {
			s.st.abandoned.Add(1)
		}
		if r == callback.Abandoned {
			return
		}
		j.fail = fail
		s.results <- j // room for every job: never blocks
	}()
	return nil, true
}

// finish takes up a job's result on the server's goroutine: the replies
// of its session, unless a newer request of the session replaced it.
func (s *Server) finish(j job) []reply {
	s.jobs--
	if s.inflight[j.k] != j.gen {
		return nil
	}
	delete(s.inflight, j.k)
	j.fail.Report(s.cfg.log)
	s.cur, s.pre = j.x, j.pre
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

// dictWrite is a remote write by the server, as dictRead for the write
// hooks and the watchers.
func (s *Server) dictWrite(index uint16, sub uint8, data []byte) (err error) {
	if p := s.pre; p != nil {
		return p.err
	}
	err = canopen.AbortGeneral
	callback.Access(s.cfg.log, s.d, index, sub, true, func() { err = s.d.Write(index, sub, data) })
	return err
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
			f, ok := sub.TryReceive()
			if !ok {
				break
			}
			for _, r := range s.handle(&f) {
				s.send(ctx, r)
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
	if s.evq != nil {
		s.evq.Push(ev)
	}
}

// decide asks the Authorizer about a transfer after the server's checks
// and returns the abort code of a refusal (0: allowed). It reports the
// decision.
func (s *Server) decide(k sessKey, dest Address, xfer TransferType, index uint16, sub uint8, data []byte) AbortCode {
	if p := s.pre; p != nil {
		return p.code // decided by the job
	}
	code, _ := s.decideFor(s.cur, k, dest, xfer, index, sub, data)
	return code
}

// decideFor is decide for transfer x; it may run on a job's goroutine.
func (s *Server) decideFor(x transfer, k sessKey, dest Address, xfer TransferType, index uint16, sub uint8, data []byte) (AbortCode, bool) {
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
	ctx, cancel := context.WithTimeout(s.lc.Context(), s.cfg.timeout)
	defer cancel()
	abandoned, err := callback.DecideAbandoned(ctx, s.cfg.log, "usdo authorizer", func(ctx context.Context) error { return a(ctx, req) })
	var code AbortCode
	if err != nil {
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
	if _, ok := s.sessions[k]; ok {
		delete(s.sessions, k)
		s.active.Add(-1)
	}
}

// open starts a session, replacing one with the same key.
func (s *Server) open(k sessKey, ss *session) {
	ss.deadline = s.now().Add(s.cfg.timeout)
	if _, ok := s.sessions[k]; !ok {
		s.active.Add(1)
	}
	s.sessions[k] = ss
}

// handle processes one received frame and returns the responses.
func (s *Server) handle(f *canbus.Frame) []reply {
	if s.cfg.stopFence && f.ID == canopen.FuncNMT && f.Flags&canbus.FlagExtended == 0 {
		// A frame without a receive timestamp cannot be ordered against
		// SetEnabled: the state change disables the server.
		if s.stopCommand(f) && !f.Timestamp.IsZero() && s.stopped(f.Timestamp) {
			for k := range s.sessions {
				s.drop(k)
			}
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
	if !s.enabled.Load() {
		s.st.ignr.Add(1)
		for k := range s.sessions {
			s.drop(k)
		}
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
		s.drop(k)
		code := AbortDLC
		if errors.Is(err, ErrCommand) {
			code = AbortCommand
		}
		if ss != nil {
			return []reply{s.abort(client, m.Session, ss.index, ss.sub, code)}
		}
		return []reply{s.abort(client, m.Session, m.Index, m.SubIndex, code)}
	}
	switch m.Cmd {
	case CmdDownloadExpedited, CmdUpload, CmdDownloadInit, CmdBulkInit:
		if _, ok := s.sessions[k]; ok {
			s.st.restarts.Add(1)
			s.drop(k)
		} else if _, ok := s.inflight[k]; ok {
			s.st.restarts.Add(1)
			delete(s.inflight, k) // its result is dropped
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
		delete(s.inflight, k) // the result of an access still running is dropped
		if _, ok := s.sessions[k]; ok {
			s.st.abortsReceived.Add(1)
			s.drop(k)
			s.emit(Event{Kind: EventAbortReceived, ID: s.cur.id, Op: s.cur.op, Client: client, Session: m.Session, Index: m.Index, SubIndex: m.SubIndex, Code: m.Abort})
		}
		return nil
	default: // a response command sent to a server
		s.drop(k)
		return []reply{s.abort(client, m.Session, m.Index, m.SubIndex, AbortCommand)}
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
		if code := s.decide(k, m.Dest, TransferExpedited, m.Index, m.SubIndex, nil); code != 0 {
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
		if code := s.decide(k, m.Dest, TransferExpedited, m.Index, m.SubIndex, m.Data); code != 0 {
			return refuse(code)
		}
		if err := s.dictWrite(m.Index, m.SubIndex, m.Data); err != nil {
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
		s.drop(k)
		return []reply{s.abort(k.client, m.Session, 0, 0, AbortSession)}
	}
	fail := func(code AbortCode) []reply {
		s.drop(k)
		return []reply{s.abort(k.client, m.Session, ss.index, ss.sub, code)}
	}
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
	if code := s.decide(k, ss.dest, xfer, ss.index, ss.sub, ss.buf); code != 0 {
		return []reply{s.abort(k.client, m.Session, ss.index, ss.sub, code)}
	}
	if err := s.dictWrite(ss.index, ss.sub, ss.buf); err != nil {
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
		s.drop(k)
		return []reply{s.abort(k.client, m.Session, 0, 0, AbortSession)}
	}
	n := ss.seq + 1
	switch {
	case m.Counter == counter(n):
		ss.seq = n
	case ss.seq > 0 && m.Counter == counter(ss.seq):
		s.st.dups.Add(1)
		n = ss.seq
	default:
		s.drop(k)
		return []reply{s.abort(k.client, m.Session, ss.index, ss.sub, AbortCounter)}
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
