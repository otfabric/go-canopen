// SPDX-License-Identifier: MIT

package master

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/emcy"
	"github.com/otfabric/go-canopen/internal/callback"
	"github.com/otfabric/go-canopen/internal/deliver"
	"github.com/otfabric/go-canopen/lss"
	"github.com/otfabric/go-canopen/nmt"
	"github.com/otfabric/go-canopen/node"
	"github.com/otfabric/go-canopen/od"
	"github.com/otfabric/go-canopen/sdo"
	syncobj "github.com/otfabric/go-canopen/sync"
	"github.com/otfabric/go-canopen/timestamp"
	"github.com/otfabric/go-canopen/usdo"
)

// Option configures a [Master].
type Option func(*config)

type config struct {
	log      *slog.Logger
	handler  func(Event)
	security func(Event)
	sdoOpts  []sdo.ClientOption
	scanOpts []sdo.ClientOption
	parallel int
	id       canopen.NodeID
	hbPeriod time.Duration
	dict     *od.Dictionary
	nodeOpts []node.Option
	timing   BootTiming
	// storeGroup is the 0x1010 sub-index written after a configuration
	// download (0: none).
	storeGroup uint8
	fd, brs    bool
	usdoID     canopen.NodeID // USDO client node-ID (0: default)
	usdoOn     bool
	usdoOpts   []usdo.Option
	lssOpts    []lss.MasterOption
	lssBoot    bool
	lssFS      lss.FastscanOptions
	eventQueue int // bus-driven events queued for the handler (0: default)
}

// WithLogger logs the master's events, and those of its services, to l.
// The default logs nothing.
func WithLogger(l *slog.Logger) Option {
	return func(c *config) {
		if l != nil {
			c.log = l
		}
	}
}

// WithEventHandler sets the function every [Event] is delivered to. Events
// are delivered one at a time, in the order they occurred, on a goroutine
// of the master's own: the handler may call the master (SDO transfers, NMT
// commands). It may call [Master.Close], which then does not wait for the
// goroutine the handler runs on: the events still queued are delivered
// after the handler returns. Close on another goroutine waits for the
// handler at most one second (see there). A handler that does not return normally is
// logged with its stack, and the next event is delivered. A slow handler
// delays later events, never the services. Events driven by bus frames (EventBootUp,
// EventStateChange, EventEMCY) wait in a bounded queue ([WithEventQueue]):
// when it is full the oldest of them is dropped and counted in
// [Stats].EventsDropped. The results of the master's own processes (boot,
// network boot, LSS) and the supervision events (heartbeat and guarding
// loss and resumption, node error) wait in a queue of their own of the
// same size. A node's supervision events are coalesced there: one that
// arrives while an earlier one of the same node and kind (heartbeat,
// guarding, node error) still waits replaces it, so the handler gets the
// latest, and the replaced one is counted in EventsDropped; when that
// queue is full its oldest event is dropped and counted too.
func WithEventHandler(h func(Event)) Option {
	return func(c *config) { c.handler = h }
}

// WithSecurityHandler sets a second handler, for the security-relevant
// facts among the events: a boot procedure or network boot-up that failed
// because the device is not the expected one (EventBootFailed,
// EventNetworkBootFailed with an Err wrapping [ErrIdentity]), and a
// node-ID given to a device (EventLSSAssigned). They have a goroutine and
// a queue of their own, so neither a flood of other events nor an event
// handler that blocks keeps them from h: at most 256 wait; when the queue
// is full the oldest is dropped, counted in [Stats].SecurityEventsDropped
// and reported in the next one delivered (Event.LostBefore). The handler
// of [WithEventHandler] gets them too, on another goroutine: a function
// set for both is called concurrently. h may call the master, and
// [Master.Close], which on another goroutine waits for h at most one
// second. A handler that does not return normally is logged, and the next
// fact is delivered.
func WithSecurityHandler(h func(Event)) Option {
	return func(c *config) { c.security = h }
}

// WithEventQueue sets how many bus-driven events (EventBootUp,
// EventStateChange, EventEMCY), and how many other events, the master
// holds for an event handler that does not keep up; n <= 0 means
// [DefaultEventQueue]. When a queue is full its oldest event is dropped,
// so that the master's memory stays bounded ([WithEventHandler]).
func WithEventQueue(n int) Option {
	return func(c *config) { c.eventQueue = n }
}

// WithSDOOptions sets the options of the SDO clients [Master.SDO] creates
// (timeout, retries, block mode...).
func WithSDOOptions(opts ...sdo.ClientOption) Option {
	return func(c *config) { c.sdoOpts = append(c.sdoOpts, opts...) }
}

// WithScanOptions sets the options of the SDO clients [Master.Scan] uses
// (default: a 100 ms timeout, so that absent nodes are passed quickly).
func WithScanOptions(opts ...sdo.ClientOption) Option {
	return func(c *config) { c.scanOpts = append(c.scanOpts, opts...) }
}

// WithScanParallelism sets how many nodes [Master.Scan] queries at once
// (default 16).
func WithScanParallelism(n int) Option {
	return func(c *config) { c.parallel = n }
}

// WithHeartbeat makes the master produce a heartbeat as node id every
// period (state Operational), for nodes that supervise the master with
// 0x1016.
func WithHeartbeat(id canopen.NodeID, period time.Duration) Option {
	return func(c *config) { c.id, c.hbPeriod = id, period }
}

// WithDictionary makes the master a CANopen device of its own, built from
// d with package node (its node-ID is d's): the master then has an SDO
// server, a heartbeat producer (0x1017) and the other services of its
// dictionary, and is a CiA 302 manager driven by the objects of d (see
// [AddManagerObjects] and the package documentation): with bit 0 of the
// NMT start-up 0x1F80 set, every boot-up of the master's node (at Start
// and after its resets) runs the network boot-up of CiA 302-2 over the
// slaves of 0x1F81, configuring them from their concise DCFs (0x1F22).
// opts are passed to node.New (e.g. node.WithStore); the master sets the
// node's state handler (the node's state changes are reported as
// EventStateChange events of its node-ID) and leaves out its heartbeat
// consumer (the master supervises the slaves of 0x1016 itself).
// [WithHeartbeat] cannot be combined with it (0x1017 sets the
// heartbeat).
func WithDictionary(d *od.Dictionary, opts ...node.Option) Option {
	return func(c *config) { c.dict, c.nodeOpts = d, opts }
}

// WithBootTiming sets the times of the CiA 302 boot-up and of
// [Master.DownloadProgram]; zero fields keep their defaults.
func WithBootTiming(t BootTiming) Option {
	return func(c *config) { c.timing = t }
}

// WithStoreAfterConfigure makes the CiA 302 boot-up ask a slave to save
// its parameters (0x1010 sub-index group, see [Master.StoreParameters])
// after a concise DCF was written to it, so that the configuration
// survives the slave's restart; with the configuration date and time in
// the concise DCF (0x1020) and in 0x1F26/0x1F27, the next boot-up then
// skips the configuration. 0 (the default) asks for nothing.
func WithStoreAfterConfigure(group uint8) Option {
	return func(c *config) { c.storeGroup = group }
}

// WithFD makes the master a CANopen FD manager (CiA 1301), with bit rate
// switching when brs is true: NMT commands, its heartbeat and SYNC are
// sent in CAN FD frames, the heartbeat and emergency consumers accept CAN
// FD frames (emergencies of 20 bytes are reported with emcy.Event.FD),
// and every procedure that reads or writes a node's dictionary (scan,
// configuration, boot procedures, the CiA 302 boot-up, program download,
// remote PDO configuration, CiA 402) uses the master's USDO client
// ([Master.USDO]) instead of SDO, since CANopen FD devices serve the USDO
// in place of the SDO. [Master.SDO] still returns classical SDO clients
// (for classical devices on the same network). TIME stays classical. With
// [WithDictionary] the master's own node runs in CANopen FD mode as well
// (node.WithFD).
func WithFD(brs bool) Option {
	return func(c *config) { c.fd, c.brs = true, brs }
}

// WithUSDOClient gives the master a USDO client ([Master.USDO]) with
// node-ID id (its requests go out on 600h + id), with options (timeout,
// processing time unit...). [WithFD] creates one without this option, with
// the node-ID of [WithDictionary], else that of [WithHeartbeat], else
// 127.
func WithUSDOClient(id canopen.NodeID, opts ...usdo.Option) Option {
	return func(c *config) { c.usdoOn, c.usdoID, c.usdoOpts = true, id, append(c.usdoOpts, opts...) }
}

// WithLSSOptions sets the options of the master's LSS master
// ([Master.LSS]): timeouts, retries, inhibit time, Fastscan window.
func WithLSSOptions(opts ...lss.MasterOption) Option {
	return func(c *config) { c.lssOpts = append(c.lssOpts, opts...) }
}

// WithLSSBoot adds the LSS step to the CiA 302 network boot-up
// ([WithDictionary]): before the slaves are reset, the master lists the
// unconfigured devices with LSS Fastscan (options o) and gives each the
// node-ID of the slave of the network list (0x1F81) whose expected
// identity (vendor 0x1F85, product 0x1F86, revision 0x1F87, serial
// 0x1F88; zero values are not compared, at least one must be set) it
// matches, unless that node-ID is assigned already; the devices then
// apply it (reset communication) and boot. The Fastscan is repeated (up
// to 4 rounds) while a round assigns node-IDs, since a lost frame can hide
// a device. A device that matches no slave, or more than one, keeps no
// node-ID (the master logs it); node-IDs already used by configured
// devices are not checked. Each assignment
// is reported as an EventLSSAssigned.
func WithLSSBoot(o lss.FastscanOptions) Option {
	return func(c *config) { c.lssBoot, c.lssFS = true, o }
}

// Master is a CANopen network manager: NMT commands, heartbeat supervision,
// emergency reception, SDO clients for every node, scanning, node
// configuration, the boot procedure, remote PDOs, SYNC and TIME
// production and CiA 402 drive control. See the package documentation.
type Master struct {
	bus canopen.Bus
	cfg config
	log *slog.Logger

	nmt    *nmt.Master
	hb     *nmt.HeartbeatConsumer
	em     *emcy.Consumer
	syncP  *syncobj.Producer
	timeP  *timestamp.Producer
	hbProd *nmt.HeartbeatProducer
	disp   *dispatcher
	// security is the queue of WithSecurityHandler, or nil.
	security *deliver.Queue[Event]
	mgr      *manager // CiA 302 manager of WithDictionary, or nil
	lssM     *lss.Master
	usdoC    *usdo.Client // WithFD or WithUSDOClient, or nil

	lcMu    sync.Mutex
	started bool
	closed  atomic.Bool // written under lcMu; read without it (isClosed)

	mu      sync.Mutex
	clients map[canopen.NodeID]*sdo.Client
	closers []closer
	// closing holds the clients and listeners once the master is closed:
	// every Close waits for them.
	closing []closer
	boots   map[canopen.NodeID]*BootConfig
	running map[canopen.NodeID]context.CancelFunc
	bootCtx context.Context
	stopAll context.CancelFunc
	wg      sync.WaitGroup
}

type closer interface{ Close() error }

// New returns a master on bus. It does nothing on the bus until
// [Master.Start], except that NMT commands and SDO transfers work at once.
func New(bus canopen.Bus, opts ...Option) (*Master, error) {
	if bus == nil {
		return nil, errors.New("master: New needs a bus")
	}
	c := config{log: slog.New(slog.DiscardHandler), parallel: 16}
	for _, o := range opts {
		o(&c)
	}
	c.log = callback.Logger(c.log)
	if c.parallel < 1 {
		c.parallel = 1
	}
	c.timing = c.timing.withDefaults()
	if c.dict != nil && c.hbPeriod > 0 {
		return nil, errors.New("master: WithHeartbeat and WithDictionary exclude each other (set 0x1017)")
	}
	m := &Master{
		bus: bus, cfg: c, log: c.log,
		clients: map[canopen.NodeID]*sdo.Client{},
		boots:   map[canopen.NodeID]*BootConfig{},
		running: map[canopen.NodeID]context.CancelFunc{},
	}
	m.bootCtx, m.stopAll = context.WithCancel(context.Background())
	m.disp = newDispatcher(c.handler, c.eventQueue, m.log)
	if h := c.security; h != nil {
		m.security = deliver.New("security handler", securityQueue, m.log, func(ev Event, lost uint64) {
			ev.LostBefore = lost
			h(ev)
		})
	}
	nopts := []nmt.Option{nmt.WithLogger(m.log)}
	eopts := []emcy.Option{emcy.WithLogger(m.log), emcy.WithHandler(m.onEMCY)}
	sopts := []syncobj.Option{syncobj.WithLogger(m.log)}
	if c.fd {
		nopts = append(nopts, nmt.WithFD(c.brs))
		eopts = append(eopts, emcy.WithFD(c.brs))
		sopts = append(sopts, syncobj.WithFD(c.brs))
		c.nodeOpts = append(c.nodeOpts, node.WithFD(c.brs))
		m.cfg.nodeOpts = c.nodeOpts
	}
	m.nmt = nmt.NewMaster(bus, nopts...)
	m.lssM = lss.NewMaster(bus, append([]lss.MasterOption{lss.WithLogger(m.log)}, c.lssOpts...)...)
	var err error
	if m.hb, err = nmt.NewHeartbeatConsumer(bus, append(nopts, nmt.WithHeartbeatHandler(m.onHeartbeat))...); err != nil {
		return nil, err
	}
	m.em = emcy.NewConsumer(bus, eopts...)
	if m.syncP, err = syncobj.NewProducer(bus, sopts...); err != nil {
		return nil, err
	}
	if m.timeP, err = timestamp.NewProducer(bus, timestamp.WithLogger(m.log)); err != nil {
		return nil, err
	}
	if c.hbPeriod > 0 {
		op := func() canopen.NMTState { return canopen.StateOperational }
		if m.hbProd, err = nmt.NewHeartbeatProducer(bus, c.id, op, append(nopts, nmt.WithHeartbeatPeriod(c.hbPeriod))...); err != nil {
			return nil, err
		}
	}
	if c.dict != nil {
		if m.mgr, err = newManager(m, c.dict, c.nodeOpts); err != nil {
			_ = m.hb.Close()
			_ = m.em.Close()
			_ = m.syncP.Close()
			_ = m.timeP.Close()
			return nil, err
		}
	}
	if err := m.newUSDO(); err != nil {
		if m.mgr != nil {
			m.mgr.close()
		}
		_ = m.hb.Close()
		_ = m.em.Close()
		_ = m.syncP.Close()
		_ = m.timeP.Close()
		return nil, err
	}
	return m, nil
}

// newUSDO creates and starts the USDO client of WithFD or WithUSDOClient.
func (m *Master) newUSDO() error {
	c := m.cfg
	if !c.fd && !c.usdoOn {
		return nil
	}
	id := c.usdoID
	switch {
	case id != 0:
	case c.dict != nil && c.dict.NodeID().Valid():
		id = c.dict.NodeID()
	case c.id.Valid():
		id = c.id
	default:
		id = canopen.MaxNodeID
	}
	opts := append([]usdo.Option{usdo.WithLogger(m.log), usdo.WithBRS(c.brs)}, c.usdoOpts...)
	uc, err := usdo.NewClient(m.bus, id, opts...)
	if err != nil {
		return fmt.Errorf("master: USDO client: %w", err)
	}
	if err := uc.Start(); err != nil {
		return fmt.Errorf("master: USDO client: %w", err)
	}
	m.usdoC = uc
	return nil
}

// ErrNoUSDO reports a USDO request on a master without a USDO client
// ([WithFD], [WithUSDOClient]).
var ErrNoUSDO = errors.New("master: no USDO client (WithFD or WithUSDOClient)")

// USDO returns the master's USDO client (CANopen FD, package usdo) of
// [WithFD] or [WithUSDOClient]: one client addresses every server (a node,
// a group, all), several transfers at once. It fails with [ErrNoUSDO]
// without those options and with canopen.ErrClosed after Close.
func (m *Master) USDO() (*usdo.Client, error) {
	if m.isClosed() {
		return nil, canopen.ErrClosed
	}
	if m.usdoC == nil {
		return nil, ErrNoUSDO
	}
	return m.usdoC, nil
}

// LSS returns the master's LSS master (CiA 305, package lss), started and
// closed with the master: Fastscan, node-ID assignment (AssignAll), bit
// timing. Its services need [Master.Start].
func (m *Master) LSS() *lss.Master { return m.lssM }

// Start starts the heartbeat consumer, the emergency consumer, the event
// delivery, the SYNC and TIME producers and the master's heartbeat.
func (m *Master) Start() error {
	m.lcMu.Lock()
	defer m.lcMu.Unlock()
	switch {
	case m.closed.Load():
		return canopen.ErrClosed
	case m.started:
		return fmt.Errorf("master: %w: already started", canopen.ErrBusy)
	}
	m.started = true
	go m.disp.run()
	svcs := []interface{ Start() error }{m.hb, m.em, m.syncP, m.timeP, m.lssM}
	if m.hbProd != nil {
		svcs = append(svcs, m.hbProd)
	}
	if m.mgr != nil {
		// Last: the node's boot-up starts the network boot-up.
		svcs = append(svcs, m.mgr)
	}
	for _, s := range svcs {
		if err := s.Start(); err != nil {
			m.lcMu.Unlock()
			_ = m.Close()
			m.lcMu.Lock()
			return err
		}
	}
	return nil
}

// Close stops the services, the boot procedures in progress, the remote
// PDO listeners and the SDO clients, and waits for them. Queued events are
// delivered before it returns, within one second: then the events still
// queued are discarded (Stats.EventsDropped) and a handler still running
// is abandoned (Stats.HandlerAbandoned). Operations in progress end with
// [canopen.ErrClosed], and operations started afterwards fail with it.
// Close is safe to call more than once and from several goroutines: every
// call returns only when the master has stopped. Called from the event
// handler, or from a handler of one of the master's services, it does not
// wait for the goroutine that handler runs on.
func (m *Master) Close() error {
	m.lcMu.Lock()
	m.closed.Store(true)
	started := m.started
	m.lcMu.Unlock()
	// The heartbeat consumer starts boot procedures: close it first.
	_ = m.hb.Close()
	_ = m.lssM.Close()
	_ = m.em.Close()
	if m.hbProd != nil {
		_ = m.hbProd.Close()
	}
	if m.mgr != nil {
		m.mgr.close()
	}
	m.mu.Lock()
	m.stopAll()
	m.mu.Unlock()
	m.wg.Wait()
	_ = m.syncP.Close()
	_ = m.timeP.Close()
	m.mu.Lock()
	m.closing = append(m.closing, m.closers...)
	for _, c := range m.clients {
		m.closing = append(m.closing, c)
	}
	m.closers = nil
	m.clients = map[canopen.NodeID]*sdo.Client{}
	cl := m.closing
	m.mu.Unlock()
	for _, c := range cl {
		_ = c.Close()
	}
	if m.usdoC != nil {
		_ = m.usdoC.Close()
	}
	if started {
		m.closeEvents()
	}
	return nil
}

// isClosed takes no lock: it is called with mu held, while Start holds
// lcMu and can wait for mu (the local node's boot-up starts boot procedures
// through goBoot).
func (m *Master) isClosed() bool { return m.closed.Load() }

// track registers a service to close with the master; it closes it at
// once when the master is closed.
func (m *Master) track(c closer) error {
	m.mu.Lock()
	if m.isClosed() {
		m.mu.Unlock()
		_ = c.Close()
		return canopen.ErrClosed
	}
	m.closers = append(m.closers, c)
	m.mu.Unlock()
	return nil
}

// onHeartbeat turns heartbeat consumer events into master events and
// starts the boot procedure of a node that booted.
func (m *Master) onHeartbeat(ev nmt.HeartbeatEvent) {
	e := Event{Node: ev.Node, State: ev.State, Previous: ev.Previous, Time: ev.Time}
	switch ev.Kind {
	case nmt.EventBootUp:
		e.Kind = EventBootUp
	case nmt.EventStateChange:
		e.Kind = EventStateChange
	case nmt.EventTimeout:
		e.Kind = EventHeartbeatLost
	case nmt.EventResumed:
		e.Kind = EventHeartbeatResumed
	default:
		return
	}
	m.report(e)
	switch {
	case ev.Kind == nmt.EventBootUp:
		m.bootUp(ev.Node, ev.Time)
	case ev.Kind == nmt.EventTimeout && m.mgr != nil:
		m.mgr.nodeError(ev.Node)
	}
}

// goBoot runs f on a goroutine of the master's (waited for by Close) with
// the master's background context; it returns false after Close.
func (m *Master) goBoot(f func(ctx context.Context)) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.bootCtx.Err() != nil {
		return false
	}
	m.wg.Go(func() {
		f(m.bootCtx)
	})
	return true
}

func (m *Master) onEMCY(ev emcy.Event) {
	m.report(Event{Kind: EventEMCY, Node: ev.Node, EMCY: &ev, Time: ev.Time})
}

// NMT sends an NMT command to a node, or to all nodes with node-ID 0.
// After Close it fails with [canopen.ErrClosed].
func (m *Master) NMT(ctx context.Context, node canopen.NodeID, cmd canopen.NMTCommand) error {
	if m.isClosed() {
		return canopen.ErrClosed
	}
	return m.nmt.Send(ctx, node, cmd)
}

// errClosed is the error of an operation that was in progress when the
// master was closed: it matches [canopen.ErrClosed] and, as such an
// operation ended before, context.Canceled.
var errClosed = fmt.Errorf("%w (%w)", canopen.ErrClosed, context.Canceled)

// closedBus is the bus of what the master hands out and cannot close (a
// PDO sender): it sends nothing once the master is closed.
type closedBus struct {
	canopen.Bus
	m *Master
}

func (b closedBus) Send(ctx context.Context, f *canbus.Frame) error {
	if b.m.isClosed() {
		return canopen.ErrClosed
	}
	return b.Bus.Send(ctx, f)
}

// StartNode sends NMT start (enter Operational) to a node (0: all).
func (m *Master) StartNode(ctx context.Context, node canopen.NodeID) error {
	return m.NMT(ctx, node, canopen.NMTStart)
}

// StopNode sends NMT stop (enter Stopped) to a node (0: all).
func (m *Master) StopNode(ctx context.Context, node canopen.NodeID) error {
	return m.NMT(ctx, node, canopen.NMTStop)
}

// PreOperational sends NMT enter pre-operational to a node (0: all).
func (m *Master) PreOperational(ctx context.Context, node canopen.NodeID) error {
	return m.NMT(ctx, node, canopen.NMTEnterPreOperational)
}

// ResetNode sends NMT reset node to a node (0: all).
func (m *Master) ResetNode(ctx context.Context, node canopen.NodeID) error {
	return m.NMT(ctx, node, canopen.NMTResetNode)
}

// ResetCommunication sends NMT reset communication to a node (0: all).
func (m *Master) ResetCommunication(ctx context.Context, node canopen.NodeID) error {
	return m.NMT(ctx, node, canopen.NMTResetCommunication)
}

// Monitor supervises a node's heartbeat with a consumer heartbeat time (at
// least the node's producer time plus a margin); 0 ends the supervision.
// The node's state is tracked whether supervised or not.
func (m *Master) Monitor(node canopen.NodeID, timeout time.Duration) error {
	return m.hb.Monitor(node, timeout)
}

// State returns a node's NMT state as its last heartbeat or boot-up
// reported it: Unknown before any and after a loss.
func (m *Master) State(node canopen.NodeID) canopen.NMTState { return m.hb.State(node) }

// Status returns what the heartbeat consumer knows of a node.
func (m *Master) Status(node canopen.NodeID) nmt.NodeStatus { return m.hb.Status(node) }

// Nodes returns the status of every node heard or supervised.
func (m *Master) Nodes() []nmt.NodeStatus { return m.hb.Nodes() }

// WaitState waits until a node reports a state by heartbeat (at once when
// it is the current one).
func (m *Master) WaitState(ctx context.Context, node canopen.NodeID, st canopen.NMTState) error {
	return m.hb.WaitState(ctx, node, st)
}

// WaitBootUp waits for a boot-up message of a node received at or after
// since (take it before sending the reset).
func (m *Master) WaitBootUp(ctx context.Context, node canopen.NodeID, since time.Time) error {
	return m.hb.WaitBootUp(ctx, node, since)
}

// LastEMCY returns the last emergency message of a node.
func (m *Master) LastEMCY(node canopen.NodeID) (emcy.Event, bool) { return m.em.Last(node) }

// SDO returns the SDO client of a node (default COB-IDs 0x600/0x580 +
// node-ID), created on first use with the options of [WithSDOOptions] and
// kept until Close. A client serialises its transfers; clients of
// different nodes work in parallel.
func (m *Master) SDO(node canopen.NodeID) (*sdo.Client, error) {
	if err := node.Check(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.isClosed() {
		return nil, canopen.ErrClosed
	}
	if c := m.clients[node]; c != nil {
		return c, nil
	}
	opts := append([]sdo.ClientOption{sdo.WithLogger(m.log)}, m.cfg.sdoOpts...)
	c, err := sdo.NewClient(m.bus, node, opts...)
	if err != nil {
		return nil, err
	}
	m.clients[node] = c
	return c, nil
}

// SYNC returns the master's SYNC producer (COB-ID 0x080): set a period
// ([syncobj.Producer.SetPeriod]) to produce SYNC cyclically, or send one
// with [syncobj.Producer.Send].
func (m *Master) SYNC() *syncobj.Producer { return m.syncP }

// TIME returns the master's TIME producer (COB-ID 0x100), which sends the
// time on [timestamp.Producer.Send].
func (m *Master) TIME() *timestamp.Producer { return m.timeP }

// Stats is a snapshot of the master's counters.
type Stats struct {
	NMT       nmt.MasterStats                    `json:"nmt"`
	Heartbeat nmt.HeartbeatConsumerStats         `json:"heartbeat"`
	EMCY      emcy.ConsumerStats                 `json:"emcy"`
	SYNC      syncobj.ProducerStats              `json:"sync"`
	TIME      timestamp.ProducerStats            `json:"time"`
	SDO       map[canopen.NodeID]sdo.ClientStats `json:"sdo"`
	LSS       lss.MasterStats                    `json:"lss"`
	USDO      usdo.ClientStats                   `json:"usdo"` // WithFD or WithUSDOClient
	// EventsDropped counts events dropped from a full event queue of a
	// handler that did not keep up ([WithEventQueue]), and supervision
	// events replaced by a later one of the same node and kind
	// ([WithEventHandler]).
	EventsDropped uint64 `json:"eventsDropped"`
	// SecurityEventsDropped counts the facts the handler of
	// [WithSecurityHandler] did not get: dropped from its full queue, or
	// still queued when Close gave up.
	SecurityEventsDropped uint64 `json:"securityEventsDropped"`
	// HandlerAbandoned counts event handlers still running when Close
	// returned ([Master.Close]).
	HandlerAbandoned uint64 `json:"handlerAbandoned"`
}

// Stats returns a snapshot of the counters.
func (m *Master) Stats() Stats {
	s := Stats{
		NMT: m.nmt.Stats(), Heartbeat: m.hb.Stats(), EMCY: m.em.Stats(),
		SYNC: m.syncP.Stats(), TIME: m.timeP.Stats(), SDO: map[canopen.NodeID]sdo.ClientStats{},
		LSS: m.lssM.Stats(), EventsDropped: m.disp.droppedEvents(), HandlerAbandoned: m.disp.abandonedHandlers(),
	}
	q := m.security.Stats()
	s.SecurityEventsDropped = q.Dropped + q.Discarded
	s.HandlerAbandoned += q.Abandoned
	if m.usdoC != nil {
		s.USDO = m.usdoC.Stats()
	}
	m.mu.Lock()
	for n, c := range m.clients {
		s.SDO[n] = c.Stats()
	}
	m.mu.Unlock()
	return s
}
