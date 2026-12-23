// SPDX-License-Identifier: MIT

package nmt

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/internal/callback"
	"github.com/otfabric/go-canopen/internal/goid"
	"github.com/otfabric/go-canopen/internal/lifecycle"
	"github.com/otfabric/go-canopen/od"
)

// ResetKind is the kind of an NMT reset.
type ResetKind uint8

// NMT resets (CiA 301 7.3.2.2.1).
const (
	// ResetApplication (NMT "reset node") restores the application areas
	// 0x2000..0x9FFF and then does a communication reset.
	ResetApplication ResetKind = iota + 1
	// ResetCommunication restores the communication area 0x1000..0x1FFF
	// and applies a pending node-ID.
	ResetCommunication
)

// String names the reset.
func (k ResetKind) String() string {
	switch k {
	case ResetApplication:
		return "reset-application"
	case ResetCommunication:
		return "reset-communication"
	}
	return fmt.Sprintf("ResetKind(%d)", uint8(k))
}

// Dictionary areas an NMT reset restores (CiA 301 7.3.2.2.1).
const (
	CommunicationAreaFirst uint16 = 0x1000
	CommunicationAreaLast  uint16 = 0x1FFF
	ApplicationAreaFirst   uint16 = 0x2000 // manufacturer-specific profile area
	ApplicationAreaLast    uint16 = 0x9FFF // end of the standardised profile area
)

// StateChange reports a transition of a [Slave].
type StateChange struct {
	Node canopen.NodeID   // the slave's node-ID after the change
	From canopen.NMTState // previous state
	To   canopen.NMTState // new state
	// Command is the NMT command that caused the change; 0 for a local
	// change (Start, SetState) and for the end of a reset (boot-up).
	Command canopen.NMTCommand
	Time    time.Time
	// LostBefore is the number of changes the state handler did not get
	// before this one: dropped from a full queue ([WithEventQueue]).
	// [Slave.State] has the state that holds.
	LostBefore uint64
}

// SlaveStats counts what a [Slave] did.
type SlaveStats struct {
	Commands uint64 `json:"commands"` // NMT commands addressed to the node (executed unless refused)
	Refused  uint64 `json:"refused"`  // commands the Authorizer refused (WithAuthorizer)
	Ignored  uint64 `json:"ignored"`  // commands for other nodes
	Invalid  uint64 `json:"invalid"`  // malformed NMT frames
	BootUps  uint64 `json:"bootUps"`  // boot-up messages sent
	Resets   uint64 `json:"resets"`   // resets done
	// HandlerTimeouts counts the calls of the Authorizer and of the
	// transition, reset and boot-up handlers the slave stopped waiting
	// for ([WithHandlerTimeout], or Close) and left running.
	HandlerTimeouts uint64 `json:"handlerTimeouts"`
	// HandlersSkipped counts the calls of those not made because an
	// earlier call of the same one was still running.
	HandlersSkipped uint64 `json:"handlersSkipped"`
	// EventsDropped counts the events the state handler did not get:
	// dropped from a full queue, or still queued when Close gave up.
	EventsDropped uint64 `json:"eventsDropped"`
	// CommandEventsDropped is EventsDropped for the command handler
	// ([WithCommandHandler]), which reports the decisions about commands.
	CommandEventsDropped uint64 `json:"commandEventsDropped"`
	// HandlerAbandoned counts state and command handler calls still
	// running when Close returned.
	HandlerAbandoned uint64 `json:"handlerAbandoned"`
}

// Slave is the NMT slave state machine of a node (CiA 301 7.3.2.2):
// Initialising, then (after the boot-up message) Pre-operational, and the
// transitions the NMT commands addressed to the node or to all nodes
// request. It makes one transition at a time, and takes the new state
// only after the handler of [WithTransitionHandler] returned. Reset node and reset communication pass through Initialising,
// restore the dictionary areas, call the reset handler and send a new
// boot-up message.
//
// A Slave is safe for concurrent use. Its state is the state source of a
// [HeartbeatProducer] and a [GuardResponder] ([Slave.State]).
type Slave struct {
	bus canopen.Bus
	cfg config
	lc  lifecycle.Service

	// ctx ends at Close: a closed slave changes no state, does no reset
	// and sends no boot-up message.
	ctx    context.Context
	cancel context.CancelFunc
	// resetSem serialises resets. It is a channel so that a reset
	// waiting for its turn ends at Close.
	resetSem  chan struct{}
	resetting atomic.Uint64 // identifier of the goroutine inside a reset
	// trMu serialises the state transitions: the transition handler,
	// then the new state.
	trMu sync.Mutex
	// trOwner is the identifier of the goroutine making a transition (0:
	// none): a state change asked for by the transition handler, which
	// acts for it, is refused at once.
	trOwner atomic.Uint64

	// The handlers that must return before the slave goes on run in a
	// slot each, with a bounded wait.
	authSlot, transSlot, resetSlot, bootSlot callback.Slot
	notesState                               *notifier[StateChange]
	notesCmd                                 *notifier[CommandEvent]

	mu      sync.Mutex
	node    canopen.NodeID
	pending canopen.NodeID // 0: none
	state   canopen.NMTState
	stats   SlaveStats
}

// Unconfigured is the node-ID of a device whose node-ID is not configured
// yet (CiA 305: 0xFF, the value of lss.Unconfigured). A [Slave] with it
// stays in Initialising: it sends no boot-up message and executes only
// reset commands sent to all nodes, until a reset applies a configured
// pending node-ID ([Slave.SetNodeID], usually from LSS).
const Unconfigured canopen.NodeID = 0xFF

// checkNodeID accepts 1..127 and [Unconfigured].
func checkNodeID(node canopen.NodeID) error {
	if node == Unconfigured {
		return nil
	}
	return node.Check()
}

// NewSlave returns the NMT slave of a node, in state Initialising until
// Start. node is 1..127, or [Unconfigured] for a device that waits for
// its node-ID (LSS). Options: [WithLogger], [WithDictionary],
// [WithStateHandler], [WithTransitionHandler], [WithResetHandler],
// [WithBootUpHandler], [WithAuthorizer], [WithCommandHandler], [WithFD].
func NewSlave(bus canopen.Bus, node canopen.NodeID, opts ...Option) (*Slave, error) {
	if err := checkNodeID(node); err != nil {
		return nil, err
	}
	s := &Slave{bus: bus, cfg: newConfig(opts), node: node, state: canopen.StateInitialising, resetSem: make(chan struct{}, 1)}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	s.notesState = newNotifier(&s.cfg, "state handler", s.cfg.onState, func(sc StateChange, lost uint64) StateChange {
		sc.LostBefore = lost
		return sc
	})
	s.notesCmd = newNotifier(&s.cfg, "command handler", s.cfg.onCommand, func(ev CommandEvent, lost uint64) CommandEvent {
		ev.LostBefore = lost
		return ev
	})
	callback.Library(s.State) // the state source of the node's own services runs inline
	return s, nil
}

// nmtFilter returns a new option each time: canbus.WithFilters's option
// writes to its captured FilterSet, so a shared one races between
// concurrent subscriptions.
func nmtFilter() canbus.SubscribeOption {
	return canbus.WithFilters(canbus.FilterSet{Filters: []canbus.Filter{{
		ID: canopen.FuncNMT, Mask: canbus.MaxStandardID, Format: canbus.FormatStandard, Remote: canbus.RemoteDataOnly,
	}}})
}

// Start subscribes to NMT commands, sends the boot-up message and enters
// Pre-operational, then executes received commands until Close. When the
// boot-up message cannot be sent, Start fails and the slave stays in
// Initialising. A slave whose node-ID is [Unconfigured] sends no boot-up
// message and stays in Initialising; the reset that applies its node-ID
// boots it.
func (s *Slave) Start() error {
	return s.lc.Start(func(ctx context.Context) (func(context.Context), error) {
		sub, err := s.bus.Subscribe(nmtFilter(), canbus.WithOverflow(canbus.DropOldest))
		if err != nil {
			return nil, fmt.Errorf("nmt: subscribe: %w", err)
		}
		if s.NodeID() != Unconfigured {
			if err := s.bootUp(ctx); err != nil {
				_ = sub.Close()
				return nil, err
			}
		}
		return func(ctx context.Context) {
			defer func() { _ = sub.Close() }()
			for {
				f, err := sub.Receive(ctx)
				if err != nil {
					return
				}
				s.handle(ctx, &f)
			}
		}, nil
	})
}

// Close stops the slave and waits for its goroutine and for a reset in
// progress, which then sends no boot-up message. It does not change the
// state. It is safe to call more than once and from several goroutines.
//
// A handler of the slave may call Close: Close then does not wait for
// the goroutine or the reset the handler runs in, which end when the
// handler returns. From a handler called by Start, Start returns
// [canopen.ErrClosed].
func (s *Slave) Close() error {
	s.cancel()
	s.lc.Close()
	if id := goid.ID(); id == 0 || s.resetting.Load() != id {
		// A reset in progress on another goroutine: wait for it. It
		// waits for no handler once the slave's context ended.
		s.resetSem <- struct{}{}
		<-s.resetSem
	}
	s.notesState.close()
	s.notesCmd.close()
	return nil
}

// callSync runs a handler that must return before the slave goes on: the
// library's own inline, the application's in its slot with a bounded wait
// (WithHandlerTimeout, and the slave's context). It reports whether the
// handler returned normally.
func (s *Slave) callSync(slot *callback.Slot, name string, lib bool, h func()) bool {
	if lib {
		h()
		return true
	}
	fail, r := slot.Call(s.ctx, s.cfg.timeout(), name, callback.Func(h))
	fail.Report(s.cfg.log)
	switch r {
	case callback.Returned:
	case callback.Abandoned:
		s.count(func(st *SlaveStats) { st.HandlerTimeouts++ })
		s.cfg.log.Warn("nmt handler did not return in time, slave goes on", "handler", name, "timeout", s.cfg.timeout())
	case callback.Refused:
		s.count(func(st *SlaveStats) { st.HandlersSkipped++ })
		s.cfg.log.Warn("nmt handler not called: an earlier call still runs", "handler", name)
	}
	return fail == nil && r == callback.Returned
}

func (s *Slave) count(f func(*SlaveStats)) {
	s.mu.Lock()
	f(&s.stats)
	s.mu.Unlock()
}

// bootUp sends the boot-up message and enters Pre-operational.
func (s *Slave) bootUp(ctx context.Context) error {
	node := s.NodeID()
	f := s.cfg.frame(ErrorControlFrame(node, canopen.StateInitialising, false))
	sctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	defer context.AfterFunc(s.ctx, cancel)() // Close ends the send
	if h := s.cfg.onBootUp; h != nil {
		s.callSync(&s.bootSlot, "boot-up handler", callback.IsLibrary(h), h)
	}
	if s.ctx.Err() != nil {
		return canopen.ErrClosed
	}
	if err := s.bus.Send(sctx, &f); err != nil {
		if s.ctx.Err() != nil {
			return canopen.ErrClosed
		}
		return fmt.Errorf("nmt: node %d boot-up: %w", node, err)
	}
	s.mu.Lock()
	s.stats.BootUps++
	s.mu.Unlock()
	s.cfg.log.Info("nmt boot-up", "node", int(node))
	s.setState(canopen.StatePreOperational, 0)
	return nil
}

func (s *Slave) handle(ctx context.Context, f *canbus.Frame) {
	cmd, node, err := parseCommand(f, s.cfg.fd)
	s.mu.Lock()
	switch {
	case err != nil:
		s.stats.Invalid++
	case node != canopen.BroadcastNodeID && node != s.node,
		// Unconfigured: only resets (to all nodes) may apply a pending
		// node-ID; the state stays Initialising otherwise.
		s.node == Unconfigured && cmd != canopen.NMTResetNode && cmd != canopen.NMTResetCommunication:
		s.stats.Ignored++
		err = errIgnore
	default:
		s.stats.Commands++
	}
	s.mu.Unlock()
	if err != nil {
		if err != errIgnore {
			s.cfg.log.Debug("nmt invalid command frame", "error", err)
		}
		return
	}
	s.cfg.log.Debug("nmt command", "command", cmd.String(), "node", int(node))
	if !s.decide(cmd, node, f.Timestamp) {
		return
	}
	switch cmd {
	case canopen.NMTStart:
		s.setState(canopen.StateOperational, cmd)
	case canopen.NMTStop:
		s.setState(canopen.StateStopped, cmd)
	case canopen.NMTEnterPreOperational:
		s.setState(canopen.StatePreOperational, cmd)
	case canopen.NMTResetNode:
		_ = s.reset(ctx, ResetApplication, cmd)
	case canopen.NMTResetCommunication:
		_ = s.reset(ctx, ResetCommunication, cmd)
	}
}

var errIgnore = fmt.Errorf("ignore")

// decide asks the Authorizer about a command addressed to the slave and
// reports the decision; it reports whether the command is executed.
func (s *Slave) decide(cmd canopen.NMTCommand, node canopen.NodeID, at time.Time) bool {
	a, h := s.cfg.authorize, s.cfg.onCommand
	if a == nil && h == nil {
		return true
	}
	req := CommandRequest{ID: commandIDs.Add(1), Command: cmd, Node: node, Time: at}
	var err error
	if a != nil {
		err = s.decideBounded(a, req)
	}
	if err != nil {
		s.mu.Lock()
		s.stats.Refused++
		s.mu.Unlock()
		s.cfg.log.Info("nmt command refused", "command", cmd.String(), "node", int(node), "error", err)
	}
	if h != nil {
		s.notesCmd.emit(CommandEvent{CommandRequest: req, Refused: err != nil, Err: err})
	}
	return err == nil
}

// decideBounded asks the Authorizer with a bounded wait: past the handler
// timeout (or at Close) the command is refused and the decision left
// running; while it runs, the next commands are refused at once.
func (s *Slave) decideBounded(a Authorizer, req CommandRequest) error {
	ctx, cancel := context.WithTimeout(s.ctx, s.cfg.timeout())
	defer cancel()
	err := canopen.ErrDecisionFailed
	fail, r := s.authSlot.Call(ctx, 0, "nmt authorizer", callback.Func(func() {
		// An allow after the context ended is late, also when the wait
		// saw the decision return.
		if err = a(ctx, req); err == nil && ctx.Err() != nil {
			err = fmt.Errorf("%w: %w", canopen.ErrLateDecision, ctx.Err())
		}
	}))
	switch {
	case r == callback.Refused:
		s.count(func(st *SlaveStats) { st.HandlersSkipped++ })
		return fmt.Errorf("%w: an earlier decision still runs", canopen.ErrBusy)
	case r == callback.Abandoned:
		s.count(func(st *SlaveStats) { st.HandlerTimeouts++ })
		cause := ctx.Err()
		if s.ctx.Err() != nil {
			cause = canopen.ErrClosed
		}
		return fmt.Errorf("%w: no decision within %v: %w", canopen.ErrLateDecision, s.cfg.timeout(), cause)
	case fail != nil:
		fail.Report(s.cfg.log)
		return fmt.Errorf("%w: %v", canopen.ErrDecisionFailed, fail)
	}
	return err
}

// setState changes the state: the transition handler first, which
// switches the node's services to the new state, then the state, which
// State and the error control services report from then on, then the
// state handler. Transitions are serialised: one that another goroutine
// starts meanwhile waits until this one took its state.
func (s *Slave) setState(to canopen.NMTState, cmd canopen.NMTCommand) {
	s.trMu.Lock()
	s.mu.Lock()
	from, node := s.state, s.node
	s.mu.Unlock()
	if from == to {
		s.trMu.Unlock()
		return
	}
	sc := StateChange{Node: node, From: from, To: to, Command: cmd, Time: time.Now()}
	if h := s.cfg.onTransit; h != nil {
		s.trOwner.Store(goid.ID())
		s.callSync(&s.transSlot, "transition handler", callback.IsLibrary(h), func() { h(sc) })
		s.trOwner.Store(0)
	}
	s.mu.Lock()
	s.state = to
	s.mu.Unlock()
	s.trMu.Unlock()
	s.cfg.log.Info("nmt state", "node", int(node), "from", from.String(), "to", to.String())
	s.notesState.emit(sc)
}

// inTransition reports whether the caller is the transition handler (or
// acts for the goroutine making a transition).
func (s *Slave) inTransition() bool {
	id := goid.ID()
	return id != 0 && s.trOwner.Load() == id
}

// reset runs an NMT reset: Initialising, dictionary restore, reset
// handler, boot-up, Pre-operational.
func (s *Slave) reset(ctx context.Context, kind ResetKind, cmd canopen.NMTCommand) error {
	if s.inTransition() {
		return fmt.Errorf("%w: reset from the transition handler", canopen.ErrBusy)
	}
	select {
	case s.resetSem <- struct{}{}:
	case <-s.ctx.Done():
		return canopen.ErrClosed
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-s.resetSem }()
	if s.ctx.Err() != nil {
		return canopen.ErrClosed
	}
	s.resetting.Store(goid.ID())
	defer s.resetting.Store(0)
	s.setState(canopen.StateInitialising, cmd)
	s.mu.Lock()
	s.stats.Resets++
	if s.pending != 0 {
		s.node, s.pending = s.pending, 0
	}
	node := s.node
	s.mu.Unlock()
	if d := s.cfg.dict; d != nil {
		if kind == ResetApplication {
			s.restore(d, ApplicationAreaFirst, ApplicationAreaLast)
		}
		d.SetNodeID(node)
		s.restore(d, CommunicationAreaFirst, CommunicationAreaLast)
	}
	if h := s.cfg.onReset; h != nil {
		s.callSync(&s.resetSlot, "reset handler", callback.IsLibrary(h), func() { h(kind) })
	}
	if s.ctx.Err() != nil {
		// Closed meanwhile: no boot-up message.
		return canopen.ErrClosed
	}
	if node == Unconfigured {
		s.cfg.log.Info("nmt reset: node-ID unconfigured, no boot-up")
		return nil
	}
	err := s.bootUp(ctx)
	if err != nil {
		s.cfg.log.Warn("nmt reset", "node", int(node), "error", err)
	}
	return err
}

// restore sets the objects of an area back to their defaults. The
// dictionary calls only the library's watchers on this goroutine; the
// application's run on the dictionary's own goroutine.
func (s *Slave) restore(d *od.Dictionary, first, last uint16) {
	d.Reset(first, last)
}

// Reset does an NMT reset locally, as the command from the bus would:
// state Initialising, dictionary restore, reset handler, boot-up message,
// Pre-operational. It returns the error of sending the boot-up message
// (the slave then stays in Initialising) and [canopen.ErrClosed] after
// Close. A reset that leaves the node-ID [Unconfigured] ends in
// Initialising without boot-up message. A reset in progress when the
// slave is closed sends no boot-up message and returns
// [canopen.ErrClosed].
func (s *Slave) Reset(ctx context.Context, kind ResetKind) error {
	if kind != ResetApplication && kind != ResetCommunication {
		return fmt.Errorf("nmt: invalid reset kind %d", kind)
	}
	return s.reset(ctx, kind, 0)
}

// State returns the current NMT state, the state the heartbeat and the
// node guarding responder report. It follows the boot-up message: the
// slave is Initialising until the boot-up message was sent, and takes
// Pre-operational after it. The services the boot-up handler enables
// ([WithBootUpHandler]) answer just before the boot-up message; a node
// that serves requests in that moment keeps their state itself (the node
// package's Node.State reports Pre-operational from then on).
func (s *Slave) State() canopen.NMTState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

// SetState changes the state locally (an application that enters
// Operational on its own, or stops after a fatal error). Only Stopped,
// Operational and Pre-operational can be set; use Reset for the others.
// After Close it fails with [canopen.ErrClosed].
func (s *Slave) SetState(st canopen.NMTState) error {
	switch st {
	case canopen.StateStopped, canopen.StateOperational, canopen.StatePreOperational:
	default:
		return fmt.Errorf("nmt: cannot set state %s", st)
	}
	if s.ctx.Err() != nil {
		return canopen.ErrClosed
	}
	if s.inTransition() {
		return fmt.Errorf("%w: state change from the transition handler", canopen.ErrBusy)
	}
	s.setState(st, 0)
	return nil
}

// NodeID returns the active node-ID.
func (s *Slave) NodeID() canopen.NodeID {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.node
}

// SetNodeID sets a pending node-ID (as LSS configures one): it becomes
// active at the next reset communication or reset node, before the
// dictionary is restored, so that node-ID-relative defaults follow it.
// [Unconfigured] makes the node unconfigured at that reset (it then stays
// in Initialising).
func (s *Slave) SetNodeID(node canopen.NodeID) error {
	if err := checkNodeID(node); err != nil {
		return err
	}
	s.mu.Lock()
	s.pending = node
	s.mu.Unlock()
	return nil
}

// Stats returns the counters.
func (s *Slave) Stats() SlaveStats {
	s.mu.Lock()
	st := s.stats
	s.mu.Unlock()
	a, b := s.notesState.stats(), s.notesCmd.stats()
	st.EventsDropped = a.Dropped + a.Discarded
	st.CommandEventsDropped = b.Dropped + b.Discarded
	st.HandlerAbandoned = a.Abandoned + b.Abandoned
	return st
}
