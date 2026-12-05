// SPDX-License-Identifier: MIT

package nmt

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/otfabric/go-canopen"
)

// CommandRequest is an NMT command a [Slave] received for itself, which
// it asks its [Authorizer] about. It is a description: changing it
// changes nothing the slave does.
//
// NMT module control (COB-ID 0) carries no sender: any node on the bus
// can send it, and nothing in a CommandRequest is authenticated.
type CommandRequest struct {
	// ID identifies the command: unique among the commands every slave of
	// the process received, from 1. Its [CommandEvent] carries it.
	ID      uint64
	Command canopen.NMTCommand
	// Node is the node-ID the frame addressed: the slave's own, or 0 for
	// all nodes.
	Node canopen.NodeID
	// Time is the frame's receive timestamp (zero when the transport
	// gives none).
	Time time.Time
}

// An Authorizer decides an NMT command addressed to a [Slave] before the
// slave executes it: nil allows, an error refuses ([WithAuthorizer]).
type Authorizer func(ctx context.Context, cmd CommandRequest) error

// CommandEvent is the decision about an NMT command addressed to a
// [Slave] ([WithCommandHandler]): it reports that the command was
// decided, not that the state change or reset it asks for was done (the
// state handler reports that).
type CommandEvent struct {
	CommandRequest
	// Refused reports that the command is discarded; Err is what the
	// Authorizer returned (or wraps [canopen.ErrDecisionFailed] or
	// [canopen.ErrLateDecision]).
	Refused bool
	Err     error
	// LostBefore is the number of events the command handler did not get
	// before this one: dropped from a full queue ([WithEventQueue]).
	LostBefore uint64
}

// commandIDs numbers the commands of every slave of the process.
var commandIDs atomic.Uint64

// errSlaveOnly is the error of a constructor given an option that only a
// Slave uses.
var errSlaveOnly = errors.New("nmt: WithAuthorizer and WithCommandHandler apply to a Slave only")

// slaveOnly fails when c holds an option only a Slave uses.
func (c *config) slaveOnly() error {
	if c.authorize != nil || c.onCommand != nil {
		return errSlaveOnly
	}
	return nil
}

// WithAuthorizer makes a [Slave] ask a about every NMT command addressed
// to it (its node-ID or all nodes) before executing it: start, stop,
// enter pre-operational, reset node and reset communication. nil
// allows; an error refuses, and the slave discards the command: NMT has
// no response, so the master sees only that the state, reported by the
// heartbeat or node guarding, did not change. Commands for other nodes
// and malformed frames are not asked about (they are not executed).
//
// a is supplemental: it runs after the checks of CiA 301 (the frame, the
// addressed node-ID, an unconfigured node executing only resets) and can
// only refuse what they allow. It grants one command; the state a start
// grants lasts until the next command, local change or reset.
//
// a runs on a goroutine of its own while the slave's goroutine waits,
// at most the handler timeout ([WithHandlerTimeout], default
// [DefaultHandlerTimeout]): its context ends then, and at [Slave.Close].
// A decision that does not come in time refuses
// ([canopen.ErrLateDecision], SlaveStats.HandlerTimeouts) and is left
// running; until it returns, the next commands are refused at once
// (an error wrapping [canopen.ErrBusy], SlaveStats.HandlersSkipped). A
// decision that allows after its context ended refuses
// ([canopen.ErrLateDecision]); one that panics or calls runtime.Goexit
// refuses ([canopen.ErrDecisionFailed]) and the slave goes on. a may
// call [Slave.Close]. Only a Slave uses this option:
// [NewHeartbeatProducer], [NewHeartbeatConsumer] and
// [NewGuardResponder] fail with it, and [NewMaster] and
// [NewGuardMaster], which execute no command, ignore it.
func WithAuthorizer(a Authorizer) Option { return func(c *config) { c.authorize = a } }

// WithCommandHandler calls h with the decision about every NMT command
// addressed to a [Slave] (allowed or refused, with or without an
// Authorizer), made before the command is executed. h runs on a
// goroutine of its own, one call at a time, in order; the slave does not
// wait for it. Events wait in a bounded queue ([WithEventQueue]); when it
// is full the oldest is dropped, counted (SlaveStats.EventsDropped) and
// announced with the next event (CommandEvent.LostBefore). A panic or
// runtime.Goexit in h is logged and changes nothing the slave does.
// [Slave.Close] waits a bounded time for the queued events and abandons
// a call still running (SlaveStats.HandlerAbandoned). Only a Slave uses
// it (see [WithAuthorizer]).
func WithCommandHandler(h func(CommandEvent)) Option { return func(c *config) { c.onCommand = h } }
