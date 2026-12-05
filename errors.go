// SPDX-License-Identifier: MIT

package canopen

import "errors"

// Sentinel errors. They are usually wrapped with detail; test with
// errors.Is. SDO aborts are [AbortCode] values (errors.As).
var (
	// ErrInvalidNodeID reports a node-ID outside 1..127.
	ErrInvalidNodeID = errors.New("canopen: invalid node-ID")

	// ErrTimeout reports a protocol timeout (an SDO response, a heartbeat,
	// a boot-up message that did not arrive in time). A context deadline is
	// reported as the context's error instead.
	ErrTimeout = errors.New("canopen: timeout")

	// ErrClosed reports an operation on a closed service.
	ErrClosed = errors.New("canopen: closed")

	// ErrDataType reports a value that does not fit its CANopen data type.
	ErrDataType = errors.New("canopen: data type mismatch")

	// ErrProtocol reports a message that violates the protocol (an
	// unexpected SDO command specifier, a wrong toggle bit, a short frame).
	ErrProtocol = errors.New("canopen: protocol error")

	// ErrBusy reports a service that is already running a transfer.
	ErrBusy = errors.New("canopen: busy")

	// ErrDecisionFailed reports a decision of the application (an
	// Authorizer of package sdo, usdo, nmt or lss) that did not return
	// normally: it panicked or called runtime.Goexit. The operation it was
	// to decide is refused.
	ErrDecisionFailed = errors.New("canopen: decision did not return normally")

	// ErrLateDecision reports a decision that allowed after the context
	// the library gave it had ended (its deadline, or the Close of the
	// service), or that had not returned when it ended: the library does
	// not wait for it, it goes on on its own goroutine and its result is
	// ignored. The operation is refused.
	ErrLateDecision = errors.New("canopen: decision returned after its context ended")
)
