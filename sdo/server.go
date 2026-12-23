// SPDX-License-Identifier: MIT

package sdo

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/internal/callback"
	"github.com/otfabric/go-canopen/internal/deliver"
	"github.com/otfabric/go-canopen/internal/goid"
	"github.com/otfabric/go-canopen/internal/sdoshare"
	"github.com/otfabric/go-canopen/nmt"
	"github.com/otfabric/go-canopen/od"
)

// ServerStats counts what a [Server] did.
type ServerStats struct {
	Requests        uint64 `json:"requests"`        // messages received while enabled
	Uploads         uint64 `json:"uploads"`         // uploads completed
	Downloads       uint64 `json:"downloads"`       // downloads completed
	BlockTransfers  uint64 `json:"blockTransfers"`  // block transfers completed (also counted above)
	ProtocolSwitch  uint64 `json:"protocolSwitch"`  // block uploads answered with a normal upload
	BytesUploaded   uint64 `json:"bytesUploaded"`   // data bytes of completed uploads
	BytesDownloaded uint64 `json:"bytesDownloaded"` // data bytes of completed downloads
	AbortsSent      uint64 `json:"abortsSent"`      // aborts sent (refusals, protocol errors, timeouts)
	AbortsReceived  uint64 `json:"abortsReceived"`  // transfers the client aborted
	Timeouts        uint64 `json:"timeouts"`        // transfers aborted for inactivity
	Restarts        uint64 `json:"restarts"`        // transfers abandoned for a new initiate
	Reacks          uint64 `json:"reacks"`          // block acknowledgements repeated
	Ignored         uint64 `json:"ignored"`         // messages ignored (out of sequence, stale, disabled)
	SendErrors      uint64 `json:"sendErrors"`      // messages the bus failed to send
	// HandlerAbandoned counts the calls of the application's code the
	// server stopped waiting for and left running: decisions of the
	// Authorizer past their deadline, and decisions, dictionary hooks and
	// event handlers at Close, and hooks running when the server was disabled.
	HandlerAbandoned uint64 `json:"handlerAbandoned"`
	// Busy counts transfers refused with [canopen.AbortLocalControl]
	// because four decisions, or four dictionary hooks, the server had
	// abandoned were still running.
	Busy uint64 `json:"busy"`
	// EventsDropped counts the events of [WithEvents] dropped because the
	// handler's queue was full, or discarded by Close.
	EventsDropped uint64 `json:"eventsDropped"`
	// UploadEventsDropped counts, apart from EventsDropped, the events of
	// ordinary uploads (allowed by the Authorizer, completed) dropped or
	// discarded: they wait in 256 places of their own ([WithEvents]).
	UploadEventsDropped uint64 `json:"uploadEventsDropped"`
}

type serverStats struct {
	requests, uploads, downloads, blocks, switches, bytesUp, bytesDown atomic.Uint64
	abortsSent, abortsReceived, timeouts, restarts, reacks, ignored    atomic.Uint64
	sendErrors                                                         atomic.Uint64
}

// Server is an SDO server (CiA 301 7.2.4): it serves an object dictionary
// on one SDO channel to one client at a time, with expedited, segmented
// and block transfer.
//
// Remote accesses go through [od.Dictionary.Read] and
// [od.Dictionary.Write], so access rights, limits and hooks apply, and a
// refusal reaches the client as the dictionary's abort code. Segmented
// and block downloads are buffered and written once, when complete.
//
// The server waits for a hook of the dictionary: while one runs it
// answers nothing. A hook that Close abandoned goes on: in package node,
// which replaces its server at a reset, at most four run at once, and an
// access that runs one more is refused with [canopen.AbortLocalControl]
// until one returned. A hook may call
// the server's methods and [Server.Close] (see there). A hook or watcher
// that does not return normally is logged with its stack ("callback did
// not return normally"), the transfer is aborted with
// [canopen.AbortGeneral], and the server goes on.
type Server struct {
	bus canopen.Bus
	d   *od.Dictionary
	cfg config
	log *slog.Logger

	enabled atomic.Bool
	st      serverStats
	share   *sdoshare.State // the slots of the application's code, the events
	evq     *deliver.Queue[Event]

	enMu      sync.Mutex // orders SetEnabled and a stop command (WithResetFence)
	enabledAt time.Time  // the last SetEnabled(true), under enMu
	// term is ended whenever the server is disabled: a transfer started
	// before writes nothing and gets no answer after, also when the server
	// was enabled again.
	term callback.Term

	mu       sync.Mutex
	started  bool
	since    atomic.Int64 // Fence: requests received earlier (Unix ns) are ignored
	fenced   atomic.Bool  // WithResetFence: a reset of the node was received
	closed   bool
	c2s, s2c canopen.COBID
	sub      *canbus.Subscription
	cancel   context.CancelFunc
	lctx     context.Context // the server's context, until it listens (WithFenced: at Fence)
	done     chan struct{}
	runID    atomic.Uint64 // identifier of the server goroutine
}

// NewServer returns a server for d on bus. It does not receive until
// [Server.Start]. Options: [WithLogger], [WithTimeout], [WithCOBIDs],
// [WithBlockSize], [WithMaxSize], [WithCRC], [WithResetFence].
func NewServer(bus canopen.Bus, d *od.Dictionary, opts ...ServerOption) (*Server, error) {
	if bus == nil || d == nil {
		return nil, errors.New("sdo: NewServer needs a bus and a dictionary")
	}
	cfg := defaultConfig()
	for _, o := range opts {
		o.applyServer(&cfg)
	}
	if err := cfg.check(); err != nil {
		return nil, err
	}
	s := &Server{bus: bus, d: d, cfg: cfg, log: cfg.log, share: cfg.share}
	if s.share == nil {
		s.share = sdoshare.New()
	}
	if h := cfg.events; h != nil {
		q := s.share.Queue(func() sdoshare.Events {
			return deliver.NewLanes("sdo event handler", eventQueue, eventQueue, cfg.log, func(ev Event, lost uint64) {
				ev.LostBefore = lost
				h(ev)
			})
		})
		s.evq, _ = q.(*deliver.Queue[Event])
	}
	s.enabled.Store(true)
	return s, nil
}

// COBIDs returns the COB-IDs the server uses: client to server (received)
// and server to client (sent). Before Start they are the configured or
// default ones.
func (s *Server) COBIDs() (clientToServer, serverToClient canopen.COBID, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started {
		return s.c2s, s.s2c, nil
	}
	return s.resolveCOBIDs()
}

// resolveCOBIDs returns the configured COB-IDs, else those of object
// 0x1200, else the defaults of the dictionary's node-ID.
func (s *Server) resolveCOBIDs() (canopen.COBID, canopen.COBID, error) {
	if s.cfg.cobSet {
		return s.cfg.c2s, s.cfg.s2c, nil
	}
	rx, err1 := s.d.GetUint(od.IndexSDOServer, 1)
	tx, err2 := s.d.GetUint(od.IndexSDOServer, 2)
	if err1 == nil && err2 == nil && rx <= 0xFFFFFFFF {
		if tx <= 0xFFFFFFFF {
			return canopen.COBID(rx), canopen.COBID(tx), nil
		}
	}
	node := s.d.NodeID()
	if err := node.Check(); err != nil {
		return 0, 0, fmt.Errorf("sdo: no SDO COB-IDs: %w", err)
	}
	return canopen.NewCOBID(canopen.FuncSDORx + canbus.ID(node)), canopen.NewCOBID(canopen.FuncSDOTx + canbus.ID(node)), nil
}

// Start resolves the COB-IDs (the option, object 0x1200 sub-indices 1
// and 2, or 0x600/0x580 + the dictionary's node-ID), subscribes to
// requests and starts serving. Once it returns no request is missed. The
// COB-IDs are read once: restart the server after changing them.
//
// A server started fenced ([WithFenced]) answers nothing until [Server.Fence]
// and subscribes only then: with [WithResetFence] it observes no NMT
// command received before the fence (see there).
func (s *Server) Start() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.closed:
		return canopen.ErrClosed
	case s.started:
		return fmt.Errorf("sdo: server %w: already started", canopen.ErrBusy)
	}
	c2s, s2c, err := s.resolveCOBIDs()
	if err != nil {
		return err
	}
	if !c2s.Valid() || !s2c.Valid() {
		return fmt.Errorf("sdo: SDO server COB-IDs %s / %s are not valid", c2s, s2c)
	}
	s.c2s, s.s2c = c2s, s2c
	ctx, cancel := context.WithCancel(context.Background())
	if s.cfg.fenced && s.since.Load() == 0 {
		s.since.Store(math.MaxInt64) // until Fence
		s.lctx, s.cancel, s.started = ctx, cancel, true
		return nil
	}
	if err := s.listen(ctx); err != nil {
		cancel()
		return err
	}
	s.cancel, s.started = cancel, true
	return nil
}

// listen subscribes to the requests (and with WithResetFence to the NMT
// commands) and starts the server's goroutine. s.mu is held.
func (s *Server) listen(ctx context.Context) error {
	filters := []canbus.Filter{s.c2s.Filter()}
	if s.cfg.resetNode != 0 {
		filters = append(filters, canbus.ExactStandard(canopen.FuncNMT))
	}
	sub, err := s.bus.Subscribe(canbus.WithFilters(canbus.FilterSet{Filters: filters}), canbus.WithOverflow(canbus.DropNewest))
	if err != nil {
		return fmt.Errorf("sdo: subscribe: %w", err)
	}
	s.sub, s.lctx = sub, nil
	s.done = make(chan struct{})
	go s.run(ctx)
	s.log.Debug("sdo: server started", "rx", s.c2s, "tx", s.s2c)
	return nil
}

// Close stops the server and waits for its goroutine. It is safe to call
// more than once and from several goroutines. A dictionary hook or a
// decision of the Authorizer the server is waiting for is abandoned: it
// goes on on its own goroutine, the dictionary refuses its writes, and it
// is counted (ServerStats.HandlerAbandoned), so Close does not wait for
// it. Called from such a hook it does not wait for the server's
// goroutine. Close waits at most one second for the queued events of
// [WithEvents]; called from their handler it does not wait.
func (s *Server) Close() error {
	s.mu.Lock()
	s.closed = true
	started, sub := s.started, s.sub
	s.mu.Unlock()
	if started {
		s.cancel()
		// Without a subscription (started fenced and never fenced) no
		// goroutine runs.
		if sub != nil {
			_ = sub.Close()
			if id := goid.ID(); id == 0 || s.runID.Load() != id {
				<-s.done
			}
		}
	}
	if s.cfg.share == nil {
		s.share.Close(0)
	}
	return nil
}

// eventQueue is how many events wait at most for the handler of
// WithEvents.
const eventQueue = 256

// Fence makes the server ignore the requests the transport received
// before now (by the frames' receive timestamps; frames without one are
// handled). Package node fences its SDO server just before the boot-up
// message: a request that arrived while the node was Initialising is not
// answered, one sent in reaction to the boot-up message is.
//
// A server started fenced ([WithFenced]) subscribes here; a failed
// subscription (the bus is closed) is logged, and the server answers
// nothing.
func (s *Server) Fence() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started && !s.closed && s.sub == nil {
		if err := s.listen(s.lctx); err != nil {
			s.log.Warn("sdo: server not started", "error", err)
		}
	}
	s.since.Store(time.Now().UnixNano())
}

// SetEnabled enables (the default) or disables the server. A disabled
// server ignores requests and drops a transfer in progress without an
// abort, as a node in the NMT state stopped does: once SetEnabled(false)
// returned, that transfer writes nothing, also when its decision or hook
// still runs (the hook is abandoned, ServerStats.HandlerAbandoned) or the
// server is enabled again, and the server sends nothing for it. With [WithResetFence],
// a stop command received before SetEnabled(true) does not disable the
// server again, however late the server gets to it.
func (s *Server) SetEnabled(on bool) {
	s.enMu.Lock()
	defer s.enMu.Unlock()
	if on {
		s.enabledAt = time.Now()
	}
	s.enabled.Store(on)
	if !on {
		s.term.End()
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
	s.term.End()
	return true
}

// Enabled reports whether the server answers requests.
func (s *Server) Enabled() bool { return s.enabled.Load() && !s.fenced.Load() }

// Stats returns a snapshot of the counters.
func (s *Server) Stats() ServerStats {
	st, q := &s.st, s.share.Stats()
	return ServerStats{
		Requests: st.requests.Load(), Uploads: st.uploads.Load(), Downloads: st.downloads.Load(),
		BlockTransfers: st.blocks.Load(), ProtocolSwitch: st.switches.Load(),
		BytesUploaded: st.bytesUp.Load(), BytesDownloaded: st.bytesDown.Load(),
		AbortsSent: st.abortsSent.Load(), AbortsReceived: st.abortsReceived.Load(),
		Timeouts: st.timeouts.Load(), Restarts: st.restarts.Load(), Reacks: st.reacks.Load(),
		Ignored: st.ignored.Load(), SendErrors: st.sendErrors.Load(),
		HandlerAbandoned: s.share.Authorizer.Abandoned() + s.share.Hook.Abandoned() + q.Abandoned,
		Busy:             s.share.Authorizer.Refused() + s.share.Hook.Refused(),
		EventsDropped:    q.Dropped + q.Discarded, UploadEventsDropped: q.LowLost,
	}
}

func (s *Server) newMachine(ctx context.Context, send func(frame) error) *machine {
	var m *machine
	m = &machine{
		d: s.d, out: func(f frame) error {
			if m.gen != s.term.Gen() {
				return errDisabled
			}
			return send(f)
		}, maxSize: s.cfg.maxSize, blkSize: u8(s.cfg.blkSize),
		crcOK: s.cfg.crc, st: &s.st, c2s: s.c2s, s2c: s.s2c,
	}
	m.guarded(ctx, s.log, &s.share.Hook, &s.term)
	if a := s.cfg.authorize; a != nil {
		m.decide = func(req Request) error {
			dctx, cancel := context.WithTimeout(ctx, s.cfg.timeout)
			defer cancel()
			j := new(judged)
			v := s.share.Authorizer.Decide(dctx, s.log, "sdo authorizer", func(ctx context.Context) error {
				err := a(ctx, req)
				if err != nil {
					j.code = refusal(err) // inspects the application's error
				}
				return err
			})
			switch {
			case v.App:
				j.err = v.Err
				return j
			case v.Result == callback.Refused:
				return &judged{code: canopen.AbortLocalControl, err: v.Err}
			case v.Err == nil && (m.gen != s.term.Gen() || !s.Enabled()):
				// The server was disabled while the decision was made: the
				// decision was about a node that answered.
				return fmt.Errorf("%w: the server was disabled meanwhile", canopen.ErrLateDecision)
			}
			return v.Err
		}
	}
	if q := s.evq; q != nil {
		m.event = func(ev Event) {
			if ev.ordinary() {
				q.PushLow(ev)
			} else {
				q.Push(ev)
			}
		}
	}
	return m
}

// errDisabled is the error of an answer that is not sent because the
// server was disabled since the request was received.
var errDisabled = errors.New("sdo: the server was disabled")

// run receives requests until the context ends. It owns the machine.
func (s *Server) run(ctx context.Context) {
	defer close(s.done)
	s.runID.Store(goid.ID())
	m := s.newMachine(ctx, func(f frame) error {
		if err := ctx.Err(); err != nil {
			// Closed: the server sends nothing more (not the abort of
			// an access Close abandoned).
			return err
		}
		cf := canFrame(s.s2c, f)
		sctx, cancel := context.WithTimeout(ctx, s.cfg.timeout)
		err := s.bus.Send(sctx, &cf)
		cancel()
		if err != nil {
			s.st.sendErrors.Add(1)
			if ctx.Err() == nil {
				s.log.Warn("sdo: server send failed", "err", err)
			}
		} else if f.cs() == csAbort && f[0] == abortByte {
			idx, sub := f.mux()
			s.log.Debug("sdo: server abort", "index", idx, "sub", sub, "code", canopen.AbortCode(f.u32()))
		}
		return err
	})
	timeout, reackEvery := s.cfg.timeout, s.cfg.timeout/4
	var progress, signal time.Time // last progress, last traffic or repeated acknowledgement
	for {
		wctx, cancel := ctx, context.CancelFunc(func() {})
		var hard, next time.Time
		if m.active() {
			hard, next = progress.Add(timeout), progress.Add(timeout)
			if m.receiving() {
				if r := signal.Add(reackEvery); r.Before(next) {
					next = r
				}
			}
			wctx, cancel = context.WithDeadline(ctx, next)
		}
		cf, err := s.sub.Receive(wctx)
		cancel()
		if ctx.Err() != nil {
			return
		}
		// Read before enabled: a request taken is of the term it was
		// enabled in. A transfer of an earlier one is dropped.
		if gen := s.term.Gen(); gen != m.gen {
			m.reset()
			m.gen = gen
		}
		if err != nil {
			if !errors.Is(err, context.DeadlineExceeded) {
				return // subscription closed: the bus is gone
			}
			now := time.Now()
			if !s.enabled.Load() {
				m.reset()
				continue
			}
			if !now.Before(hard) {
				m.timeout()
			} else {
				m.reack()
				signal = now
			}
			continue
		}
		if s.cfg.resetNode != 0 && cf.ID == canopen.FuncNMT && cf.Flags&canbus.FlagExtended == 0 {
			switch s.nmtCommand(&cf) {
			case canopen.NMTResetNode, canopen.NMTResetCommunication:
				// Sticky: SetEnabled does not undo it (a late state change
				// from before the reset must not reopen the server).
				s.fenced.Store(true)
				s.enabled.Store(false)
				s.term.End()
				m.reset()
			case canopen.NMTStop:
				// A frame without a receive timestamp cannot be ordered
				// against SetEnabled: the state change disables the
				// server.
				if !cf.Timestamp.IsZero() && s.stopped(cf.Timestamp) {
					m.reset()
				}
			case canopen.NMTStart, canopen.NMTEnterPreOperational:
				// The state change enables the server (SetEnabled).
			}
			continue
		}
		f, ok := payload(&cf)
		if !ok {
			continue
		}
		if !s.enabled.Load() || s.fenced.Load() {
			s.st.ignored.Add(1)
			m.reset()
			continue
		}
		if since := s.since.Load(); since == math.MaxInt64 || since != 0 && !cf.Timestamp.IsZero() && cf.Timestamp.UnixNano() < since {
			// Received before the fence (Server.Fence).
			s.st.ignored.Add(1)
			continue
		}
		now := time.Now()
		signal = now
		if m.handle(f) {
			progress = now
		}
	}
}

// nmtCommand returns the NMT command of a frame for the server's node
// (WithResetFence), 0 for any other frame. It accepts exactly the frames
// the node's NMT slave executes (nmt.ParseCommand: a classical 2-byte
// data frame; the SDO server runs on classical nodes only): a frame the
// slave ignores must not fence the server, as no reset and no boot-up
// would follow to open it again.
func (s *Server) nmtCommand(f *canbus.Frame) canopen.NMTCommand {
	cmd, node, err := nmt.ParseCommand(f)
	if err != nil || node != 0 && node != s.cfg.resetNode {
		return 0
	}
	return cmd
}
