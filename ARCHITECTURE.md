# Architecture

go-canopen is a pure Go (no cgo) CANopen implementation on top of
[go-canbus](https://github.com/otfabric/go-canbus). It is layered so that
each CiA 301 service can be used and tested on its own, and so that a
complete device (`node`) and a network manager (`master`) are only
compositions of those services.

```
 ┌───────────────────────────────────────────────────────────────────────────┐
 │ applications: devices, network managers, tools (canopenctl), generated   │
 │ code (codegen)                                                            │
 ├─────────────────────────────────────┬─────────────────────────────────────┤
 │ node: a device from a dictionary    │ master: network manager (NMT, boot, │
 │  (services chosen from the objects, │  CiA 302 manager: network boot-up,  │
 │  NMT gating, CiA 301 emergencies,   │  configuration, program download,   │
 │  MPDOs, LSS slave, CANopen FD mode, │  LSS master, scan, remote PDOs,     │
 │  store/restore, program download,   │  SDO/USDO access, one event stream) │
 │  CiA 402 drive)                     │                                     │
 ├────────┬────────┬────────┬────────┬─┴──────┬────────┬─────────┬──────────┤
 │ sdo    │ usdo   │ nmt    │ pdo,   │ sync,  │ lss    │ store,  │ cia402   │
 │ client,│ client,│ slave, │ mpdo   │ emcy,  │ master,│ cdcf,   │ drive,   │
 │ server │ server │ master,│ TPDO,  │ time-  │ slave  │ program │ control- │
 │        │ (FD)   │ heart- │ RPDO,  │ stamp  │        │         │ ler      │
 │        │        │ beat,  │ MPDO,  │        │        │         │          │
 │        │        │ guard  │ rules  │        │        │         │          │
 ├────────┴────────┴────────┴────────┴────────┴────────┴─────────┴──────────┤
 │ od: object dictionary (objects, values, access, limits, defaults,        │
 │     read/write hooks, watchers)            eds: EDS/DCF ⇄ od.Dictionary  │
 ├───────────────────────────────────────────────────────────────────────────┤
 │ canopen (core): NodeID, COBID, predefined connection set, DataType       │
 │  codec, AbortCode/AbortError, NMT states and commands, Bus, errors       │
 ├───────────────────────────────────────────────────────────────────────────┤
 │ go-canbus: canbus.Bus (fan-out, subscriptions with filters) on SocketCAN, │
 │  slcan or the virtual bus; classical CAN and CAN FD frames                │
 └───────────────────────────────────────────────────────────────────────────┘
   dissect: frames → CANopen messages (passive)
```

## The bus

Every service takes a `canopen.Bus`:

```go
type Bus interface {
    Send(ctx context.Context, f *canbus.Frame) error
    Subscribe(opts ...canbus.SubscribeOption) (*canbus.Subscription, error)
}
```

`*canbus.Bus` implements it on every go-canbus transport. Each service
subscribes with a kernel-style filter for the COB-IDs it needs (SDO
server: 0x600+node; heartbeat consumer: 0x700..0x77F; ...), so services
share one bus without seeing each other's traffic. A node does not
receive its own transmissions, as on a real bus: two peers in one process
need two buses (two virtual ports, or two SocketCAN sockets). The node
processes its own SYNC through its gated bus (below).

## Core package `canopen`

Shared types only, no goroutines: `NodeID` (1..127), `COBID` (CAN-ID plus
the flag bits 31/30/29 of the communication objects), the predefined
connection set (`FuncNMT` .. `FuncHeartbeat`, `DefaultTPDO`,
`DefaultRPDO`, `Classify`), `DataType` with `Encode`/`Decode`/
`ParseValue`/`FormatValue` (little-endian, CiA 301 7.1), `AbortCode`
(also the error the dictionary returns, so an SDO server forwards a
refusal unchanged) and `*AbortError`, `NMTState`/`NMTCommand`, and the
sentinel errors ([ERRORS.md](ERRORS.md)).

## Object dictionary (`od`)

A `Dictionary` holds `Object`s (VAR, ARRAY, RECORD, DOMAIN) of
`Variable`s and their current values. It distinguishes:

| Access | Calls | Checks | Hooks | Watchers |
|--------|-------|--------|-------|----------|
| Remote (from the bus: SDO server, RPDO) | `Read`, `Write` | access right, length, limits | read hooks, write hooks (may refuse with an `AbortCode`) | yes |
| Local (the application) | `Get`, `Set`, `GetValue`, `SetValue`, `GetUint`, `SetUint` | data type length | no | yes |

- **Write hooks** (`OnWrite(index, sub, h)`, `sub = -1` for every
  sub-index) are how services enforce CiA 301 rules on remote writes: PDO
  reconfiguration (`pdo.Protect`), EMCY/SYNC/TIME COB-ID changes, 0x1016
  duplicates, 0x1019 while SYNC runs, CiA 402 controlword and mode
  checks. Specific hooks run before index-wide ones, in registration
  order.
- **Read hooks** (`OnRead`) compute values on demand.
- **Watchers** (`Watch`) see every successful change, remote or local,
  after it is stored: services follow their parameters through them (a
  new 0x1017 changes the heartbeat period at once, a new PDO COB-ID
  resubscribes).
- `OnRead`, `OnWrite` and `Watch` return a function that removes the
  hook. Every service removes what it installed when it is closed, so a
  dictionary can be handed to a new node after the old one closed;
  `HookCount` reports the number registered (diagnostic; a node test
  checks it stays stable over repeated create/close cycles).
- Hooks and watchers run **without the dictionary lock**: they may read
  and write the dictionary. Watchers run on the goroutine that made the
  change.
- `Reset(from, to)` restores defaults (as the NMT resets do);
  node-ID-relative defaults (`$NODEID+x`) follow `SetNodeID`.
- `od.Standard(Config)` builds the CiA 301 communication objects in
  their default configuration.

## Services

Every long-running service follows one pattern:

- `NewX(bus, ..., opts...)` validates and reads its configuration (from
  options, or from the dictionary with `WithDictionary`), installs its
  write hooks, and does nothing on the bus.
- `Start()` subscribes **before it returns** (no frame is missed after
  it) and runs one goroutine. A second `Start` fails with `ErrBusy`,
  except for the `pdo` TPDO, RPDO and Listener, where it does nothing and
  returns nil; `Start` after `Close` fails with `ErrClosed`.
- `Close()` stops the goroutine, waits for it, and removes the hooks and
  watchers. It is safe to call more than once and from several
  goroutines: every call returns only when the goroutine has ended. After
  it the service sends nothing and its operations fail with `ErrClosed`;
  what was in progress ends with `ErrClosed` (LIMITATIONS.md lists the
  single frames that are still sent). Since v0.10.0 its wait for the
  application's code is bounded: a handler, hook, decision, clock or
  store call still running is abandoned (it goes on on its own
  goroutine, the dictionary refuses the writes it makes from then on,
  `callback.IsAbandoned`) and counted (`HandlerAbandoned`, `Abandoned`),
  and queued events are delivered for at most one second
  (`deliver.DefaultCloseTimeout`).
- Handlers (`WithHandler`, `WithHeartbeatHandler`, ...) never run on the
  goroutine that receives frames, supervises or keeps time (since
  v0.10.0). Each service hands its events to a delivery queue
  (`internal/deliver`): one goroutine per queue calls the handler, one
  call at a time, in order; the queue is bounded (`WithEventQueue`,
  `DefaultEventQueue`), and when full it drops its oldest event, counts
  it (`EventsDropped`) and announces it with the next delivered event
  (`LostBefore`). A handler may call the service's methods, and `Close`,
  which then does not wait for it (the goroutine is recognised by its
  identifier, `internal/goid`).
- Application code the service must wait for (a decision, a transition,
  reset or boot-up handler of the NMT slave, a dictionary hook run by a
  service, a clock, a store transaction) is called through
  `internal/callback` on a goroutine of its own, with a bounded wait:
  the NMT slave's handlers and Authorizer `nmt.WithHandlerTimeout`; the
  PDO, EMCY and TIME clocks `DefaultClockTimeout`; the parameter store
  `node.WithStoreTimeouts` (an abandoned transaction is
  `ErrStoreUncertain`, and keeps the store's reservation until it
  returns); a dictionary hook the service's `Close`. An abandoned call
  occupies its slot (`callback.Slot`) until it returned; when the slot is
  full the next calls are not made, and counted. The slots of an SDO
  server (four decisions, four hooks) and the queue of its events are
  shared by the servers a node makes one after another
  (`internal/sdoshare`). A USDO access keeps its place among
  `WithMaxSessions` until its code returned, and ends with its transfer:
  `callback.Fate` abandons it when the client aborts, reuses the session,
  or the server is disabled, and the dictionary's commit checks that in
  one step with the change (`callback.BeginCommit`). A server that is
  disabled starts a new generation (`callback.Term` of the SDO server, the
  USDO server's `gen`): transfers and requests of an earlier one have
  ended, whether or not a message arrived meanwhile. The error a callback
  returns, and the value it panics with, are the application's code too:
  they are inspected and formatted on the callback's goroutine, and only
  codes and text leave it. That goroutine reports the service
  goroutine's identifier (`goid.ActFor`), so that a `Close` from the
  callback still does not wait for itself. When the callback panics or
  calls `runtime.Goexit` it is stopped there and logged with its stack,
  with none of the service's state locks held, and the service goes on.
  A dictionary access that runs no hook of the application stays on the
  service's goroutine: package `od` answers, through `internal/odcode`,
  whether an access does, counting as the library's own the hooks and
  watchers marked with `callback.Library` (the PDO, heartbeat, SYNC,
  TIME and EMCY services' watchers, and a node's SYNC handler). A
  decision (`callback.Decide`) that panics or calls `runtime.Goexit`
  refuses (`ErrDecisionFailed`), and so does one that allows after its
  context ended (`ErrLateDecision`).
- Where application code would otherwise share a goroutine with other
  peers' traffic, the service splits it: an RPDO writes its mapped
  objects on a goroutine of its own, so its deadline monitoring (EMCY
  0x8250) goes on, and a PDO that waits is replaced by the next one
  (`RPDOStats.Coalesced`); the USDO server runs each access on a
  goroutine of its own, at most `WithMaxSessions` at a time; a node's
  received SYNC is handed to each PDO (`QueueSync`), so one PDO's hook
  delays no other PDO.
- Dictionary watchers run on a goroutine of the dictionary's own
  (`od` notifier), never on the writer's; a sub-object that changes
  again before its watchers ran is delivered once with its latest value
  (`od.WatcherStats.Coalesced`), so what waits is bounded by the
  dictionary's size. `Dictionary.SyncWatchers` waits for the changes
  made before it.
- The logger of every service is wrapped (`callback.Logger`): records
  are handed to a goroutine of their own through a bounded queue and
  never block the caller; records dropped there are counted
  (`node.Stats.LogsDropped`).
- Every bus subscription states its overflow policy (go-canbus v0.12.0,
  whose default is DropOldest). Request/response protocols, whose state
  expects the oldest frame waiting (SDO server and client, USDO server
  and client, LSS master and slave), use DropNewest: a frame that finds
  the queue full is the one dropped, and the protocol's timeout or abort
  handles it. Latest-state streams (NMT commands and heartbeats, node
  guarding, SYNC, TIME, EMCY, RPDO, MPDO, the TPDO's remote requests,
  the PDO listener, the master's error-control monitor) use DropOldest,
  and the services count the frames the bus reports lost before a
  delivered frame (`Frame.LostBefore`: `RPDOStats.Dropped`,
  `emcy.ConsumerStats.Dropped`, `mpdo.ConsumerStats.Lost`,
  `pdo.ListenerStats.Lost`, and the events' `LostBefore`).
- The service goroutines read their subscriptions with `Receive` (EMCY
  consumer, NMT slave) or, in a select loop beside timers and wake-ups,
  with `Ready` and `TryReceive`, one frame per value from `Ready` (go-canbus
  v0.14.0; `Frames` is deprecated there). Either way a loss is announced
  on the frame that follows it.
- The services with one goroutine share their Start/Close state
  (`internal/lifecycle`).
- `Stats()` returns a JSON-taggable snapshot of counters
  ([OBSERVABILITY.md](OBSERVABILITY.md)).

The SDO client is not a goroutine: transfers run on the caller's
goroutine and are serialised per client; it keeps one subscription for
its lifetime. The SDO server runs one goroutine per channel, one transfer
at a time.

## Node (`node`)

`node.New(bus, d)` looks at which objects the dictionary has and builds
the services accordingly: NMT slave, SDO server and EMCY producer always;
heartbeat producer with 0x1017, consumer with 0x1016; guarding responder
with 0x100C/0x100D; SYNC consumer with 0x1005, producer with 0x1006 and
0x1019 too; TIME with 0x1012; every RPDO and TPDO whose two parameter
objects exist; an MPDO producer or consumer for every PDO whose mapping
sub-index 00h is 0xFE (SAM) or 0xFF (DAM), at `New` and whenever a
mapping becomes an MPDO later (a dictionary watcher; the classical PDO
service of that number is then inactive, `pdo` treats MPDO mappings as
such); a CiA 402 drive with `WithDrive`; an LSS slave with `WithLSS`;
the parameter store with `WithStore`; the program download objects with
`WithProgram`.

### CANopen FD mode

`node.WithFD` passes the FD option to every service (`pdo.WithFD`,
`syncobj.WithFD`, `emcy.WithFD` with logical device, CiA specification
and clock, `nmt.WithFD`) and replaces the SDO server by a `usdo.Server`:
both would answer on 580h + node-ID. The USDO server is long-lived: it is
enabled and disabled with the NMT state like the SDO server, disables
itself at an NMT stop command in frame order (`usdo.WithStopFence`, the
stop part of `sdo.WithResetFence`) and follows the node-ID at resets
(`SetNodeID`). The guarding responder is left out
(CAN FD has no remote frames). `master.WithFD` does the same on the
manager side and routes every procedure that accesses a node's
dictionary through an internal access interface backed by the master's
USDO client (USDO aborts are reported as SDO aborts), so the CiA 302
boot-up, configuration and program download (bulk transfer) work
unchanged on a CANopen FD network.

### LSS and unconfigured nodes

With `WithLSS` the node builds an `lss.Slave` from 0x1018 with handlers
wired to itself: configure node-ID sets the NMT slave's pending node-ID;
an unconfigured device that leaves the LSS configuration state resets
communication on its own (CANopenNode's behaviour); after every reset
the LSS slave learns the applied node-ID; store configuration writes
the pending settings under the pseudo index 0x0000 of the parameter
store, which `New` reads back. A dictionary node-ID of 0xFF starts the
node unconfigured: the NMT slave stays in Initialising without boot-up
and executes only reset commands, and the node builds its services with
a placeholder node-ID but starts them only in the reset that applies a
real node-ID (`deferred`), re-reading what they cached at construction
(the EMCY COB-ID).

### NMT gating

The NMT slave's transition handler (`nmt.WithTransitionHandler`)
enables and disables the services as CiA 301 table 79 requires, before
the slave takes the new state; the slave makes one transition at a time.
So `Node.State`, the heartbeat producer and the guarding responder, which
read the slave's state, and the node's state handler, which runs after
the slave took it, never report a state whose services do not run yet
(since v0.8.0; before, the slave took the state first and the node
followed it in its state handler):

| State | SDO server | PDOs | EMCY, SYNC, TIME producers | Heartbeat, guarding |
|-------|------------|------|-----------------------------|---------------------|
| Initialising | no | no | suppressed | no heartbeat |
| Pre-operational | yes | no | yes | yes |
| Operational | yes | yes | yes | yes |
| Stopped | no | no | suppressed (counted in `Stats.Suppressed`) | yes |

The SDO server and the PDOs have `SetEnabled`, which cannot fail: a PDO
whose configuration is not usable is inactive from the moment its
configuration is read, and the node enters Operational with the others. The EMCY, SYNC and TIME
producers send through a *gated bus*: a `canopen.Bus` wrapper that drops
(and counts) frames while the node is not Pre-operational or Operational,
and that hands the node's own SYNC frames to its PDOs. The SDO server is
created enabled just before each boot-up message, because the boot-up
announces Pre-operational and a master may send its first SDO request as
soon as it sees it. MPDO producers send through the gated bus as well;
MPDO producers and consumers are enabled in Operational only.

### SYNC and the synchronous window

A SYNC received by the node's SYNC consumer carries the end of its
synchronous window (0x1007, measured from the frame's reception); the
node passes it to every RPDO and TPDO (`OnSyncWindow`): a synchronous
TPDO not sent before the end is discarded (`WindowMissed`), an RPDO
received after it is discarded until the next SYNC (`OutsideWindow`).
The node's own SYNC (its SYNC producer) opens the window at the time of
processing.

### Resets

The slave runs a reset as Initialising → dictionary restore (reset node:
0x2000..0x9FFF, then 0x1000..0x1FFF; reset communication: 0x1000..0x1FFF)
with a pending node-ID applied first → reset handler → boot-up message →
Pre-operational. The node's reset handler gives the heartbeat producer
and the guarding responder the new node-ID, restarts the heartbeat
consumer's supervision, clears the error state and renews the SDO server
(it reads its COB-IDs at start; in FD mode the USDO server takes the new
node-ID instead), loads the stored parameters of the reset areas, and
tells the LSS slave the applied node-ID. The other services need
nothing: they see the restored values through their watchers.

### Emergencies

The node raises the CiA 301 communication emergencies itself (heartbeat
or life guarding loss 0x8130 with the 0x1029 error behaviour, PDO length
0x8210/0x8220, RPDO timeout 0x8250, SYNC length 0x8240, the drive's
codes) and clears each when its cause disappears.

## Master (`master`)

A `Master` composes an NMT master, a heartbeat consumer (state of every
node, supervision with `Monitor`), an EMCY consumer, SYNC and TIME
producers, an optional heartbeat producer, and a cached SDO client per
node. Everything it observes becomes an `Event` on **one handler**,
delivered in order on the master's own goroutine through a queue
(two queues bounded by `WithEventQueue`: frame-driven events, oldest
dropped and counted; the master's own results and supervision events,
a node's supervision events coalesced per kind, oldest dropped when
full, both counted), so the handler may itself call the master (SDO, NMT) without
stalling the network services. Boot procedures (`SetBoot`) run in a
goroutine per node, started by a boot-up; a new boot-up cancels the
running one, whose end is then not reported. `Configure` writes entries
(PDO parameters grouped per PDO and written with `pdo.Configure` in the
CiA 301 order; EMCY/SYNC/TIME COB-ID changes released first). The
master also owns an LSS master (`LSS()`), started and closed with it,
and, with `WithFD` or `WithUSDOClient`, one USDO client (`USDO()`).

### CiA 302 manager

With `WithDictionary` the master builds a `node.Node` on the manager's
dictionary (its own NMT slave, SDO server, heartbeat producer...) and is
driven by the manager objects 0x1F80..0x1F89. At every boot-up of that
node with 0x1F80 bit 0 set, the network boot-up runs: the optional LSS
step (`WithLSSBoot`: Fastscan, node-ID by expected identity, repeated
while a round assigns node-IDs; boot-ups during the step are not
booted), the reset of the slaves, then one boot slave process per slave
(goroutines of the master, in the order of Lely lely-core's NMT master:
identity, software check and program download, configuration date check,
restore, concise DCF, store, error control, NMT start), the wait for the
mandatory slaves, and Operational. Results are events with the CiA 302
error status letters.

## EDS, code generation, dissection

`eds` parses CiA 306 files into a model that round-trips through `Write`,
validates them into diagnostics, and converts to and from an
`od.Dictionary`. `codegen` generates typed Go from that model (golden
files in `internal/golden`, regenerated by `make generate`). `dissect`
decodes frames without state (`Decode`) or follows SDO transfers
(`Tracker`); it does not use the services.

## Concurrency summary

| Object | Safe for concurrent use | Goroutines |
|--------|-------------------------|------------|
| `od.Dictionary` | yes (RWMutex; hooks and watchers run unlocked) | none |
| `sdo.Client` | yes; transfers serialised | none (caller's) |
| `sdo.Server`, nmt, pdo, sync, emcy, timestamp services, `mpdo.Consumer`, `lss.Slave`, `usdo.Server` | yes | one each after `Start` |
| `mpdo.Producer`, `lss.Master` | yes; requests serialised | none (caller's) |
| `usdo.Client` | yes; several transfers at once (sessions) | one dispatcher |
| `node.Node` | yes | its services' plus the drive loop |
| `master.Master` | yes | its services', the event dispatcher, one per running boot procedure |

Tests run with the race detector and check for goroutine leaks
([TESTING.md](TESTING.md)).
