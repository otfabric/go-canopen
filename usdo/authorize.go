// SPDX-License-Identifier: MIT

package usdo

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/otfabric/go-canopen"
)

// Operation is what a USDO transfer does to the server's dictionary.
type Operation uint8

// Operations.
const (
	OpUpload   Operation = iota + 1 // the client reads a sub-object
	OpDownload                      // the client writes a sub-object
)

// String names the operation.
func (o Operation) String() string {
	switch o {
	case OpUpload:
		return "upload"
	case OpDownload:
		return "download"
	}
	return fmt.Sprintf("Operation(%d)", uint8(o))
}

// TransferType is the transfer the client asked for.
type TransferType uint8

// Transfer types (CiA 1301).
const (
	// TransferExpedited is a download of up to [MaxExpedited] bytes in
	// one message, or an upload (the client's request does not say which
	// the server answers with: expedited up to MaxExpedited bytes, else
	// segmented).
	TransferExpedited TransferType = iota + 1
	TransferSegmented              // a segmented download
	TransferBulk                   // a bulk download
)

// String names the transfer type.
func (t TransferType) String() string {
	switch t {
	case TransferExpedited:
		return "expedited"
	case TransferSegmented:
		return "segmented"
	case TransferBulk:
		return "bulk"
	}
	return fmt.Sprintf("TransferType(%d)", uint8(t))
}

// Request is a USDO transfer a [Server] asks its [Authorizer] about. It
// is a description: changing it changes nothing the server does.
//
// CAN carries no sender: Client is the node-ID in the CAN-ID the request
// arrived on (600h + client node-ID), which any node on the bus can
// send. It is claimed by the peer, and nothing in a Request is
// authenticated.
type Request struct {
	// ID identifies the transfer: unique among the transfers of every
	// server of the process, from 1. The [Event]s of the transfer carry
	// it.
	ID       uint64
	Op       Operation
	Transfer TransferType
	Client   canopen.NodeID // claimed
	Session  uint8
	// Dest is the destination the request was sent to: the server's
	// node-ID, broadcast or one of its groups.
	Dest     Address
	Index    uint16
	SubIndex uint8
	// Data is, for a download, the complete data to be written, after
	// the server's checks passed; nil for an upload. It is borrowed:
	// valid until the Authorizer returns, and not to be modified.
	Data []byte
}

// An Authorizer decides a USDO transfer before the server accesses its
// dictionary: nil allows, an error refuses ([WithAuthorizer]).
type Authorizer func(ctx context.Context, req Request) error

// transferIDs numbers the transfers of every server of the process.
var transferIDs atomic.Uint64

// refusal returns the abort code a refused transfer is answered with.
func refusal(err error) AbortCode {
	switch {
	case errors.Is(err, canopen.ErrDecisionFailed):
		return AbortUnknown
	case errors.Is(err, canopen.ErrLateDecision):
		return AbortTimeout
	}
	if c, ok := errors.AsType[AbortCode](err); ok && c != 0 {
		return c
	}
	return codeOf(err)
}

// EventKind is the kind of an [Event].
type EventKind uint8

// Event kinds. Each names the stage it reports.
const (
	// EventDecided: the Authorizer returned. Code is 0 when it allowed,
	// else the abort code the server answers with; Err is what it
	// returned (or wraps canopen.ErrDecisionFailed or
	// canopen.ErrLateDecision). The answer is not sent yet, and none is
	// when the transfer ended meanwhile.
	EventDecided EventKind = iota + 1
	// EventAbortSent: the server handed an abort to the bus (a refusal,
	// a protocol error, a limit, a timeout); Err, when set, is the error
	// of the bus, and the client got nothing.
	EventAbortSent
	// EventAbortReceived: the client aborted its transfer.
	EventAbortReceived
	// EventCompleted: the transfer ended successfully: for a download the
	// dictionary write returned and the confirmation was handed to the
	// bus (Err, when set, is the bus's error), for an upload the last
	// data was handed to the bus.
	EventCompleted
)

// String names the kind.
func (k EventKind) String() string {
	switch k {
	case EventDecided:
		return "decided"
	case EventAbortSent:
		return "abort-sent"
	case EventAbortReceived:
		return "abort-received"
	case EventCompleted:
		return "completed"
	}
	return fmt.Sprintf("EventKind(%d)", uint8(k))
}

// Event is a security-relevant fact of a [Server] ([WithEvents]).
type Event struct {
	Kind EventKind
	// ID is the transfer's [Request.ID]; 0 for a message outside a
	// transfer the server knows (a malformed message, an unknown session).
	ID       uint64
	Op       Operation
	Client   canopen.NodeID // claimed
	Session  uint8
	Index    uint16
	SubIndex uint8
	Code     AbortCode
	Err      error
	// LostBefore is how many events were dropped since the event of the
	// same class (events of ordinary uploads, all others) before this one
	// ([WithEvents]).
	LostBefore uint64
}

// ordinary reports whether the event is of an upload that goes as it
// should: allowed, or completed. Those wait apart from the refusals, the
// aborts and the downloads ([WithEvents]).
func (ev *Event) ordinary() bool {
	return ev.Op == OpUpload && (ev.Kind == EventCompleted || ev.Kind == EventDecided && ev.Code == 0)
}

// WithAuthorizer makes a [Server] ask a before every transfer accesses
// its dictionary: an upload before the read and its hooks; a download
// (expedited, segmented or bulk) once its data is complete and passed
// the server's checks (the object exists and is writable, type and size
// match, no parallel access), before the write, its hooks and watchers,
// and so before every effect the write has. nil allows; an error
// refuses, and the client receives an abort: the [AbortCode] in the
// error's chain, else the USDO code of a [canopen.AbortCode] in it
// ([FromSDO]), else [AbortTransfer].
//
// a is supplemental: it runs after the checks CiA 1301 and the
// dictionary make and can only refuse what they allow. It grants one
// transfer.
//
// a runs on the goroutine of the transfer's access (see [Server]): the
// server goes on answering the other clients and sessions. Its context ends at the
// server's timeout ([WithTimeout]) and at [Server.Close]. A decision
// that allows after that refuses (canopen.ErrLateDecision, answered with
// [AbortTimeout]); one that panics or calls runtime.Goexit refuses
// (canopen.ErrDecisionFailed, [AbortUnknown]) and the server goes on.
//
// The end of the transfer (the client's abort, a new request of the
// session, the server disabled: [Server.SetEnabled], [WithStopFence]) ends
// a's context too: whatever a decides then, nothing is written, and the
// client gets no answer. A decision still running when its context ended
// goes on on its goroutine and keeps its place among the
// [WithMaxSessions] accesses until it returns: with every place taken,
// transfers that run the application's code are refused with [AbortBusy].
// Only a Server uses it: [NewClient] fails with it.
func WithAuthorizer(a Authorizer) Option { return func(c *config) { c.authorize = a } }

// WithEvents makes a [Server] report its [Event]s to h, in order, on a
// goroutine of its own: the server does not wait for h. At most 256
// events wait for h; when the queue is full the oldest is dropped,
// counted (ServerStats.EventsDropped) and reported in the next event
// delivered (Event.LostBefore). The events of ordinary uploads
// (EventDecided that allowed, EventCompleted) wait in 256 places of their
// own and are counted apart (ServerStats.UploadEventsDropped): a client
// that polls the server displaces no refusal, abort or download. The order
// of all is kept. A panic or runtime.Goexit in h is logged
// and changes nothing the server does. Only a Server uses it: [NewClient] fails with it.
func WithEvents(h func(Event)) Option { return func(c *config) { c.events = h } }

// errServerOnly is the error of NewClient given a server's option.
var errServerOnly = errors.New("usdo: WithAuthorizer and WithEvents apply to a Server only")
