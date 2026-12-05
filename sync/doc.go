// SPDX-License-Identifier: MIT

// Package syncobj implements the CANopen SYNC object (CiA 301 7.2.5). It
// lives in the directory sync/ of the module but is named syncobj, so that
// it does not shadow the standard library's sync package where both are
// imported:
//
//	import "github.com/otfabric/go-canopen/sync" // package syncobj
//
// A [Producer] sends the SYNC message every communication cycle period
// (0x1006, µs) on the SYNC COB-ID (0x1005, produced when bit 30 is set),
// with a counter byte 1..overflow when the synchronous counter overflow
// value (0x1019) is 2..240. A [Consumer] receives SYNC messages and
// reports them with their counter and the end of the synchronous window
// (0x1007), which is what synchronous PDOs are driven by: the pdo
// package's OnSyncWindow takes [Event.WindowEnd] and enforces the window
// (synchronous TPDOs not sent and RPDOs not received within it are
// discarded); [Consumer.Window] and [Consumer.InWindow] expose it.
//
// CANopen FD (CiA 1301) keeps the SYNC protocol (0 or 1 data byte, default
// CAN-ID 080h) but carries it, like every protocol, in CAN FD frames:
// [WithFD] makes the producer send CAN FD frames and the consumer accept
// them.
//
// Timing: the producer uses a time.Ticker, so SYNC does not drift over
// time, but every message is subject to the scheduling latency of the Go
// runtime and the operating system (jitter typically in the tens to
// hundreds of microseconds on an idle system, more under load). Consumers
// timestamp SYNC with the frame's receive time when the transport reports
// one (SocketCAN does), which is closer to the bus than the handler call.
//
// Long-running services have Start, which subscribes before it returns,
// and Close, which stops them and waits for their goroutine; Close is
// safe to call more than once and from several goroutines, and after it
// the services send nothing ([canopen.ErrClosed]). The application's
// handlers run on a delivery goroutine of the service, one call at a time, in order, never
// on the goroutine that receives frames: events wait in a bounded queue
// ([WithEventQueue]) that drops its oldest event when full and counts it
// (EventsDropped, LostBefore). Close waits at most one second for the
// queued events and abandons a handler still running
// (HandlerAbandoned). A callback may call the service's methods, and its
// Close, which then does not wait for the goroutine the callback runs on.
// A callback that does not return normally is logged with its stack
// ("callback did not return normally"), and the service goes on.
package syncobj
