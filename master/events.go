// SPDX-License-Identifier: MIT

package master

import (
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/emcy"
	"github.com/otfabric/go-canopen/internal/callback"
	"github.com/otfabric/go-canopen/internal/goid"
	"github.com/otfabric/go-canopen/lss"
)

// EventKind is the kind of an [Event].
type EventKind uint8

// Event kinds.
const (
	// EventBootUp: a node sent its boot-up message.
	EventBootUp EventKind = iota + 1
	// EventStateChange: a node's heartbeat reports another state.
	EventStateChange
	// EventHeartbeatLost: a supervised node's heartbeat timed out
	// (reported once per loss).
	EventHeartbeatLost
	// EventHeartbeatResumed: a lost node is heard again.
	EventHeartbeatResumed
	// EventEMCY: a node sent an emergency message (EMCY is set).
	EventEMCY
	// EventBootDone: the boot procedure of a node succeeded.
	EventBootDone
	// EventBootFailed: the boot procedure of a node failed (Err says why;
	// for the CiA 302 boot slave process Status is the error status and
	// Err a *BootError).
	EventBootFailed
	// EventNetworkBootDone: the CiA 302 network boot-up ended, every
	// mandatory slave booted (Node is the master's node-ID).
	EventNetworkBootDone
	// EventNetworkBootFailed: the CiA 302 network boot-up halted because
	// the boot slave process of a mandatory slave (Node) failed; Err is
	// its *BootError.
	EventNetworkBootFailed
	// EventGuardingLost: a node guarded by the CiA 302 manager did not
	// answer (node guarding event).
	EventGuardingLost
	// EventGuardingResumed: a lost guarded node answers again.
	EventGuardingResumed
	// EventNodeError: the CiA 302 manager reacted to the error control
	// event of a slave of the network list (Err says how: reset node,
	// reset all nodes, stop all nodes).
	EventNodeError
	// EventLSSAssigned: the LSS step of the CiA 302 network boot-up
	// ([WithLSSBoot]) gave an unconfigured device the node-ID Node (LSS
	// holds the device's address and the node-ID).
	EventLSSAssigned
)

// String names the event kind.
func (k EventKind) String() string {
	switch k {
	case EventBootUp:
		return "boot-up"
	case EventStateChange:
		return "state-change"
	case EventHeartbeatLost:
		return "heartbeat-lost"
	case EventHeartbeatResumed:
		return "heartbeat-resumed"
	case EventEMCY:
		return "emcy"
	case EventBootDone:
		return "boot-done"
	case EventBootFailed:
		return "boot-failed"
	case EventNetworkBootDone:
		return "network-boot-done"
	case EventNetworkBootFailed:
		return "network-boot-failed"
	case EventGuardingLost:
		return "guarding-lost"
	case EventGuardingResumed:
		return "guarding-resumed"
	case EventNodeError:
		return "node-error"
	case EventLSSAssigned:
		return "lss-assigned"
	}
	return fmt.Sprintf("EventKind(%d)", uint8(k))
}

// Event is something the master observed on the network.
type Event struct {
	Kind EventKind
	Node canopen.NodeID
	// State is the node's NMT state after the event and Previous the one
	// before it (heartbeat events); Unknown after a loss.
	State, Previous canopen.NMTState
	// EMCY is the emergency message of an EventEMCY.
	EMCY *emcy.Event
	// Err is the failure of an EventBootFailed or EventNetworkBootFailed
	// and the reaction of an EventNodeError.
	Err error
	// Status is the result of a CiA 302 boot slave process
	// (EventBootDone, EventBootFailed, EventNetworkBootFailed).
	Status BootStatus
	// LSS is the assignment of an EventLSSAssigned.
	LSS  *lss.Assignment
	Time time.Time
	// LostBefore is how many events the handler did not get since the
	// event before this one: dropped from its full queue, or replaced by
	// a later one ([WithEventHandler], [WithSecurityHandler]).
	LostBefore uint64
}

// String formats the event for logs.
func (e Event) String() string {
	switch e.Kind {
	case EventEMCY:
		return fmt.Sprintf("node %d %s: %s", e.Node, e.Kind, e.EMCY.Message)
	case EventBootFailed, EventNetworkBootFailed, EventNodeError:
		return fmt.Sprintf("node %d %s: %v", e.Node, e.Kind, e.Err)
	case EventStateChange:
		return fmt.Sprintf("node %d %s: %s -> %s", e.Node, e.Kind, e.Previous, e.State)
	case EventLSSAssigned:
		return fmt.Sprintf("node %d %s: %s", e.Node, e.Kind, e.LSS.Address)
	default: // no special case
	}
	return fmt.Sprintf("node %d %s", e.Node, e.Kind)
}

// DefaultEventQueue is the number of bus-driven events ([lossy]) the
// master holds for a handler that does not keep up, without
// [WithEventQueue], and the number of the other events.
const DefaultEventQueue = 4096

// lossy reports whether events of kind k come straight from frames on the
// bus, at a rate a device (or a flood) sets: boot-up, state change and
// EMCY. The others report the master's own processes or a node's
// supervision; they wait in a queue of their own, also bounded.
func lossy(k EventKind) bool {
	switch k {
	case EventBootUp, EventStateChange, EventEMCY:
		return true
	default: // results of the master's processes and timeouts
	}
	return false
}

// securityQueue is how many events wait at most for the handler of
// WithSecurityHandler.
const securityQueue = 256

// securityFact reports whether ev is one of the facts WithSecurityHandler
// reports: a device that is not the expected one, and a node-ID given to a
// device.
func securityFact(ev Event) bool {
	switch ev.Kind {
	case EventBootFailed, EventNetworkBootFailed:
		return errors.Is(ev.Err, ErrIdentity)
	case EventLSSAssigned:
		return true
	default:
	}
	return false
}

// report delivers ev to the handlers: a security fact to the security
// handler too, through a queue of its own.
func (m *Master) report(ev Event) {
	if ev.Time.IsZero() {
		ev.Time = time.Now()
	}
	if m.security != nil && securityFact(ev) {
		m.security.Push(ev)
	}
	m.disp.push(ev)
}

// closeEvents closes the queues of both handlers, in parallel: it waits at
// most closeTimeout for each.
func (m *Master) closeEvents() {
	if m.security == nil {
		m.disp.close()
		return
	}
	if m.security.Owns() {
		// The security handler closes the master: its queue ends with it.
		m.security.Close(closeTimeout)
		m.disp.close()
		return
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.security.Close(closeTimeout)
	}()
	m.disp.close()
	<-done
}

// supervisionKey names the supervision of one node whose events are
// coalesced: its heartbeat (lost, resumed), its guarding (lost, resumed),
// or the manager's error reaction to it.
type supervisionKey struct {
	node   canopen.NodeID
	family uint8
}

// supervision returns the key of an event that reports a node's
// supervision; ok is false for other events.
func supervision(ev Event) (k supervisionKey, ok bool) {
	switch ev.Kind {
	case EventHeartbeatLost, EventHeartbeatResumed:
		return supervisionKey{ev.Node, 1}, true
	case EventGuardingLost, EventGuardingResumed:
		return supervisionKey{ev.Node, 2}, true
	case EventNodeError:
		return supervisionKey{ev.Node, 3}, true
	default: // the results of the master's processes
	}
	return supervisionKey{}, false
}

// queued is an event with its place in the order of all events.
type queued struct {
	seq uint64
	ev  Event
}

// dispatcher delivers events to the handler in order on its own
// goroutine, so that services never wait for the handler and the handler
// may call the master (SDO transfers, NMT). Bus-driven events ([lossy])
// wait in a queue of at most max, which drops its oldest when full; the
// others wait in a queue of their own, also of at most max. In that
// queue a node's supervision events are coalesced: a new one replaces the
// one of the same node and kind still waiting (heartbeat, guarding, node
// error), so the handler gets the latest; the replaced one counts as
// dropped. The two queues are merged back into the order the events
// occurred in.
type dispatcher struct {
	h       func(Event)
	log     *slog.Logger
	runID   atomic.Uint64 // identifier of the goroutine of run
	max     int
	mu      sync.Mutex
	cond    *sync.Cond
	q       []queued                  // not lossy, at most max
	lq      []queued                  // lossy, at most max
	waiting map[supervisionKey]uint64 // the seq of the supervision event of a key in q
	seq     uint64
	dropped uint64
	told    uint64 // dropped, as the last event delivered reported it
	stop    bool
	cut     bool // deliver nothing more: close gave up waiting
	calling bool // the handler runs
	// abandoned counts handlers still running when close gave up.
	abandoned uint64
	done      chan struct{}
}

// closeTimeout is how long close waits for the queued events.
const closeTimeout = time.Second

func newDispatcher(h func(Event), maxLossy int, log *slog.Logger) *dispatcher {
	if maxLossy <= 0 {
		maxLossy = DefaultEventQueue
	}
	d := &dispatcher{h: h, log: log, max: maxLossy, waiting: map[supervisionKey]uint64{}, done: make(chan struct{})}
	d.cond = sync.NewCond(&d.mu)
	return d
}

func (d *dispatcher) run() {
	defer close(d.done)
	d.runID.Store(goid.ID())
	for {
		d.mu.Lock()
		for len(d.q) == 0 && len(d.lq) == 0 && !d.stop {
			d.cond.Wait()
		}
		var ev Event
		ok := false
		if !d.cut {
			if ev, ok = d.nextLocked(); ok {
				ev.LostBefore, d.told = d.dropped-d.told, d.dropped
			}
		}
		d.calling = ok && d.h != nil
		d.mu.Unlock()
		if !ok {
			return
		}
		if d.h != nil {
			callback.Do(d.log, "event handler", func() { d.h(ev) })
			d.mu.Lock()
			d.calling = false
			d.mu.Unlock()
		}
	}
}

// nextLocked removes the earliest queued event; ok is false when both
// queues are empty.
func (d *dispatcher) nextLocked() (ev Event, ok bool) {
	switch {
	case len(d.q) == 0 && len(d.lq) == 0:
		return Event{}, false
	case len(d.lq) == 0 || len(d.q) > 0 && d.q[0].seq < d.lq[0].seq:
		ev = d.q[0].ev
		d.forgetLocked(d.q[0])
		d.q[0] = queued{}
		d.q = d.q[1:]
	default:
		ev = d.lq[0].ev
		d.lq[0] = queued{}
		d.lq = d.lq[1:]
	}
	return ev, true
}

func (d *dispatcher) push(ev Event) {
	if ev.Time.IsZero() {
		ev.Time = time.Now()
	}
	d.mu.Lock()
	if !d.stop {
		d.seq++
		e := queued{seq: d.seq, ev: ev}
		if lossy(ev.Kind) {
			if len(d.lq) >= d.max {
				d.lq[0] = queued{}
				d.lq = d.lq[1:]
				d.dropped++
			}
			d.lq = append(d.lq, e)
		} else {
			d.queueLocked(e)
		}
	}
	d.mu.Unlock()
	d.cond.Signal()
}

// queueLocked queues an event that is not lossy: it replaces the
// supervision event of the same key still waiting, and when the queue is
// full the oldest is dropped. Either counts as dropped.
func (d *dispatcher) queueLocked(e queued) {
	k, sup := supervision(e.ev)
	if sup {
		if seq, ok := d.waiting[k]; ok {
			for i := range d.q {
				if d.q[i].seq == seq {
					d.q = append(d.q[:i], d.q[i+1:]...)
					d.dropped++
					break
				}
			}
		}
		d.waiting[k] = e.seq
	}
	if len(d.q) >= d.max {
		d.forgetLocked(d.q[0])
		d.q[0] = queued{}
		d.q = d.q[1:]
		d.dropped++
	}
	d.q = append(d.q, e)
}

// forgetLocked ends the waiting of e, leaving q.
func (d *dispatcher) forgetLocked(e queued) {
	if k, ok := supervision(e.ev); ok && d.waiting[k] == e.seq {
		delete(d.waiting, k)
	}
}

// droppedEvents returns the number of events dropped from a full queue or
// replaced by a later supervision event of the same node.
func (d *dispatcher) droppedEvents() uint64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.dropped
}

// close delivers the queued events, at most max of each queue, and
// stops; every call waits for that, at most closeTimeout: then the
// events still queued are discarded and a handler still running is
// abandoned, both counted. Called on the dispatcher's goroutine (the
// event handler closing the master) it does not wait: the queued events
// are delivered when the handler has returned.
func (d *dispatcher) close() {
	d.mu.Lock()
	d.stop = true
	d.mu.Unlock()
	d.cond.Broadcast()
	if id := goid.ID(); id != 0 && d.runID.Load() == id {
		return
	}
	t := time.NewTimer(closeTimeout)
	defer t.Stop()
	select {
	case <-d.done:
		return
	case <-t.C:
	}
	d.mu.Lock()
	if !d.cut {
		d.cut = true
		d.dropped += uint64(len(d.q) + len(d.lq))
		d.q, d.lq = nil, nil
		clear(d.waiting)
		if d.calling {
			d.abandoned++
		}
	}
	d.mu.Unlock()
}

// abandonedHandlers returns how many handlers close abandoned.
func (d *dispatcher) abandonedHandlers() uint64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.abandoned
}
