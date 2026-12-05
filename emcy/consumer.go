// SPDX-License-Identifier: MIT

package emcy

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/internal/deliver"
	"github.com/otfabric/go-canopen/internal/lifecycle"
)

// Event is an emergency message a [Consumer] received.
type Event struct {
	// Node is the producing node: the one given [WithProducer], or the
	// node-ID of a predefined identifier 0x081..0x0FF; 0 when unknown.
	Node  canopen.NodeID
	COBID canopen.COBID
	Message
	Time time.Time // the frame's receive timestamp, or the time it was processed
	// FD is the CANopen FD message (a consumer made [WithFD] receiving a
	// 20-byte CAN FD emergency); nil for a classical one. Message holds its
	// classical part. Every event a consumer hands out (to its handler,
	// from [Consumer.Last]) has an FD message of its own.
	FD *FDMessage `json:"fd,omitempty"`
	// LostBefore is the number of emergency messages the handler did not
	// get before this one: frames lost before the consumer received them
	// (the bus reports them with the next frame, canbus.Frame.LostBefore:
	// the subscription's full queue and the transport's drops, which may
	// include frames of other identifiers; their nodes are unknown), and
	// events dropped from the handler's full queue ([WithEventQueue]).
	// [Consumer.Last] returns each node's latest message received.
	LostBefore uint64 `json:"lostBefore,omitempty"`
}

// ConsumerStats counts what a [Consumer] did.
type ConsumerStats struct {
	Received uint64 `json:"received"` // emergency messages delivered
	Resets   uint64 `json:"resets"`   // of which error resets
	Invalid  uint64 `json:"invalid"`  // malformed frames
	// Dropped counts the frames lost before the consumer received them,
	// as the bus reports them (canbus.Frame.LostBefore): emergency
	// messages, and possibly frames of other identifiers the transport
	// dropped.
	Dropped uint64 `json:"dropped"`
	// EventsDropped counts the events the handler did not get: dropped
	// from its full queue, or still queued when Close gave up.
	EventsDropped uint64 `json:"eventsDropped"`
	// HandlerAbandoned counts handler calls still running when Close
	// returned.
	HandlerAbandoned uint64 `json:"handlerAbandoned"`
}

// Consumer receives emergency messages: by default those of every node on
// the predefined identifiers 0x081..0x0FF, or those of the producers
// given [WithProducer].
type Consumer struct {
	bus canopen.Bus
	cfg config
	lc  lifecycle.Service

	mu      sync.Mutex
	stats   ConsumerStats
	last    map[canopen.NodeID]Event
	subLost uint64 // frames lost since the last event handed out
	q       *deliver.Queue[Event]
}

// NewConsumer returns an emergency consumer. Options: [WithLogger],
// [WithHandler], [WithProducer], [WithFD], [WithFDLayout].
func NewConsumer(bus canopen.Bus, opts ...Option) *Consumer {
	c := &Consumer{bus: bus, cfg: newConfig(opts), last: map[canopen.NodeID]Event{}}
	if h := c.cfg.handler; h != nil {
		c.q = deliver.New("emcy handler", c.cfg.queueSize(), c.cfg.log, func(e Event, lost uint64) {
			e.LostBefore += lost
			h(e)
		})
	}
	return c
}

// Start subscribes to the emergency identifiers and starts delivering.
func (c *Consumer) Start() error {
	return c.lc.Start(func(context.Context) (func(context.Context), error) {
		var fs canbus.FilterSet
		if len(c.cfg.producers) == 0 {
			fs.Filters = []canbus.Filter{{ID: canopen.FuncEMCY, Mask: 0x780, Format: canbus.FormatStandard, Remote: canbus.RemoteDataOnly}}
		}
		for cob := range c.cfg.producers {
			flt := cob.Filter()
			flt.Remote = canbus.RemoteDataOnly
			fs.Filters = append(fs.Filters, flt)
		}
		sub, err := c.bus.Subscribe(canbus.WithFilters(fs), canbus.WithOverflow(canbus.DropOldest))
		if err != nil {
			return nil, fmt.Errorf("emcy: subscribe: %w", err)
		}
		return func(ctx context.Context) {
			defer func() { _ = sub.Close() }()
			for {
				f, err := sub.Receive(ctx)
				if err != nil {
					return
				}
				c.onFrame(&f)
			}
		}, nil
	})
}

// source returns the node and COB-ID of a frame, ok false when the frame
// is not an emergency message of interest.
func (c *Consumer) source(f *canbus.Frame) (canopen.NodeID, canopen.COBID, bool) {
	if len(c.cfg.producers) == 0 {
		if f.Flags&canbus.FlagExtended != 0 || f.ID&^0x7F != canopen.FuncEMCY || f.ID == canopen.FuncEMCY {
			return 0, 0, false
		}
		return canopen.NodeID(f.ID & 0x7F), canopen.COBID(f.ID), true
	}
	for cob, node := range c.cfg.producers {
		if cob.Matches(f) {
			return node, cob, true
		}
	}
	return 0, 0, false
}

func (c *Consumer) receive(f *canbus.Frame) {
	node, cob, ok := c.source(f)
	var (
		m   Message
		fd  *FDMessage
		err error
	)
	switch {
	case !ok:
	case c.cfg.fd:
		m, fd, err = ParseFDFrame(f, c.cfg.layout)
	default:
		m, err = ParseFrame(f)
	}
	c.mu.Lock()
	if !ok || err != nil {
		c.stats.Invalid++
		c.mu.Unlock()
		c.cfg.log.Debug("emcy invalid frame", "id", uint32(f.ID), "error", err)
		return
	}
	t := f.Timestamp
	if t.IsZero() {
		t = time.Now()
	}
	e := Event{Node: node, COBID: cob, Message: m, Time: t, FD: fd}
	c.stats.Received++
	if m.IsReset() {
		c.stats.Resets++
	}
	c.last[node] = e
	lost := c.subLost
	c.subLost = 0
	c.mu.Unlock()
	c.cfg.log.Info("emcy", "node", int(node), "message", m.String())
	if c.q != nil {
		ev := own(e)
		ev.LostBefore = lost
		c.q.Push(ev)
	}
}

// onFrame handles a received frame: the gap the bus reports before it,
// then the frame.
func (c *Consumer) onFrame(f *canbus.Frame) {
	c.countLost(f.LostBefore)
	c.receive(f)
}

// countLost counts the frames the bus lost before a received one (its
// LostBefore): they are announced with the next event.
func (c *Consumer) countLost(n uint64) {
	if n == 0 {
		return
	}
	c.mu.Lock()
	c.subLost += n
	c.stats.Dropped += n
	c.mu.Unlock()
}

// own returns e with a CANopen FD message of its own: the consumer keeps
// the one it decoded, and every event it hands out has a copy, so that a
// receiver that modifies its event changes no other.
func own(e Event) Event {
	if e.FD != nil {
		fd := *e.FD
		e.FD = &fd
	}
	return e
}

// Last returns the last emergency message received from a node. The
// event is the caller's own: its FD message is a copy.
func (c *Consumer) Last(node canopen.NodeID) (Event, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.last[node]
	return own(e), ok
}

// Close stops the consumer and waits for it. It is safe to call more
// than once and from several goroutines; called from the handler it does
// not wait for the goroutine the handler runs on.
func (c *Consumer) Close() error {
	c.lc.Close()
	if c.q != nil {
		c.q.Close(deliver.DefaultCloseTimeout)
	}
	return nil
}

// Stats returns the counters.
func (c *Consumer) Stats() ConsumerStats {
	c.mu.Lock()
	st := c.stats
	c.mu.Unlock()
	if c.q != nil {
		q := c.q.Stats()
		st.EventsDropped, st.HandlerAbandoned = q.Dropped+q.Discarded, q.Abandoned
	}
	return st
}
