// SPDX-License-Identifier: MIT

package sdo

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/otfabric/go-canopen"
)

// Operation is what an SDO transfer does to the server's dictionary.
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

// Transfer types (CiA 301 7.2.4.3).
const (
	// TransferExpedited is a download of 1..4 bytes in the initiate
	// request.
	TransferExpedited TransferType = iota + 1
	// TransferSegmented is a segmented download, or a normal upload: the
	// client's request does not say which the server answers with
	// (expedited for 1..4 bytes, else segmented).
	TransferSegmented
	// TransferBlock is a block download or a block upload (also one the
	// server answers with a normal upload, below the client's protocol
	// switch threshold).
	TransferBlock
)

// String names the transfer type.
func (t TransferType) String() string {
	switch t {
	case TransferExpedited:
		return "expedited"
	case TransferSegmented:
		return "segmented"
	case TransferBlock:
		return "block"
	}
	return fmt.Sprintf("TransferType(%d)", uint8(t))
}

// Request is an SDO transfer a [Server] asks its [Authorizer] about. It
// is a description: changing it changes nothing the server does.
//
// CAN carries no sender: a frame carries only its COB-ID, which any node
// on the bus can send. ClientToServer is the channel the request arrived
// on, not the identity of a client, and nothing in a Request is
// authenticated.
type Request struct {
	// ID identifies the transfer: unique among the transfers of every
	// server of the process, from 1. The [Event]s of the transfer carry
	// it.
	ID       uint64
	Op       Operation
	Transfer TransferType
	Index    uint16
	SubIndex uint8
	// Data is, for a download, the complete data to be written, after
	// the access, length and limit checks of the dictionary passed; nil
	// for an upload. It is borrowed: valid until the Authorizer returns,
	// and not to be modified.
	Data []byte
	// ClientToServer and ServerToClient are the COB-IDs of the channel.
	ClientToServer, ServerToClient canopen.COBID
}

// An Authorizer decides an SDO transfer before the server accesses its
// dictionary: nil allows, an error refuses ([WithAuthorizer]).
type Authorizer func(ctx context.Context, req Request) error

// transferIDs numbers the transfers of every server of the process.
var transferIDs atomic.Uint64

// refusal returns the abort code a refused transfer is answered with:
// the [canopen.AbortCode] in err's chain, [canopen.AbortGeneral] for a
// decision that did not return normally, [canopen.AbortTimeout] for one
// that allowed after its deadline or the server's Close, and
// [canopen.AbortUnsupported] for any other error.
func refusal(err error) canopen.AbortCode {
	switch {
	case errors.Is(err, canopen.ErrDecisionFailed):
		return canopen.AbortGeneral
	case errors.Is(err, canopen.ErrLateDecision):
		return canopen.AbortTimeout
	}
	if c, ok := errors.AsType[canopen.AbortCode](err); ok && c != 0 {
		return c
	}
	return canopen.AbortUnsupported
}

// judged is a refusal with its abort code, found where the decision ran:
// the error is the application's, and so are its methods.
type judged struct {
	code canopen.AbortCode
	err  error
}

// Error implements error; a machine takes a judged apart.
func (j *judged) Error() string { return "refused: " + j.code.Error() }

// EventKind is the kind of an [Event].
type EventKind uint8

// Event kinds. Each names the stage it reports.
const (
	// EventDecided: the Authorizer returned. Code is 0 when it allowed,
	// else the abort code the server answers with; Err is what it
	// returned (or wraps [canopen.ErrDecisionFailed],
	// [canopen.ErrLateDecision] or [canopen.ErrBusy]).
	// The answer is not sent yet.
	EventDecided EventKind = iota + 1
	// EventAbortSent: the server handed an abort to the bus, which
	// accepted it (a refusal by the Authorizer or the dictionary, a
	// protocol error, a limit, a timeout). Code is the abort code; Err,
	// when the bus refused the frame, is the error, and the client got
	// nothing.
	EventAbortSent
	// EventAbortReceived: the client aborted the transfer. Code is the
	// abort code it sent.
	EventAbortReceived
	// EventCompleted: the transfer ended successfully. For a download the
	// dictionary write returned (its hooks and watchers ran) and the
	// confirmation was handed to the bus; for an upload the last data was
	// handed to the bus or, in a block upload, the client confirmed the
	// end. Whether the client received the confirmation is not known.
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
	// transfer (an unknown command while idle).
	ID       uint64
	Op       Operation    // 0 outside a transfer
	Transfer TransferType // 0 outside a transfer
	Index    uint16
	SubIndex uint8
	Code     canopen.AbortCode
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

// WithAuthorizer makes the server ask a before every transfer accesses
// its dictionary: an upload (normal or block) after the object was found
// readable, before the read and its hooks; a download (expedited,
// segmented or block) once its data is complete and has passed the
// access, length and limit checks, before the write, its hooks and
// watchers, and so before every effect the write has (a store at 0x1010,
// a COB-ID or PDO parameter that re-routes the node, a cleared error
// field at 0x1003, a program download). nil allows, an error refuses,
// and the client receives an abort: the [canopen.AbortCode] in the
// error's chain (for example [canopen.AbortReadOnly],
// [canopen.AbortLocalControl], [canopen.AbortDeviceState]), else
// [canopen.AbortUnsupported].
//
// a is supplemental: it runs after the checks CiA 301 and the dictionary
// make and can only refuse what they allow. It grants one transfer.
//
// a runs on a goroutine of its own while the server's goroutine waits:
// meanwhile the server answers nothing and the channel's transfer is
// held. Its context ends at the server's timeout ([WithTimeout]) and at
// [Server.Close]. A decision that allows after that refuses
// ([canopen.ErrLateDecision], answered with [canopen.AbortTimeout]); one
// that panics or calls runtime.Goexit refuses
// ([canopen.ErrDecisionFailed], [canopen.AbortGeneral]) and the server
// goes on. a may call [Server.Close], which then does not wait for the
// server's goroutine; the transfer is refused.
//
// A decision still running at its deadline goes on on its goroutine (it is
// counted in ServerStats.HandlerAbandoned). While four such decisions run,
// a is not asked: a transfer that needs a decision is refused at once with
// [canopen.AbortLocalControl] (the event's Err wraps [canopen.ErrBusy]) and
// counted in ServerStats.Busy. a should therefore end with its context.
func WithAuthorizer(a Authorizer) ServerOption {
	return serverOption(func(c *config) { c.authorize = a })
}

// WithEvents makes the server report its [Event]s to h, in order, on a
// goroutine of its own: the server does not wait for h, and h cannot delay
// or change what the server does. At most 256 events wait for h; when the
// queue is full the oldest is dropped, counted (ServerStats.EventsDropped)
// and reported in the next event delivered (Event.LostBefore). The events
// of ordinary uploads (EventDecided that allowed, EventCompleted) wait in
// 256 places of their own and are counted apart
// (ServerStats.UploadEventsDropped): a client that polls the server
// displaces no refusal, abort or download. The order of all is kept. An event is
// a report of what happened: the transfer may have ended by the time h
// runs. A panic or runtime.Goexit in h is logged; h gets a copy.
// [Server.Close] waits at most one second for h: a call still running then
// is abandoned and counted (ServerStats.HandlerAbandoned), and the events
// still queued are discarded and counted.
func WithEvents(h func(Event)) ServerOption {
	return serverOption(func(c *config) { c.events = h })
}
