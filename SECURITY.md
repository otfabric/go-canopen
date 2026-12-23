# Security Policy

## Reporting a Vulnerability

If you discover a security vulnerability in `go-canopen`, please report it responsibly.

**Do not open a public GitHub issue for security vulnerabilities.**

Email **security@otfabric.io**, or open a private advisory on GitHub (the [Security](https://github.com/otfabric/go-canopen/security) tab → **Advisories** → **Report a vulnerability**), with a description, steps to reproduce (ideally a minimal program, frame sequence or EDS file), the affected version(s) and the impact you see.

We will acknowledge your report within 48 hours and aim to provide a fix or mitigation within 7 days for critical issues.

## Supported Versions

| Version | Supported |
|---------|-----------|
| Latest release | Yes |
| Older releases | No |

## Security Considerations

### CANopen has no security

CANopen, like CAN, has no authentication, integrity protection beyond the
CAN CRC, or encryption. Any node on the bus can send NMT commands (stop
or reset every node), write any writable object by SDO, produce PDOs that
drive outputs, or impersonate a node's heartbeat. On machines, CANopen
objects move drives, valves and power electronics: a CiA 402 controlword
write starts a motor.

This library sends only what the application asks for, plus what CiA 301
requires of the role it plays: a `node` sends its boot-up, heartbeat,
emergencies, PDOs and SYNC/TIME as configured, and answers SDO requests
within the access rights of its dictionary; a `master` sends NMT
commands, SDO requests and its producers only on request (`Scan` probes
node-IDs by SDO only when called). Test against vcan, go-canbus's virtual
bus or an isolated bench bus, never on a running machine.

### No peer identity

A CAN frame carries an identifier and data, nothing else: no sender, no
address the bus checks. The CANopen services identify their peer only by
the COB-ID a frame arrived on (an SDO request on 0x600 + node-ID, a USDO
request on the CAN-ID of the client's node-ID, an NMT command on 0x000,
LSS on 0x7E5), and any node on the bus can send on any COB-ID. Every
field of a request that names a peer (`usdo.Request.Client`, the
addressed node-ID of an `nmt.CommandRequest`, the LSS address that
selected an `lss.Slave`) is therefore **claimed by the peer**: the
decision points below take it as such, and none of them is an
authentication. A deployment that needs to know who sent a request
separates the bus physically or puts a gateway with its own security in
front of it.

### Decision points

Since v0.7.0 an application can refuse, at the library's boundary, each
class of operation a peer asks a node to execute. Each decision point is
an option of the service that executes the operation, of the shape
`func(ctx context.Context, req Request) error`: nil allows, an error
refuses. All of them are **supplemental**: they run after the checks of
the specification and of the dictionary, and can only refuse what those
allow. A configured one is used or construction fails: `nmt.NewHeartbeatProducer`,
`NewHeartbeatConsumer` and `NewGuardResponder` fail with
`nmt.WithAuthorizer`, `usdo.NewClient` with `usdo.WithAuthorizer`, and
`node.New` with `WithSDOServerOptions` on a CANopen FD node or
`WithUSDOServerOptions` on a classical one (which would leave the
options unused). A decision that panics or calls `runtime.Goexit`
refuses (`canopen.ErrDecisionFailed`), one that allows after its context
ended refuses (`canopen.ErrLateDecision`), and the service goes on; a
decision that blocks grants nothing and holds what the table says until
its deadline, or until it returns or the service closes where the table
names none. A decision past its deadline goes on on its goroutine, and
the number of those is bounded (since v0.12.0 for `sdo` and `usdo`): an
SDO server, and the servers a node replaces it with at its resets, runs
at most four, a USDO server `usdo.WithMaxSessions` together with its
dictionary accesses, the NMT slave one. The next operation is refused at
once, without asking.

| Decision point | Asked about | Runs on, holds meanwhile | Context ends at | Refusal on the wire | Grants |
|---|---|---|---|---|---|
| `sdo.WithAuthorizer` (a node: `node.WithSDOServerOptions`) | every upload before the read and its hooks; every download (expedited, segmented, block) once its data is complete and passed the checks (object exists and is writable, type, size, limits), before the write, its hooks and watchers | a goroutine of its own while the server's goroutine waits: the server answers no request meanwhile; the transfer stays open | the server's timeout (`sdo.WithTimeout`) and `Server.Close` (a node's `Close`, and the renewal of the server at a reset); after the server was disabled (an NMT stop) nothing is written or answered whatever is decided | the SDO abort of the `canopen.AbortCode` in the error's chain (for example 0x06010000 unsupported access, 0x06010002 read only, 0x08000020 cannot transfer, 0x08000021 local control, 0x08000022 device state), else 0x06010000; a failed decision 0x08000000, a late one 0x05040000, one not asked because four still run 0x08000021 | one transfer |
| `usdo.WithAuthorizer` (a CANopen FD node: `node.WithUSDOServerOptions`) | as the SDO server, for expedited, segmented and bulk downloads and uploads, also those to a broadcast or group address (each server decides its own) | a goroutine of its own, with a place among the `WithMaxSessions` accesses: the server goes on with the other clients and sessions | the server's timeout (`usdo.WithTimeout`), `Server.Close`, and the end of the transfer (the client's or the server's abort, a new request of the session, the server disabled or stopped), after which nothing is written whatever is decided | the `usdo.AbortCode` in the chain, else the USDO code of a `canopen.AbortCode` (`usdo.FromSDO`), else 0x60 (`AbortTransfer`); failed 0x10, late 0x12, no place free `AbortBusy`; none when the transfer ended | one transfer |
| `nmt.WithAuthorizer` (a node: `node.WithNMTAuthorizer`) | start, stop, enter pre-operational, reset node and reset communication addressed to the slave (its node-ID or all nodes), before the state change or reset | a goroutine of its own while the slave's goroutine waits: no other NMT command is executed (they wait in order); heartbeat and the other services go on | the handler timeout (`nmt.WithHandlerTimeout`, default 1 s) and `Slave.Close` (a node's `Close`) | none: NMT has no response, the command is discarded and the master sees only that the state (heartbeat, node guarding) did not change | one command; the state a start grants lasts until the next command, local change or reset |
| `lss.WithAuthorizer` (a node: `node.WithLSS`) | configure node-ID (after the range check), configure bit timing (after the table check), activate bit timing and store configuration, before their handlers and before the pending settings change | a goroutine of its own while the slave's goroutine waits: no LSS request is answered | `Slave.Close`; no deadline (an LSS master ignores a late response) | the error code of an `*lss.ConfigError` in the chain, else 1 (configure: out of range) or 2 (store failed); activate bit timing has no response, its handler is skipped | one service |

Inputs: `sdo.Request`, `usdo.Request`, `nmt.CommandRequest` and
`lss.Request` describe the operation (the object and the data to be
written; the command; the setting): changing them changes nothing the
service executes, and the data of a download is borrowed until the
decision returns. Each carries an identifier unique in the process,
which the facts of the operation carry too (OBSERVABILITY.md).

A decision that calls the service's `Close` (or the node's) does not
wait for itself: `Close` returns, the context ends, and the operation
does not start even when the decision then allows (late). A node's NMT
slave asks before a reset; the SDO server, which stops answering at a
reset command addressed to the node so that no request after it is
answered by the server the reset replaces, is renewed when the reset is
refused: a transfer in progress at the command ends without an abort,
and requests received while the decision was pending are not answered.

Not decided, and why, is listed in LIMITATIONS.md ("Decision points").

### Untrusted input

Received frames, EDS and DCF files are untrusted input. The frame and
file parsers and the SDO state machines are fuzzed (see TESTING.md) and
report errors instead of panicking. Resource bounds:

- SDO server: segmented and block downloads are buffered up to
  `sdo.WithMaxSize` (beyond it: abort `AbortOutOfMemory`), and a client
  that stops sending is aborted after the server's timeout.
- SDO client: a transfer ends after the timeout when the server does not
  answer, and with `canopen.ErrProtocol` after more than four responses
  in a row that move it no further (upload segments without data that are
  not the last, block acknowledgements of no segment); an upload larger
  than the announced size is refused.
- USDO client: a bulk download waits at most the response timeout
  between two segments, whatever processing time (t_proc) a server
  reports.
- EMCY producer: at most 256 queued messages.
- Dictionary writes are checked against access rights, data type lengths,
  limits and `MaxSize` before hooks run; a NaN written to a REAL32 or
  REAL64 object with a limit is refused (`AbortInvalidValue`). A NaN
  limit is refused when the object is added, and a finite value beyond
  the range of REAL32 is refused when it is encoded or parsed as REAL32.
- EDS and DCF files: `eds.Parse`, `ParseFile` and `ParseBytes` refuse a
  file larger than 16 MiB (`Parse` and `ParseFile` stop reading at that
  size).
- EDS/DCF dictionary build: the `CompactSubObj` expansion copies at most
  `eds.BuildOptions.MaxCompactBytes` (`DefaultMaxCompactBytes`, 1 MiB) of
  string and domain values per build, and a dictionary is built with at
  most 65536 sub-objects, compact storage counted expanded: a file that
  describes more is refused before anything is built
  (`eds.File.BuildDictionary`, `cdcf.Entries`, `cdcf.FromFile`,
  `codegen.Generate`).
- LSS Fastscan listing ends with `ErrFastscan` when more than 127 values of
  one address part answer.
- The request objects 0x1F82 and 0x1F83 of a `master` and the program
  control 0x1F51 of `program` take a one-byte value: declared with a type
  without fixed size, a write of another length is refused.
- `master` event delivery bounds the frame-driven events (EMCY, boot-up,
  state change; `WithEventQueue`, default 4096): under a flood with a
  slow handler the oldest are dropped and counted in
  `Stats().EventsDropped`. Boot results and heartbeat/guarding events
  wait in a second queue of the same size (since v0.9.0), and the
  security-relevant facts also in a third, of 256
  (`WithSecurityHandler`, since v0.12.0).
- Application code that does not return: at most four decisions and four
  dictionary hooks of a node's SDO servers, `usdo.WithMaxSessions`
  accesses of a USDO server, one call of each NMT slave handler, one
  `lss.AssignHandler` of an LSS master and one parameter store
  transaction run at once, however many requests or
  resets a peer sends (since v0.12.0 for the SDO and USDO servers and the LSS master).
- `sdo` and `usdo` clients and servers refuse transfers above
  `WithMaxSize` (1 MiB by default) before allocating, block transfers
  without a size indication included; a `usdo` peer that only repeats its
  previous segment does not extend the response timeout; a malformed NMT
  frame on ID 0 cannot fence the SDO server.
- Application code that the services call for a received frame (handlers,
  decisions, the dictionary's hooks and watchers, the clock of
  `pdo.WithClock`, the log handler) is stopped where it is called when it
  panics or calls `runtime.Goexit`, and logged with its stack; the
  service goes on (OBSERVABILITY.md, LIMITATIONS.md). Since v0.7.0 it
  runs on a goroutine of its own while the service waits, so that a
  `runtime.Goexit` ends that goroutine and not the service's (a
  dictionary access that runs no hook or watcher of the application
  stays on the service's goroutine; LIMITATIONS.md). Since v0.10.0 none
  of it runs on, or holds up, the goroutine that receives a peer's
  frames, supervises other nodes or keeps time: handlers are delivered
  through bounded queues whose losses are counted, the waits for
  decisions, NMT handlers, clocks and the parameter store are bounded,
  the USDO server's accesses are bounded by its session limit, and Close
  abandons what still runs (ARCHITECTURE.md).
- A closed service, node or master sends nothing: operations fail with
  `ErrClosed` (LIMITATIONS.md lists the single frames an application
  call may still complete).
- LSS: a node-ID configuration (`lss.Master.Configure`, `AssignAll`) is
  one sequence; a service of another goroutine cannot change the
  selection in between.

### Generated code

`codegen` embeds names and comments from the EDS as identifiers
(sanitized) and comments; it contains no string evaluated at run time.
Review code generated from untrusted EDS files like any other code.
