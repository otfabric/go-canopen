# Changelog

Release notes with details are in [RELEASE.md](RELEASE.md).

## v0.12.0 (2026-12-23)

Behaviour change: application code that does not return, or returns late,
is bounded and contained wherever a peer's request reaches it. SDO: at
most four abandoned decisions and four abandoned hooks, over a node's
resets too, then abort 0x08000021 (`ServerStats.Busy`). USDO: an abandoned
decision keeps its place among `WithMaxSessions`, and a transfer that
ended, also because the server was disabled, writes nothing. `sdo.WithEvents`, `lss.WithDecisionHandler` and
`lss.AssignHandler` no longer hold their service. The losses of NMT
command events are counted apart (`CommandEventsDropped`); a failed
`Store.Save` is reported as uncertain. Adds `master.WithSecurityHandler`.
Migration notes in docs/upgrading.md.

## v0.10.1 (2026-12-05)

Reliability fixes: an SDO block whose first segment was lost is sent
again instead of being skipped. Behaviour change in block transfers
without an indicated size and without the CRC: a lost acknowledgement
ends in a timeout instead of recovering, and a lost block can no longer
be skipped silently; indicate the size or enable the CRC (RELEASE.md,
"Breaking"). A node serves program control received just before its
boot-up message was sent in Pre-operational; `Node.State` reports
Pre-operational from that moment, while `nmt.Slave.State` and the
heartbeat follow the boot-up message.

## v0.10.0 (2026-12-05)

Security fixes (RELEASE.md, "Security").
Behaviour change: the application's code no longer runs on, or holds up,
the goroutines that receive frames, supervise other nodes or keep time.
Handlers are delivered through bounded queues (`WithEventQueue`) whose
losses are counted (`EventsDropped`) and announced (`LostBefore`); the
NMT slave's Authorizer and handlers, the clocks and the parameter store
run with bounded waits (`nmt.WithHandlerTimeout`,
`node.WithStoreTimeouts`, `node.ErrStoreUncertain`); RPDOs and the USDO
server's accesses run on goroutines of their own; dictionary watchers
and log records are asynchronous; `Close` abandons a callback that
blocks. Requires go-canbus v0.12.0; every subscription states its
overflow policy. Migration notes in docs/upgrading.md.

## v0.9.0 (2026-12-04)

Behaviour change: a PDO's access of its mapped objects is a reservation,
so `TPDO.Transmit` from a read hook of its own PDO fails with
`canopen.ErrBusy` instead of deadlocking the PDO, the node's SYNC and
`Close`; a SYNC sample that finds the access held counts in
`WindowMissed`, events and remote requests in the new `Busy`. The node's
own SYNC is processed off the SYNC producer, on a goroutine of its own,
with coalesced SYNCs counted (`Stats.OwnSYNCCoalesced`). Every event
queue of the master is bounded (`WithEventQueue`); a node's supervision
events are coalesced per kind and the replaced ones counted in
`Stats.EventsDropped`. Policy 1.8: COP-2 and COP-8 closed, COP-1
contained. Migration notes in docs/upgrading.md.

## v0.8.0 (2026-12-01)

Behaviour change: a node switches its services before its NMT slave
takes a new state, so it reports Operational (State, heartbeat, state
handler) only once its PDOs run, and other states only once they
stopped; the slave makes one transition at a time
(`nmt.WithTransitionHandler`). Entering Operational has no failure: an
unusable PDO configuration leaves that PDO inactive (logged).
`node` (CANopen FD) and `usdo` server: a USDO request received after an
NMT stop command is no longer answered; the server disables itself at
the command, in frame order (`usdo.WithStopFence`), instead of at the
state change that follows it.

## v0.7.2 (2026-11-30)

`node` and `sdo` server: an SDO request received after an NMT stop
command is no longer answered; the server disables itself at the
command, in frame order (`sdo.WithResetFence`), instead of at the state
change that follows it. `lss`: a restarted `FastscanSelect` listens twice
the longest answer time instead of widening its window by the number of
restarts, so restarts after lost frames cost no longer windows.

## v0.7.1 (2026-11-30)

`sdo` client: an initiate response of another kind than the request,
for the same object, is ignored as stale instead of failing the
transfer, so that a repeated download confirmation can no longer confirm
the next download of the object.

## v0.7.0 (2026-11-30)

Policy 1.7: decision points and their facts. `sdo`, `usdo`, `nmt` and
`lss` slaves and servers take `WithAuthorizer`, asked before an operation
a peer asks for has any effect, and report each decision (`WithEvents`,
`WithCommandHandler`, `WithDecisionHandler`); `node.WithNMTAuthorizer`.
Every identity is claimed (CAN names no sender). Application code runs
on a goroutine of its own, so `runtime.Goexit` in it no longer stops a
service. Breaking: `node.New` fails for server options of the server the
node does not have.

## v0.6.1 (2026-11-14)

Fixes from the policy 1.6 review, no API change. Input bounds: an SDO
client transfer that makes no progress ends, a USDO bulk download waits at
most the response timeout between two segments, EDS/DCF files and the
sub-objects of a dictionary are bounded, a NaN limit and a REAL32 value
beyond its range are refused. `node`: the services follow the NMT state
that holds, and the error behaviour of 0x1029 applies from Pre-operational
and Operational only. `lss`: `Configure` and `AssignAll` are one sequence.
Every `Close` waits for its goroutine, may be called from the service's
own handlers, and leaves services that send nothing and fail with
`ErrClosed`; `master`: `BootNetwork` after `Close` sends nothing,
`BootSlave` is cancelled by a network boot-up. Handlers, hooks and the
logger that do not return normally are logged and the service goes on.

## v0.5.2 (2026-11-14)

`sdo`: an abort for another object (a server's answer to a repeated or
late frame of an earlier transfer) no longer ends a transfer that waits
for its initiate response; on a bus that repeats or delays frames it
could fail several transfers in a row (go-canopen#26).

## v0.5.0 (2026-11-08)

Tested against recorded traffic of real Copley Controls drives and their
EDS. `dissect.Tracker` decodes node guarding answers with the toggle bit
clear as guard responses (they were heartbeats) and learns PDO COB-IDs
from SDO traffic (`PDO.Configured`); `eds.File.Validate` warns instead of
failing on mappable string objects. go-canbus v0.9.0.

## v0.4.1 (2026-11-04)

`sdo`: a segmented transfer retried on a bus that delays or reorders
frames could take a response to a stale request as its own and return
wrong data; the client discards responses received before each segment
request.

## v0.4.0 (2026-11-04)

Go 1.26 floor, go-canbus v0.8.0. SAST hardening: a malformed NMT frame no longer fences the
SDO server; USDO client uploads are limited (1 MiB default) and sizes of
4 GiB or more are refused instead of wrapped; LSS Fastscan stops against
a slave that acknowledges everything; the master's event queue is
bounded (`WithEventQueue`, `Stats.EventsDropped`); out-of-range values in
concise DCF, EDS literals and wide dictionary objects are refused instead
of truncated; `od.Dictionary.Add` refuses node-ID-relative defaults that
would wrap for node-ID 127; Fastscan repeats a step whose silence
contradicts an earlier answer with a doubled window, so late answers no
longer hide devices. Hostile-peer, fuzz and chaos tests added.

## v0.3.2 (2026-10-30)

`master`: `DownloadProgram` reads the program state before repeating a
step that timed out; a late answer no longer fails a software update or
leaves the new program stopped. `Scan` repeats a request that timed out
once, so that one late answer does not hide a device. `lss`: a slave
left in the configuration state by a lost selection acknowledgement no
longer takes the next device's node-ID.

## v0.3.1 (2026-10-30)

`master`: a network boot-up cancels the boot slave processes that run
when it starts, before its reset communication (the reset undid their
configuration and they failed with status K); a software update in
progress is completed rather than left with the program stopped.

## v0.3.0 (2026-10-29)

New packages `lss` (CiA 305 LSS master and slave with Fastscan and
AssignAll), `mpdo` (multiplexed PDOs, DAM and SAM, scanner and dispatcher
lists), `usdo` (the CANopen FD USDO client and server), `store`
(parameter persistence behind 0x1010/0x1011), `cdcf` (concise DCF) and
`program` (CiA 302-3 program download, device side). CANopen FD in `pdo`
(64-byte PDOs), `sync`, `emcy` (20-byte FD emergency) and `nmt`; the
synchronous window 0x1007 enforced for synchronous PDOs. `node` integrates
all of it: `WithLSS` (unconfigured start with node-ID 0xFF, node-ID
persisted in the store), MPDO producers and consumers for every PDO
configured as an MPDO, `WithFD` (USDO server in place of the SDO server),
`WithStore`, `WithProgram`. `master` is a CiA 302 manager with
`WithDictionary` (network boot-up, boot slave process with error status
letters, concise DCF, program download, store/restore requests), has an
LSS master (`LSS`, optional LSS step `WithLSSBoot`), MPDO list helpers,
and runs every procedure over USDO with `WithFD`. `dissect` decodes USDO
and FD emergencies. Fixed: a data race between concurrent NMT
subscriptions (shared filter option); an LSS configuration that could
reach a second slave left selected by a lost frame (`Configure` now
confirms the selection); boot-up events timed by processing instead of
reception (a late boot-up booted a slave twice); boot slave processes
failing on a single SDO timeout (the repeatable requests are retried);
`BootNetwork` returning "context canceled" when superseded by another
network boot-up (it returns that boot-up's result). Interoperability suite on
canopen-interop v0.2.0 (contract 1.1): LSS (go-canopen's master against
CANopenNode's and Lely's slaves, the three stacks' masters against
go-canopen nodes), MPDO DAM and SAM with Lely both ways, the CiA 302
boot-up (go-canopen's manager booting each stack's device, also with
the LSS step; Lely's boot master booting a go-canopen node), concise
DCFs byte-exact against Lely's dcfgen and dictionary dump, the SYNC
window (python canopen's RPDO sender; CANopenNode's and Lely's
devices); 1,620 scenarios, no failure (INTEROPERABILITY.md). Fixed,
found by it: `lss.Master.AssignAll` failed with `ErrNoNodeID` when the
last device took node-ID 127, and gave every node-ID to a device that
keeps answering Fastscan with a pending node-ID (Lely); a node answered
an SDO request received after an NMT reset command from its state
before the reset and lost the next one, and could answer a request
received during the reset before its boot-up message (new
`sdo.WithResetFence`, `sdo.WithFenced`, `sdo.Server.Fence` and
`nmt.WithBootUpHandler`,
used by `node`); the SYNC window was measured on the wall clock (now the
monotonic clock).

## v0.2.0 (2026-10-29)

Interoperability suite (`interop/`, `make interop`, Interop workflow on
amd64 and arm64) against CANopenNode, Lely CANopen and python canopen
through the canopen-interop v0.1.0 images: go-canopen as master/client of
each stack's device, each stack as master/client of a go-canopen node
(SDO, NMT, heartbeat, EMCY, PDO, SYNC, CiA 402 with python canopen's
BaseNode402), and the EDS checkers against the eds package; the matrix
and the known differences are in INTEROPERABILITY.md. Fixed, found by the
suite: an SDO block transfer of empty data that ends without a segment
(Lely's server on upload, python canopen's client on download) timed
out in go-canopen's client and server; both now accept it.

## v0.1.0 (2026-10-29)

First release. A pure Go CANopen (CiA 301) stack on go-canbus v0.7.0:
the object dictionary with hooks and watchers; SDO client and server
with expedited, segmented and block transfer; NMT master and slave with
both resets, heartbeat producer and consumer, node and life guarding;
PDOs with every transmission type, the CiA 301 reconfiguration rules and
remote configuration; SYNC, EMCY and TIME; a complete device (`node`)
built from a dictionary and gated by NMT state; a network manager
(`master`) with scan, boot procedure, DCF configuration, remote PDOs and
one ordered event stream; EDS/DCF (CiA 306) parse, validate, write and
dictionary conversion; a Go code generator; the CiA 402 drive profile
(simulated drive and controller); a frame dissector checked against
Wireshark. No interoperability results against other CANopen stacks
yet; nothing tested on real hardware.
