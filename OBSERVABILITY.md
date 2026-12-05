# Observability

Three channels: structured logs (`log/slog`), counters (`Stats()` on
every service), and events (handlers, and the master's single event
stream). Nothing is exported to a metrics system directly; the `Stats`
structs carry JSON tags, so they can be published as they are.

## Logging

Every service, `node` and `master` take `WithLogger(*slog.Logger)`. The
default logs nothing. `node.WithLogger` and `master.WithLogger` pass the
logger to their services; the node adds the field `node` (its node-ID),
PDO services `pdo` ("TPDO 1", "RPDO 2"). Messages are constant strings
with fields:

| Message | Level | Package |
|---------|-------|---------|
| `nmt boot-up`, `nmt state` | info | nmt (slave): node, from, to |
| `node reset` | info | node: kind, nodeId |
| `emcy raise`, `emcy` | info | emcy (producer, consumer) |
| `heartbeat timeout` | warn | nmt (consumer): node, previous |
| `heartbeat send`, `node guarding`, `node guarding request`, `node guarding response`, `nmt reset` | warn | nmt: send failures, guarding losses, failed resets |
| `emcy send`, `sync send`, `time send` | warn | send failures |
| `sync re-subscribe`, `time re-subscribe` | warn | a COB-ID change could not be followed |
| `sdo: server send failed` | warn | sdo |
| `PDO configuration not usable, PDO inactive`, `read mapped object` | warn | pdo |
| `node reset: SDO server` | warn | node: the renewed SDO server could not start |
| `node unconfigured: waiting for a node-ID (LSS)`, `node configured: starting the services`, `node LSS settings stored` | info | node with `WithLSS`: nodeId |
| `node reset: services`, `node reset: stored parameters`, `node: LSS reset communication`, `node: MPDO` | warn | node: deferred services that could not start, stored values not applied, a failed LSS-triggered reset, an MPDO service that could not be created |
| `lss node-ID configured, reset communication`, `lss node-ID assigned` | info | lss (slave, master) |
| `lss response` | warn | lss: a response that could not be sent |
| `master: network boot-up`, `master: mandatory slaves booted`, `master: slave booted`, `master: LSS node-ID assigned`, `master: updating the software of a slave` | info | master (CiA 302 manager): slaves, node, status, address |
| `master: network boot-up halted`, `master: boot slave failed`, `master: error control event of a slave`, `master: LSS Fastscan`, `master: LSS: configure node-ID`, `master: LSS: no single slave of the network list for an unconfigured device` | warn | master (CiA 302 manager) |
| `callback did not return normally` | error | every service: application code the library called (a handler, a dictionary hook or watcher, a clock, the log handler) did not return normally. Fields: `callback` (`state handler`, `dictionary hook`, `event handler`, `log handler`, ...), `value` (what it ended with), `stack`. The service goes on |
| `usdo server: subscription ended`, `resubscribe`, `subscription ended` | error | usdo, mpdo: a service that cannot receive |
| `subscribe`, `subscription ended` | error | pdo: the PDO cannot receive |
| `nmt command`, `nmt command sent`, `nmt invalid command frame`, `heartbeat event`, `emcy sent`, `emcy invalid frame` | debug | nmt, emcy |
| `sdo: server started`, `sdo: server abort`, `sdo: server aborted`, `sdo: client aborted`, `sdo: retrying after timeout` | debug | sdo |
| `write mapped object`, `decode PDO`, `send` | debug | pdo |

A log handler that does not return normally loses that entry; the
failure is reported once more through the same handler (`callback did not
return normally`, `callback="log handler"`), and dropped when that fails
too. Callbacks are called, and their entry is written, with none of the
service's state locks held, so a callback and a log handler may call the
service; a handler called by `Start` or during an NMT reset runs while
that `Start` or reset is in progress (it must not start another).

## Counters

`Stats()` returns a snapshot. Counters only grow, except a node's SDO
server counters, which restart when the server is renewed at an NMT
reset (and after a reset the NMT Authorizer refused).

| Service | Stats type | Counters |
|---------|------------|----------|
| SDO client | `sdo.ClientStats` | uploads, downloads, blockTransfers, bytesUploaded, bytesDownloaded, failed, abortsSent, abortsReceived, timeouts, retries, reacks, ignored |
| SDO server | `sdo.ServerStats` | requests, uploads, downloads, blockTransfers, protocolSwitch, bytesUploaded, bytesDownloaded, abortsSent, abortsReceived, timeouts, restarts, reacks, ignored, handlerAbandoned |
| NMT master | `nmt.MasterStats` | sent |
| NMT slave | `nmt.SlaveStats` | commands (addressed to the node), refused (by `WithAuthorizer`), ignored, invalid, bootUps, resets, handlerTimeouts, handlersSkipped, eventsDropped, handlerAbandoned |
| Heartbeat producer | `nmt.HeartbeatProducerStats` | sent, skipped (Initialising), errors |
| Heartbeat consumer | `nmt.HeartbeatConsumerStats` | received, invalid, bootUps, timeouts, eventsDropped, handlerAbandoned |
| Guard master / responder | `nmt.GuardStats` | requests, responses, missed, toggleErrors, timeouts, errors, eventsDropped, handlerAbandoned |
| TPDO | `pdo.TPDOStats` | sent, sendErrors, readErrors, unchanged, syncs, rtrs, eventTimers, windowMissed (synchronous transmissions discarded at the end of the SYNC window), busy, syncsDropped (SYNCs replaced while one waited for the TPDO's goroutine), clockTimeouts |
| RPDO | `pdo.RPDOStats` | received, applied, ignored, short, long, overwritten, writeErrors, timeouts, outsideWindow (synchronous PDOs received after the SYNC window), busy, dropped (PDOs the bus dropped), coalesced (PDOs replaced while one waited to be written), eventsDropped, handlerAbandoned, clockTimeouts |
| MPDO producer / consumer | `mpdo.ProducerStats`, `ConsumerStats` | sent, sendErrors, refused, inhibited / received, ignored, short, wrongMode, otherNode, notDispatched, noObject, notMappable, writeErrors, applied, lost, abandoned, eventsDropped, handlerAbandoned |
| LSS master / slave | `lss.MasterStats`, `SlaveStats` | sent, responses, unexpected, timeouts, retries, queries, restarts, assigned, conflicts, refusals, inquiries, identifies, selections, activations / received, ignored, responses, sendErrors, selected, nodeIds, refused, stores, handlerAbandoned |
| USDO client / server | `usdo.ClientStats`, `ServerStats` | uploads, downloads, bulk, bytesUploaded, bytesDownloaded, failed, abortsSent, abortsReceived, timeouts, ignored / requests, uploads, downloads, segmented, bulk, bytes, aborts, timeouts, restarts, busy, duplicates, remote (routed requests ignored), ignored, sendErrors, abandoned, eventsDropped |
| PDO listener (master) | `pdo.ListenerStats` | received, errors, lost, eventsDropped, handlerAbandoned |
| SYNC producer / consumer | `syncobj.ProducerStats`, `ConsumerStats` | sent, errors / received, lengthErrors, counterErrors, eventsDropped, handlerAbandoned |
| EMCY producer / consumer | `emcy.ProducerStats`, `ConsumerStats` | sent, queued, suppressed, dropped, errors, clockFailures / received, resets, invalid, dropped (messages the bus dropped), eventsDropped, handlerAbandoned |
| TIME producer / consumer | `timestamp.ProducerStats`, `ConsumerStats` | sent, errors, clockFailures / received, ignored, invalid, eventsDropped, handlerAbandoned |
| Node | `node.Stats` | nodeId, state, resets, suppressed (EMCY/SYNC/TIME not sent outside Pre-operational and Operational), eventsDropped, handlerAbandoned, logsDropped, storeBusy, storeAbandoned, storeResetSkipped, and the stats of every service above (TPDO, RPDO, mpdoProducer and mpdoConsumer keyed by PDO number; lss with `WithLSS`; usdo with `WithFD`) |
| Master | `master.Stats` | nmt, heartbeat, emcy, sync, time, the SDO client stats per node, lss (the LSS master), usdo (the USDO client of `WithFD` / `WithUSDOClient`), eventsDropped (bus-driven events dropped from the full event queue, `WithEventQueue`), handlerAbandoned |

## Events

| Source | Handler option | Event |
|--------|----------------|-------|
| `nmt.Slave` | `WithStateHandler`, `WithResetHandler` | `StateChange` (from, to, command), `ResetKind` |
| `nmt.HeartbeatConsumer` | `WithHeartbeatHandler` | `HeartbeatEvent`: boot-up, state-change, timeout, resumed |
| `nmt.GuardMaster`, `GuardResponder` | `WithGuardHandler` | `GuardEvent`: timeout, resumed, state-change, toggle-error, boot-up |
| `emcy.Consumer` | `WithHandler` | `emcy.Event` (node, message, time; `FD` for a 20-byte CANopen FD emergency) |
| `mpdo.Consumer` | `WithReceiveHandler`, `WithErrorHandler` | `mpdo.Event` (PDO, message, local object, data); `pdo.ErrorEvent` (0x8230, 0x8210) |
| `lss.Slave` | `WithStateHandler`, `WithNodeIDHandler`, `WithResetHandler`, `WithBitTimingHandler`, `WithActivateHandler`, `WithStoreHandler` | LSS state, configured node-ID, reset request, bit timing, activation, store |
| `lss.Master.AssignAll` | `AssignHandler` | `lss.Assignment` (address, node-ID) |
| `syncobj.Consumer` | `WithHandler` | `syncobj.Event` (counter, length error, window) |
| `timestamp.Consumer` | `WithHandler` | `timestamp.Event` |
| `pdo.RPDO` | `WithErrorHandler`, `WithReceiveHandler` | `pdo.ErrorEvent` (code, PDO, active), received data |
| `node.Node` | `WithStateHandler`, `WithHeartbeatHandler`, `WithTimeHandler` | as the services above |
| `master.Master` | `WithEventHandler` | `master.Event`: boot-up, state-change, heartbeat-lost, heartbeat-resumed, emcy, boot-done, boot-failed, network-boot-done, network-boot-failed, guarding-lost, guarding-resumed, node-error, lss-assigned (`Event.LSS`: address and node-ID); `Status` holds the CiA 302 boot status |

Since v0.10.0 no handler runs on the goroutine that receives frames,
supervises or keeps time: every service queues its events and delivers
them in order on a goroutine of its own, one call at a time, so a slow
handler delays neither the service nor any other node's supervision.
The queues are bounded (`WithEventQueue` of `nmt`, `emcy`, `syncobj`,
`timestamp`, `pdo`, `mpdo`, `node`, with the package's `DefaultEventQueue`:
256 for `nmt`, `emcy`, `node` and `cia402` (`DriveConfig.EventQueue`), 64
for `pdo` and `mpdo`, 16 for `syncobj` and `timestamp`; 256 events of
`usdo.WithEvents`).
When a queue is full its oldest event is dropped, counted in the
service's `EventsDropped` and announced with the next delivered event
(`LostBefore`); frames the bus dropped before a delivered one
(`canbus.Frame.LostBefore`) are added to it, and counted in `Dropped`
(`pdo.RPDOStats`, `emcy.ConsumerStats`) or `Lost`
(`mpdo.ConsumerStats`, `pdo.ListenerStats`). `Close` delivers the queued
events for at most one second and abandons a handler still running
(`HandlerAbandoned`). The handlers the NMT slave must wait for (the
transition, reset and boot-up handlers) and the Authorizers run with a
bounded wait (`nmt.WithHandlerTimeout`; `HandlerTimeouts`,
`HandlersSkipped`). The master's events are queued and delivered
in order on a goroutine of their own, so its handler may call the
master. Events
driven by bus frames (boot-up, state-change, emcy) wait in a bounded
queue (`master.WithEventQueue`, default `master.DefaultEventQueue` =
4096); when it is full the oldest of them is dropped and counted in
`Stats().EventsDropped`. The results of the master's own processes and
the supervision events (heartbeat and guarding loss and resumption, node
error) wait in a second queue of the same size: a node's supervision
event replaces the one of the same node and kind still waiting (the
handler gets the latest), and when that queue is full its oldest event
is dropped; both count in `Stats().EventsDropped`.

## Security-relevant facts

Since v0.7.0 the decision points (SECURITY.md) and the servers that run
them report their facts as typed values, each naming the stage it
reports and keyed by the identifier of the operation (`ID`, unique in
the process from 1; the request the decision point was asked about
carries the same one):

| Source | Option | Fact | Stages |
|--------|--------|------|--------|
| `sdo.Server` | `sdo.WithEvents` | `sdo.Event` (kind, ID, operation, transfer type, object, abort code, error) | `EventDecided` (the Authorizer returned; the answer is not sent yet), `EventAbortSent` (an abort handed to the bus, for a refusal, a protocol error, a limit or a timeout; `Err` is the bus's error when it failed), `EventAbortReceived` (the client aborted), `EventCompleted` (a download written and its confirmation handed to the bus; an upload's last data handed to the bus) |
| `usdo.Server` | `usdo.WithEvents` | `usdo.Event` (kind, ID, operation, claimed client, session, object, abort code, error) | as `sdo.Event` |
| `nmt.Slave` (a node: `node.WithNMTCommandHandler`) | `nmt.WithCommandHandler` | `nmt.CommandEvent` (the `CommandRequest`, refused, error) | decided, before the command is executed; the state handler reports the state change, the reset handler the reset |
| `lss.Slave` | `lss.WithDecisionHandler` | `lss.Decision` (the `Request`, refused, error, the error code of the response) | decided and handled, before the response is sent |

None of them reports that a peer received an answer: CAN has no
acknowledgement a node sees beyond the frame's ACK slot. A server that
cannot send reports the bus's error in `Err`. The facts of `sdo.Server`
and `lss.Slave` are delivered synchronously on the service's goroutine
(the consumer runs on a goroutine of its own while the service waits,
and must return at once): nothing is queued or dropped. Since v0.10.0
the facts of `usdo.Server` and `nmt.Slave` are queued as their other
events are (bounded, the oldest dropped and counted in `EventsDropped`,
announced with `LostBefore`), so that a slow consumer delays no NMT
command and no other USDO transfer. A consumer that panics or calls
`runtime.Goexit` is logged and changes nothing the service does; one
still running at `Close` is abandoned (`HandlerAbandoned`). An
application that forwards facts elsewhere owns its own queue. With no
decision point and no consumer configured, nothing is built: the
allocation budgets of the SDO server's transfer (`sdo.TestUnsetPathAllocations`)
and of a PDO (`pdo.TestUnsetPathAllocations`) are pinned, measured with
Go 1.27. On the cyclic path the facts are counters (LIMITATIONS.md,
"Decision points").

## On the wire

`dissect` decodes captured CANopen traffic (for example a go-canbus
capture, or a candump log) into JSON-taggable messages, following SDO
transfers with a `Tracker`: useful to see what a node and a master
exchanged. CAN FD frames are decoded as USDO requests and responses
(`KindUSDORequest`, `KindUSDOResponse`, `Message.USDO`) and 20-byte
CANopen FD emergencies (`EMCY.FD`); LSS commands are named with
`lss.Command.String`.
