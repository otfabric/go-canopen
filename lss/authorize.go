// SPDX-License-Identifier: MIT

package lss

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/internal/callback"
)

// Request is a configuration service a [Slave] asks its [Authorizer]
// about: configure node-ID, configure bit timing parameters, activate
// bit timing parameters or store configuration. It is a description:
// changing it changes nothing the slave does.
//
// LSS frames (0x7E5) carry no sender: any node on the bus can send them,
// and the LSS address that selected the slave is sent in clear. Nothing
// in a Request is authenticated.
type Request struct {
	// ID identifies the request: unique among the requests every slave
	// of the process asked about, from 1. Its [Decision] carries it.
	ID      uint64
	Command Command // CmdConfigureNodeID, CmdConfigureBitTiming, CmdActivateBitTiming or CmdStore
	// NodeID is the node-ID to configure (CmdConfigureNodeID).
	NodeID canopen.NodeID
	// Selector and BitTiming are the bit timing to configure
	// (CmdConfigureBitTiming).
	Selector  uint8
	BitTiming BitTiming
	// Delay is the switch delay (CmdActivateBitTiming).
	Delay time.Duration
	// Pending are the pending settings the service stores or activates
	// (CmdStore, CmdActivateBitTiming).
	Pending Settings
}

// An Authorizer decides a configuration service of a [Slave] before the
// slave's handler for it runs: nil allows, an error refuses
// ([WithAuthorizer]).
type Authorizer func(ctx context.Context, req Request) error

// Decision is the decision about a configuration service of a [Slave]
// ([WithDecisionHandler]): that it was decided, not that the handler
// accepted it or that the response reached the master.
type Decision struct {
	Request
	// Refused reports that the service is refused; Err is what the
	// Authorizer returned (or wraps canopen.ErrDecisionFailed or
	// canopen.ErrLateDecision). Code and Spec are the error code and
	// implementation-specific code the response carries (none for
	// CmdActivateBitTiming, which has no response).
	Refused    bool
	Err        error
	Code, Spec uint8
	// LostBefore is how many decisions the handler's queue dropped since
	// the one before this ([WithDecisionHandler]).
	LostBefore uint64
}

// requestIDs numbers the requests of every slave of the process.
var requestIDs atomic.Uint64

// WithAuthorizer makes the slave ask a about every configuration service
// in the configuration state before it changes anything: configure
// node-ID (after the range check), configure bit timing parameters
// (after the table check), activate bit timing parameters and store
// configuration, each before its handler ([WithNodeIDHandler],
// [WithBitTimingHandler], [WithActivateHandler], [WithStoreHandler]) and
// before the pending settings change. nil allows. An error refuses: the
// response carries the error code of a [*ConfigError] in its chain, else
// the code a handler's error gets ([CodeOutOfRange] for configure
// node-ID and bit timing, [CodeStoreFailed] for store configuration);
// activate bit timing has no response, and a refusal skips its handler.
//
// Not asked about: switch state global and selective, Fastscan, identify
// and inquire services. They change only the LSS state or answer with
// the slave's identity, as CiA 305 requires of whoever asks; the reset
// an unconfigured device makes on its own when it leaves the
// configuration state applies the node-ID a decision already allowed.
//
// a is supplemental: it can only refuse what CiA 305 and the handlers
// allow. It grants one service.
//
// a runs on a goroutine of its own while the slave's goroutine waits:
// meanwhile no LSS request is answered. Its context ends at
// [Slave.Close]; it has no deadline (an LSS master that times out
// ignores a late response). A decision that allows after Close refuses
// (canopen.ErrLateDecision); one that panics or calls runtime.Goexit
// refuses (canopen.ErrDecisionFailed) and the slave goes on. a may call
// [Slave.Close].
func WithAuthorizer(a Authorizer) SlaveOption { return func(c *slaveConfig) { c.authorize = a } }

// WithDecisionHandler calls h with the decision about every
// configuration service (allowed or refused, with or without an
// Authorizer), in order, on a goroutine of its own: the slave does not
// wait for h, and h cannot delay a response or change what the slave does.
// The service was handled by the time h runs. At most 256 decisions wait
// for h; when the queue is full the oldest is dropped, counted
// (SlaveStats.EventsDropped) and reported in the next decision delivered
// (Decision.LostBefore). A panic or runtime.Goexit in h is logged.
// [Slave.Close] waits at most one second for h: a call still running then
// is abandoned and counted (SlaveStats.HandlerAbandoned), and the
// decisions still queued are discarded and counted.
func WithDecisionHandler(h func(Decision)) SlaveOption {
	return func(c *slaveConfig) { c.onDecision = h }
}

// decisionQueue is how many decisions wait at most for the handler of
// WithDecisionHandler.
const decisionQueue = 256

// decide asks the Authorizer about req; it returns no error when allowed,
// else the error and the codes of the refusal (def: the code of an error
// that is no *ConfigError).
func (s *Slave) decide(req *Request, def uint8) (code, spec uint8, err error) {
	req.ID = requestIDs.Add(1)
	a := s.cfg.authorize
	if a == nil {
		return CodeOK, 0, nil
	}
	r, codes := *req, new([2]uint8)
	v := callback.Decide(s.lc.Context(), s.cfg.log, "lss authorizer", func(ctx context.Context) error {
		err := a(ctx, r)
		if err != nil {
			codes[0], codes[1] = refusal(err, def) // inspects the application's error
		}
		return err
	}, nil)
	switch {
	case v.App:
		code, spec = codes[0], codes[1]
	case v.Err != nil:
		code = def
	}
	if v.Err != nil {
		s.cfg.log.Info("lss service refused", "cs", req.Command, "error", v.Err)
	}
	return code, spec, v.Err
}

// decided reports a decision to the decision handler.
func (s *Slave) decided(req Request, err error, code, spec uint8) {
	if s.decisions != nil {
		s.decisions.Push(Decision{Request: req, Refused: err != nil, Err: err, Code: code, Spec: spec})
	}
}
