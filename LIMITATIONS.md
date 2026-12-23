# Limitations

What go-canopen does not do, or does differently from what one might
expect. Grouped into gaps and follow-ups, with what is not verified:
[ROADMAP.md](ROADMAP.md).

## Standards and conformance

- The CiA specifications (CiA 301, 302, 305, 306, 402, 1301) are
  documents of CAN in Automation, available to members. go-canopen is
  implemented from public material and the behaviour of open-source
  stacks; there is **no CiA conformance claim**, no conformance test run
  and no certification.
- Interoperability is tested against CANopenNode, Lely CANopen and
  python canopen on Linux vcan through the canopen-interop images
  ([INTEROPERABILITY.md](INTEROPERABILITY.md), with the known differences);
  only what their contract (1.2) exposes is covered: LSS (CANopenNode
  and Lely slaves, all three masters), MPDOs (Lely only), the CiA 302
  boot-up (go-canopen's manager with every stack's device; Lely's boot
  master), concise DCFs (Lely's generators) and the SYNC window (python
  canopen's RPDO sender; the RPDOs of CANopenNode's and Lely's devices)
  are; CANopen FD, store/restore, program download, TIME, node guarding
  and SRDO are not, and CiA 402 only against python canopen's
  BaseNode402.
- **No interoperability oracle for CANopen FD.** The reference stacks of
  canopen-interop (CANopenNode v4, Lely CANopen 2.3.5, python canopen
  2.4.1) do not implement CANopen FD in the versions used, and no
  independent USDO implementation or complete public trace was available
  to test against: the USDO, the FD emergency and the FD PDOs are tested
  against go-canopen itself only.
- **Nothing has been tested on real CAN hardware.** Every test runs on
  go-canbus's virtual bus or Linux vcan: no arbitration, bit timing, error
  frames, bus load or controller differences.

## Not implemented

- **CiA 302 beyond the network boot-up, configuration and program
  download**: no flying master and no redundancy (0x1F80 bit 5 is
  ignored), no SDO manager (CiA 302-5: dynamic SDO connections, 0x1F10
  and the SDO client channels it hands out), no DCF storage in 0x1F20
  (the concise DCF 0x1F22 is supported), no program download objects
  0x1F52..0x1F54 (verify application software, date and time). The public
  sources were insufficient to implement the flying master and the SDO
  manager without guessing their protocols.
- **CANopen FD**: remote (routed, 81h..FEh) USDO services are not
  supported (their layout with network-IDs is not public; a server
  ignores and counts them), nor transfers of several objects in one
  service, nor segmented transfers to several servers (bulk is used). The
  CiA 1301 object dictionary changes beyond the PDO length are not
  implemented. TIME and MPDOs stay classical frames on a CANopen FD
  network; node guarding does not exist there (no remote frames).
- **LSS**: the "slowscan" binary search over identify remote slave (Lely)
  is not implemented (Fastscan is); LSS bit timing is passed to the
  application's handlers, the stack never changes the bit rate itself.
- **One SDO server channel** per node (0x1200). Additional server
  channels (0x1201..) are not served, and the SDO client parameter
  objects (0x1280.., `od.Config.SDOClients`) are created but not used by
  the node.
- **Dynamic object dictionaries**, generic pre-defined connection set
  variants and the device profiles other than CiA 402 (CiA 401 I/O, 406
  encoders, 4xx...): applications define those objects themselves.
- **Error behaviour** 0x1029: only sub-index 1 (communication error) is
  applied by `node`.
- **Emergency consumer object** 0x1028 (the EMCY consumers a node
  configures) is not interpreted; `emcy.Consumer` takes its COB-IDs from
  options.

## Interpretations (public sources incomplete)

- **USDO segmented transfers**: the public sources show the bulk and
  expedited layouts only; the segmented initiate, segment, confirmation
  and end layouts and the counter rules are inferred by analogy (`usdo`
  package documentation, "Inferred"). They make go-canopen's client and
  server interoperate, not necessarily other stacks. The unit of the bulk
  processing time t_proc is unknown (`usdo.WithTProcUnit`); the client
  waits at most its response timeout between two bulk segments, whatever
  t_proc a server reports.
- **CANopen FD emergency layout**: CiA's CANopen FD poster and the
  HMS/Ixxat whitepaper disagree on the positions of the error register
  and the error code; `emcy.FDLayoutCiA` (the default) follows CiA,
  `FDLayoutRegisterFirst` HMS. Both ends must use the same layout; a
  device of the other layout is misread without any error. The status
  byte's encoding is not public (carried raw).
- **MPDO dispatcher entry**: the block size is read at bits 56..63 (Lely
  reads bit 54, apparently a slip; `mpdo` package documentation).
- **LSS** configure node-ID is addressed to every slave in the
  configuration state, and all slaves answer on one identifier: a master
  cannot tell an answer lost on the way from a slave that did not answer.
  `AssignAll` switches the slaves to waiting and checks with inquire
  node-ID before each selection, again after a lost selection
  acknowledgement, and inquires the whole address after it. A slave that
  stays in the configuration state through all of that (its waiting
  switches lost and its answers to every check lost) would take the next
  node-ID too. CAN retransmits a frame until it is received, so this needs
  a link that loses frames, as the chaos suite injects.
- **LSS**: where CANopenNode and Lely differ (order of switch state
  selective, Fastscan answered by unconfigured devices only, inquire
  node-ID answers the active node-ID, bit timing refusal codes), the
  `lss` package documentation lists the choice made.
- **CiA 302 boot-up**: the order and the error status letters A..O follow
  Lely lely-core's NMT master (CiA 302-2 is a member document). The LSS
  step of the boot-up (`master.WithLSSBoot`) assigns node-IDs by matching
  the expected identity (0x1F85..0x1F88); it does not check that a
  configured device already uses the node-ID. `lss.Master.Configure`
  confirms that only the addressed slave is selected before it
  configures, but a wrong assignment that happened anyway (two devices
  with one node-ID) is not repaired by a later boot-up: the LSS step only
  sees unconfigured devices.
- **Boot slave process retries**: SDO requests that time out are
  repeated (`BootTiming.SDORetries`), including writes of the concise DCF;
  an entry whose write is not idempotent (a command object) could be
  executed twice when only its confirmation was lost.

## Behaviour to be aware of

- **NMT transitions and their services**: a node switches its services
  before its NMT slave takes the new state (since v0.8.0), so it never
  reports Operational before its PDOs run; CiA 301 v4.0.2 9.4.2.2.3
  ("Transitioning to OPERATIONAL creates all PDOs") and Lely
  (`co_nmt_start_on_enter`: services, then state, then indication) agree.
  Two consequences: while a transition runs the node reports the state
  it leaves, so on leaving Operational its PDOs stop just before its
  heartbeat says so; and a state change waits for the one in progress
  (an application's `SetState` waits for an NMT command being executed).
  CiA 301 defines no failure of entering Operational: a PDO is valid or
  not (COB-ID bit 31), and a mapping error is refused when it is written
  (SDO abort 0604 0041h or 0604 0042h). A PDO whose configuration is not
  usable anyway (one loaded from a dictionary or store without those
  checks) is inactive and logged, and the node enters Operational with
  the others.

- **Evidence from real devices is recorded traffic of Copley drives
  only** ([testdata/captures](testdata/captures/README.md)): expedited SDO,
  node guarding, PDOs, EMCY, SYNC and CiA 402 state changes of three
  drives. Segmented and block SDO, SDO aborts, heartbeat, LSS, MPDO,
  TIME and CANopen FD have no recording of a real device; their
  independent evidence is the interop suite against software stacks.
- **`dissect.Decode` cannot tell a node guarding answer with the toggle
  bit clear from a heartbeat**: the frames are identical. Use a
  `dissect.Tracker`, which sees the request before it.
- **`dissect.Tracker` learns PDO COB-IDs from SDO traffic only**:
  11-bit COB-IDs of 0x1400..0x15FF and 0x1800..0x19FF sub-index 1 in
  expedited transfers it sees. A configuration made before the recording,
  by a DCF or by a segmented transfer is not known; PDO mappings are not
  decoded.
- **CiA 402 shortcut.** Recorded Copley drives go from Switch on disabled
  to Operation enabled on a single Enable operation controlword. `cia402.Drive`
  follows the state diagram (Shutdown, Switch on, Enable operation) and
  stays in Switch on disabled; with `StrictControlword` it refuses the
  write. A controller driving such a device works either way;
  `cia402.Path` gives the commands the diagram needs.

- **Node-relative defaults must fit node-ID 127.** `od.Dictionary.Add`
  refuses an `od.Variable` with `NodeIDRelative` whose default plus 127
  exceeds its data type (UNSIGNED8 0x81 and above), so no valid node-ID
  wraps it. With a node-ID above 127 (LSS "unconfigured", 0xFF) a default
  whose sum would overflow keeps its plain value.
- **Fastscan silence is "no".** A query unanswered within its window
  counts as no match, so an answer later than the window can hide a
  device. Where silence contradicts an earlier answer in a listing (a
  listed prefix), the step is repeated with the window doubled, up to
  8 times `WithFastscanTimeout`. A restarted `FastscanSelect` listens
  twice the longest time an answer took (its first query, which every
  candidate answers, waits up to 8 windows), from 1 to 8 times
  `WithFastscanTimeout`: a restart after lost frames, with answers in
  time, keeps the configured window. The first attempt
  listens the configured window (its first query re-sent
  `WithFastscanRetries` times), so a device that answers later than
  those windows together is not found: a device that is slow on every
  answer needs a longer `WithFastscanTimeout`.

- **Segmented SDO cannot detect corruption.** CiA 301 relies on the CAN
  CRC; a corrupted segment is stored as received. Block transfers with
  the CRC detect corruption; even there a corrupted command byte can turn
  a request into another valid one, and a corrupted initiate can disable
  the CRC for that transfer (`sdo` package documentation, "Error
  detection").
- **Block transfers without size and CRC rely on sequence numbers
  alone.** CiA 301 lets a block transfer indicate no size and use no CRC.
  Its acknowledgement carries no block number, so a receiver that got
  nothing of a block cannot tell a lost acknowledgement from a block
  lost whole. go-canopen repeats the acknowledgement only when the
  indicated size or the CRC would catch a skipped block; a transfer with
  neither ends in a timeout instead (`sdo` package documentation). Even
  so, a lost acknowledgement together with a segment of the previous
  block that the bus repeats out of order can repeat a block undetected.
  go-canopen's client and server always indicate the size and offer the
  CRC; against a peer that does neither, a device that must not store
  wrong data needs an application check.
- **A failed download can still be applied later on a reordering bus.**
  SDO and USDO servers act on each request when it arrives. When the bus
  holds back the last request of a download (an expedited download, the
  last segment) and loses the client's abort, the client reports the
  download as failed, and the request reaches the server after the
  client's next request: the server stores the failed download's data
  after the next transfer started. An upload that follows returns that
  data. CiA 301 and CiA 1301 have no sequence number across transfers to
  detect it; USDO session-IDs do not help, because the late request
  carries its own session-ID, which the server accepts. A device that
  must not see a value twice or late needs an application check (a read
  back, a counter). The `usdo` chaos test accepts exactly this case.
- **A repeated confirmation can confirm the next download of the same
  object.** The confirmation of an expedited or segmented download names
  only the object. When the bus repeats a download request (the server
  stores and confirms it twice) and holds the second confirmation back
  past the start of the client's next download of the same object, that
  download takes it as its own; when its own request was lost, it
  succeeds with the server still holding the earlier value. CiA 301 has
  no sequence number to tell the confirmations apart. A completed upload
  in between (a read back) excludes it: the client ignores a download
  confirmation while an upload waits, and the upload's response comes
  after every confirmation the server sent before it.
- **A repeated upload response can answer the next upload of the same
  object.** So can a response to an upload: when the bus repeats an
  upload request (the server answers it twice) and holds the second
  response back past the start of the client's next upload of the same
  object, that upload takes it as its own. It returns the value the
  object had at the earlier request, also when its own request was lost
  or not answered (a server in Stopped). CiA 301 has no sequence number
  to tell the responses apart. An application that must know the server
  answered now (a check that the node is stopped) reads an object it
  reads for nothing else, or one whose value it has just changed.
- SDO interpretations where CiA 301 leaves room (a new initiate abandons
  a running transfer, out-of-sequence block segments are ignored, short
  frames are zero-padded): listed in the `sdo` package documentation.
- PDO reconfiguration follows CANopenNode v4 with deviations: 29-bit
  COB-IDs accepted, sub-byte mappings supported, mapping lengths shorter
  than the data type refused, dummy entries refused in TPDOs (`pdo`
  package documentation).
- SYNC timing: the producer uses a `time.Ticker`; every SYNC is subject
  to Go runtime and OS scheduling latency (tens to hundreds of
  microseconds, more under load). Suited to cycle periods of
  milliseconds, not tight motion control loops. The same applies to
  heartbeats, inhibit times and event timers.
- TIME is converted in UTC (CiA 301 defines no time zone).
- The CiA 402 `Drive` is a deterministic simulation (a virtual axis with
  trapezoidal profiles) for tests and examples, not a motor controller.
  Its supported modes are PP, PV, PT, HM, CSP, CSV, CST.
- **Unconfigured nodes** (`node.WithLSS` with node-ID 0xFF) build their
  services at `New` but start them only when LSS (or `SetNodeID` and a
  reset) gives them a node-ID; until then they send nothing and execute
  only NMT reset commands. A node made unconfigured again by LSS keeps its
  services running but silent (NMT Initialising). The LSS settings are
  stored under the pseudo index 0x0000 of the parameter store.
- **CANopen FD nodes** serve the USDO instead of the SDO (both answer on
  580h + node-ID); a classical SDO client gets no answer from them.
  `master.WithFD` makes every master procedure use the USDO; `Master.SDO`
  still returns classical clients for classical devices.
- **SYNC window**: measured from the reception of each SYNC (its frame
  timestamp, or the time it was processed), so the Go scheduling latency
  of the consumer counts against the window.
- A node's SDO server is enabled just before its boot-up message (so
  that a master's immediate request is answered); if that message
  cannot be sent the node stays Initialising with the server enabled.
  The USDO server of a CANopen FD node is enabled at the same moment. It
  ignores the requests it processes before that; unlike the SDO server,
  which goes by the receive timestamp of a request, it answers a request
  that arrived just before the boot-up message when it gets to it only
  afterwards. It disables itself at an NMT stop command in frame order
  as the SDO server does (`usdo.WithStopFence`, since v0.8.0), but it
  is not fenced at an NMT reset command: a request that arrives right
  after a reset command can still be answered, from the dictionary
  before the reset, until the state change to Initialising disables the
  server (the SDO server is fenced at the command,
  `sdo.WithResetFence`).
- **A node answers node guarding while it produces a heartbeat.** A node
  whose dictionary has 0x100C and 0x100D runs the guarding responder
  whatever 0x1017 holds, although CiA 301 has a device use one error
  control service only (`nmt.GuardResponder` says so). Configure the
  heartbeat (0x1017) or the guarding by the master, not both; making the
  responder silent while 0x1017 is not 0 is planned for a later release.
- **Error behaviour 0x1029** changes the state from Pre-operational or
  Operational only: a node that is Initialising (resetting, or waiting
  for a node-ID) or Stopped stays as it is when a supervised node is
  lost. The state is read and then set in two steps: a reset that starts
  in between is not held back.
- **Close from a callback.** A handler, and a dictionary hook or watcher
  run by a service, may close that service, its node or the master: Close
  then does not wait for the goroutine the callback runs on. A handler
  that runs inside `Start` (the NMT state handler of the boot-up) closes
  the node or slave when `Start` is done, and `Start` returns `ErrClosed`.
  Since v0.10.0 Close does not wait for ever for a callback that blocks:
  it abandons it (the callback goes on on its own goroutine, the
  dictionary refuses the writes it makes from then on, and it is counted
  in `HandlerAbandoned` or `Abandoned`) and delivers queued events for at
  most one second. An abandoned callback is not stopped: Go cannot stop a
  goroutine, so its goroutine and what it holds stay until it returns,
  and the application's own resources it uses are the application's to
  release.
- **Bounded delivery drops events.** Since v0.10.0 a handler that does
  not keep up loses the oldest events waiting for it (counted in
  `EventsDropped`, announced with `LostBefore`), and the frames the bus
  dropped before a delivered one are announced the same way. A handler
  that must see every event keeps up (returns at once, and queues the
  work itself) or sets a larger `WithEventQueue` (the 256 of
  `sdo.WithEvents`, `usdo.WithEvents`, `lss.WithDecisionHandler` and
  `master.WithSecurityHandler` are fixed). Dictionary watchers see
  the latest value of a sub-object that changed several times before
  they ran (`od.WatcherStats.Coalesced`); an RPDO whose writes wait for a
  slow hook applies the latest PDO (`RPDOStats.Coalesced`).
- **Bounded waits refuse or go on.** The NMT slave waits at most
  `nmt.WithHandlerTimeout` (default 1 s) for its Authorizer and its
  transition, reset and boot-up handlers: past it a command is refused
  (`ErrLateDecision`) or the transition, reset or boot-up goes on, and
  that handler is not called again until the late call returned
  (`HandlersSkipped`; an Authorizer still running refuses with
  `ErrBusy`). A parameter store transaction that does not end within
  `node.WithStoreTimeouts` fails with `node.ErrStoreUncertain`: whether
  the parameters were saved is not known, and every store transaction is
  refused (`ErrBusy`, SDO abort 0800 0021h) until the store's call
  returns; `ErrStoreUncertain` also reports a `Save` that failed, since
  it can have replaced the values first. An SDO server whose Authorizer
  let four decisions pass their deadline without returning, or a node
  with four hooks abandoned at its resets still running, refuses the next
  one with 0800 0021h (`sdo.ServerStats.Busy`); a USDO server counts them
  as sessions (`AbortBusy`). A reset that cannot load the stored parameters in time goes on
  with the dictionary's values (`node.Stats.StoreResetSkipped`). A clock
  of the application (`pdo.WithClock`, `emcy.WithFDClock`,
  `timestamp.WithClock`) that does not answer within the package's
  `DefaultClockTimeout` is replaced for that call by the system clock
  (PDO) or by time 0 (EMCY), or skips that message (TIME), and is not
  called again until it returned.
- **A hook is not undone.** A USDO transfer that ends while its access
  runs (the client aborts it or reuses the session, the server aborts
  it, or is disabled or stopped), and an SDO transfer whose server is
  disabled or stopped, writes nothing to the dictionary, but a write hook
  that already ran, or still runs, has had its own effects. The SDO server
  handles one message at a time: an abort that arrives while a decision or
  hook runs is handled after it.
- **Services from an `lss.AssignHandler` wait.** The handler of
  `lss.Master.AssignAll` runs while the run goes on, and the services it
  calls wait until the run ended (since v0.12.0; before, they were part of
  it and the run waited for them). A master runs the handler of one
  `AssignAll` at a time; the assignments of another call meanwhile are
  returned and counted, not handed to its handler.
- **Callbacks that do not return normally** are stopped and logged
  (`callback did not return normally`, OBSERVABILITY.md) where the
  library calls them on its own goroutines, and in the handler calls of
  `Start`, `SetState` and `Reset`. Not stopped: a dictionary hook or
  watcher run by the application's own `Read`, `Write`, `Set` or `Reset`
  call (it ends that call); the callbacks of a `cia402.Drive` used
  without a node; a `canopen.Bus` implementation; a `program.Handler` or
  `store.Store` called outside a remote access (`New`, `SaveParameters`,
  `RestoreDefaults`).
- **Operations racing Close.** A single frame an application sends itself
  (`emcy.Producer.Send`, `syncobj.Producer.Send`, `timestamp.Producer.Send`,
  `nmt.Master`, a `pdo.Sender`) and that is already being sent when Close
  is called is still sent, within its send timeout of 1 s; calls made
  after Close fail with `ErrClosed`. An SDO or USDO transfer, a TPDO
  `Transmit`, an MPDO waiting for its inhibit time, an NMT reset, a
  network boot-up, a boot slave process and a scan end with `ErrClosed`.
- The heartbeat consumer restarts its supervision at a reset
  communication (each supervised node waits for its first heartbeat
  again); a node lost before the reset is no longer reported as lost and
  its resumption is not reported.
- Since v0.7.0 the application code a service calls (handlers, hooks,
  watchers, decisions) runs on a goroutine of its own while the service
  waits, so that one calling `runtime.Goexit` does not end the service:
  each such call costs a goroutine hand-off (microseconds, scheduler
  dependent; an expedited SDO round trip on the virtual bus takes about
  twice as long with a hook on the object as without). A PDO makes one
  per received or transmitted PDO for all its mapped objects, an SDO,
  USDO or MPDO server one per dictionary access, each only when the
  access runs a hook or watcher of the application: the library's own
  watchers (those of the PDOs, heartbeat, SYNC, TIME and EMCY services)
  do not count, and an access without one runs on the service's
  goroutine as in v0.6.4 (`sdo` and `pdo` `TestUnsetPathAllocations`).
  Whether an access runs the application's code is decided from the
  hooks and watchers registered when it starts: a hook or watcher
  registered while the access is in progress may run on the service's
  goroutine for that access (a panic is still stopped and logged; a
  `runtime.Goexit` would end the service). A node passes a received
  SYNC to its PDOs on the SYNC consumer's goroutine (`QueueSync`), so
  that the synchronous window of the SYNC is in force when the next RPDO
  is received; since v0.10.0 a PDO whose mapped objects have a hook of
  the application processes it on the PDO's own goroutine, so that one
  PDO's hook delays no other PDO.

## Decision points

SECURITY.md ("Decision points") documents the four decision points
(SDO, USDO, NMT, LSS). What has none, and why:

- **No authenticated peer, anywhere.** CAN frames carry no sender
  (SECURITY.md, "No peer identity"): every decision is about the
  operation and the identity the peer claims, never an authenticated
  principal. go-canbus, the layer below, has no security capability to
  offer: its receive filters select frames by identifier, which
  identifies no sender.
- **Objects with a special effect are SDO downloads.** Store and restore
  parameters (0x1010, 0x1011, the "save" and "load" signatures), the
  COB-IDs of SYNC (0x1005) and EMCY (0x1014), the error history (0x1003,
  cleared by writing 0), the PDO communication and mapping parameters
  (0x1400..0x1BFF) and the other objects are decided by the SDO (or USDO)
  Authorizer on their index and sub-index, like any other object. There
  is no decision point per object beside it; the dictionary's write
  hooks (`od.OnWrite`) remain the place for the application's own checks
  of a value. The node-ID and the bit timing change by LSS (decided by
  the LSS Authorizer) or by the application.
- **The cyclic path decides nothing per frame.** RPDOs, MPDOs, SYNC,
  TIME, heartbeat and node guarding, and TPDOs sent on a remote request
  (transmission types 252 and 253) call no decision point: a decision per
  frame would put application code on a path bounded by the SYNC period
  and the bus's frame rate, and could not tell one sender from another.
  What they do was decided when they were configured (the PDO
  parameters, written by SDO and so decided by the SDO Authorizer) and
  when the node entered Operational (an NMT start, decided by the NMT
  Authorizer). Per frame they apply that configuration and report what
  they detect: `pdo.RPDOStats` short, long, outsideWindow (after the SYNC
  window) and writeErrors; `syncobj.ConsumerStats` lengthErrors and
  counterErrors (a SYNC counter that does not follow); a frame on a
  COB-ID no service is configured for is not received at all. A second
  sender on a PDO's COB-ID is not detectable.
- **Exemptions.** NMT commands for other nodes and malformed NMT frames
  are not asked about (they are not executed); an unconfigured node
  executes only resets, and asks about those. LSS switch state (global
  and selective), Fastscan, identify and inquire services are not asked
  about: they change only the LSS state or answer with the slave's
  identity, as CiA 305 requires of whoever asks. A node guarding request
  is answered as CiA 301 requires.
- **The master decides nothing a peer asks.** It executes no operation
  a node requests: emergencies, heartbeats, boot-up messages and SDO
  responses are facts it reports (`master.Event`, `Stats`). A boot-up
  message, also one sent by another node in its name, starts the CiA 302
  boot procedure of that node when 0x1F80 and 0x1F81 configure one; the
  application chooses that by the configuration and sees each boot-up
  (`EventBootUp`) and result, but cannot refuse a single procedure. What
  the master sends is what the application calls: there is no table of
  allowed operations, which the application enforces at its own calls.
- **NMT has no refusal on the wire.** A refused command is discarded; the
  master learns of it only from the state the heartbeat or node guarding
  reports.

## EDS and DCF (CiA 306)

- Modular-device sections (`[SupportedModules]`, `[MxSubExtxxxx]`,
  ...), tool sections and vendor extensions are kept verbatim in
  `File.Unknown`, **not interpreted**: no modular device is assembled.
- Objects below 0x1000 (DEFTYPE and DEFSTRUCT definitions) are skipped:
  variables of custom or structured data types cannot be held.
- Comments, blank lines, key order in standard sections, the spelling of
  numbers and duplicate keys (the last wins) are not kept by a round trip.
- Text is kept as the file's bytes (no Latin-1 conversion).
- Limits apply to integer and float types only. A float value or
  default may be `NaN`, `Inf` or `-Inf`; a float limit may be infinite
  but not NaN (an error of `Validate` and of the build). A finite REAL32
  literal beyond the range of REAL32 is an error, not rounded to ±Inf.
- Files are read up to 16 MiB, and a dictionary is built with at most
  65536 sub-objects (compact storage counted expanded); both bounds are
  fixed. The string and domain value bytes that the compact expansion
  copies are bounded by `BuildOptions.MaxCompactBytes` (1 MiB by
  default).
- `codegen` does not support limits with `$NODEID`.
- A mappable VISIBLE_STRING, OCTET_STRING or UNICODE_STRING (the Copley
  Accelnet EDS has 15) is a warning: CiA 306 allows it, but this
  library's PDOs map fixed-length types only (`pdo.ValidateEntry`). A
  mappable DOMAIN is an error.
- An `NrOfRXPDO`/`NrOfTXPDO` that does not match the PDO objects is a
  warning, not an error (as Lely CANopen and python canopen accept such
  files).

## Master

- `Scan` reads 0x1000 and 0x1018 by SDO with a short timeout, repeated
  once: a node whose SDO server is not answering (Stopped) is not found,
  and neither is one that misses both tries; a node that is not found is
  not an error.
- `Configure` writes entries in order with a single SDO channel per node;
  the CiA 302 boot-up checks the configuration date and time (0x1020
  against 0x1F26/0x1F27) and stores the configuration with
  `WithStoreAfterConfigure`; `Configure` itself does neither.
- A boot procedure interrupted by a new boot-up ends without an event;
  only the new procedure reports.
- `BootSlave` is cancelled by a network boot-up that starts while it
  runs (the reset of that boot-up would undo what it configured): it
  returns an error that matches `context.Canceled`, and the network
  boot-up boots the slave again.
- An in-progress `BootNetwork`, `BootSlave` or `Scan` ends at `Close`
  with an error that matches both `canopen.ErrClosed` and
  `context.Canceled` (the latter is what they returned before v0.6.1).
