// SPDX-License-Identifier: MIT

package node

import (
	"github.com/otfabric/go-canopen/cia402"
	"github.com/otfabric/go-canopen/internal/deliver"
	"github.com/otfabric/go-canopen/internal/sdoshare"
	"github.com/otfabric/go-canopen/nmt"
	"github.com/otfabric/go-canopen/timestamp"
)

// DefaultEventQueue is how many events wait at most for each handler of
// the application ([WithEventQueue]).
const DefaultEventQueue = 256

// driveEvent is a call of a drive handler of the application: an error
// code (transition false) or a transition.
type driveEvent struct {
	transition bool
	code       uint16
	from, to   cia402.State
	t          int
}

// appQueues hold the events for the application's handlers. The node's
// own reactions (emergencies, the error behaviour, the services' states)
// run on the services' goroutines; the application's handlers run on
// these queues' goroutines, so that a slow handler delays only the
// handler itself.
type appQueues struct {
	state *deliver.Queue[nmt.StateChange]
	hb    *deliver.Queue[nmt.HeartbeatEvent]
	tm    *deliver.Queue[timestamp.Event]
	cmd   *deliver.Queue[nmt.CommandEvent]
	drive *deliver.Queue[driveEvent]
}

// newAppQueues returns the queues of the handlers c configures.
func newAppQueues(c *config, dc *cia402.DriveConfig) appQueues {
	size := c.queue
	if size <= 0 {
		size = DefaultEventQueue
	}
	var q appQueues
	if h := c.onState; h != nil {
		q.state = deliver.New("state handler", size, c.log, func(ev nmt.StateChange, lost uint64) {
			ev.LostBefore += lost
			h(ev)
		})
	}
	if h := c.onHB; h != nil {
		q.hb = deliver.New("heartbeat handler", size, c.log, func(ev nmt.HeartbeatEvent, lost uint64) {
			ev.LostBefore += lost
			h(ev)
		})
	}
	if h := c.onTime; h != nil {
		q.tm = deliver.New("time handler", size, c.log, func(ev timestamp.Event, lost uint64) {
			ev.LostBefore += lost
			h(ev)
		})
	}
	if h := c.onCommand; h != nil {
		q.cmd = deliver.New("command handler", size, c.log, func(ev nmt.CommandEvent, lost uint64) {
			ev.LostBefore += lost
			h(ev)
		})
	}
	if dc != nil && (dc.OnError != nil || dc.OnTransition != nil) {
		onErr, onTr := dc.OnError, dc.OnTransition
		q.drive = deliver.New("drive handler", size, c.log, func(ev driveEvent, _ uint64) {
			switch {
			case ev.transition && onTr != nil:
				onTr(ev.from, ev.to, ev.t)
			case !ev.transition && onErr != nil:
				onErr(ev.code)
			}
		})
	}
	return q
}

// stats returns the sums of the counters of the queues of ordinary
// events; the command queue, which holds the decisions about NMT commands,
// counts its losses apart (Stats.CommandEventsDropped).
func (q *appQueues) stats() deliver.Stats {
	var s deliver.Stats
	add := func(x deliver.Stats) {
		s.Delivered += x.Delivered
		s.Dropped += x.Dropped
		s.Discarded += x.Discarded
		s.Abandoned += x.Abandoned
		s.Failed += x.Failed
	}
	// A queue that is not configured is nil and counts nothing.
	add(q.state.Stats())
	add(q.hb.Stats())
	add(q.tm.Stats())
	add(q.drive.Stats())
	return s
}

// close closes the queues: each waits at most
// deliver.DefaultCloseTimeout for its handler, in parallel with the queue
// of the SDO servers' events.
func (q *appQueues) close(sdoEvents *sdoshare.State) {
	deliver.CloseAll(0, q.state, q.hb, q.tm, q.cmd, q.drive, sdoEvents)
}
