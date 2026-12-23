# Upgrading

Notes for the releases whose behaviour changes need action from the
application. RELEASE.md lists every change.

## To v0.12.0

No exported identifier is removed or changed. The changes below are
changes of behaviour, and no option restores the behaviour before.

### An Authorizer must end with its context

A decision still running at its deadline keeps a place until it returns.
An SDO server (a node's: all of them, over its resets) has four, and then
refuses every transfer that needs a decision with abort 0x08000021
(`sdo.ServerStats.Busy`); a USDO server has `usdo.WithMaxSessions`,
shared with its dictionary accesses, and then refuses with
`usdo.AbortBusy`. Pass the context on to whatever the decision waits for:

```go
sdo.WithAuthorizer(func(ctx context.Context, req sdo.Request) error {
	select {
	case err := <-ask(ctx, req):
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
})
```

Dictionary hooks that a node's reset overtook have four places of their
own; a hook that waits for something needs a bound of its own.

### A USDO transfer that ended writes nothing

When the client aborts a transfer or reuses its session, the server
aborts the session, or the server is disabled, stopped or reset, while the transfer's decision or write hook runs, the
value is not written; before, only the answer was dropped. A write hook
that acts on the application's own state has acted already: apply such
effects from a watcher (`od.Dictionary.Watch`), which runs for the values
stored only.

The same holds for an SDO transfer when the server is disabled or
stopped: it writes nothing and is not answered, also when the server is
enabled again before the transfer's next message.

### Handlers that no longer hold their service

`sdo.WithEvents`, `lss.WithDecisionHandler` and `lss.AssignHandler` run on
a goroutine of their own. A test that checked an event right after the
transfer waits for it. An `AssignHandler` that calls the LSS master now
waits for the run to end; use the assignments `AssignAll` returns instead.
Events a handler does not take are dropped beyond 256, counted
(`EventsDropped`) and announced (`LostBefore`). A master hands the
assignments of one `AssignAll` at a time to a handler: while the handler
of an earlier call still runs, those of the next are only returned and
counted.

### Counters

- `EventsDropped` of the SDO and USDO servers does not include the events
  of ordinary uploads (allowed, completed): add `UploadEventsDropped`.
- `nmt.SlaveStats.EventsDropped` and `node.Stats.EventsDropped` no longer
  include the events of the NMT command handler: add
  `CommandEventsDropped`.
- `node.Stats.SDO.HandlerAbandoned` counts since the node was made, and
  includes abandoned decisions.

### A failed `Store.Save` is uncertain

The error of `node.SaveParameters` and `RestoreDefaults` wraps
`node.ErrStoreUncertain` also when `Save` returned an error, with that
error in the chain: read the store back, or save again. To know that a
store call still runs, read `node.Stats.StoreAbandoned`, or expect
`canopen.ErrBusy` from the next transaction.

### Security-relevant events of the master

`master.WithSecurityHandler` gets the identity refusals and the LSS
assignments on a queue of its own. The handler of `WithEventHandler` still
gets them too: act on them in one of the two.

## To v0.11.0

No exported identifier is removed or changed. go-canopen v0.11.0 moved to
go-canbus v0.14.0, which the application's own code gets too: it builds
the `canbus.Bus` that go-canopen uses.

### Subscriptions read with `Frames()`

go-canbus v0.14.0 deprecates `Subscription.Frames()`. Once it is called,
a full `DropOldest` queue is discarded whole, and the next frame read
announces every frame discarded. An application that reads its own
subscriptions with `Frames()` reads them with `Ready()` and
`TryReceive()` instead (go-canbus RELEASE.md, v0.14.0, Migration):

```go
for {
	select {
	case <-sub.Ready():
		for f, ok := sub.TryReceive(); ok; f, ok = sub.TryReceive() {
			handle(f)
		}
	case <-sub.Done():
		return sub.Err()
	case <-ctx.Done():
		return ctx.Err()
	}
}
```

### Loss counts on events

An RPDO's `ReceiveEvent.LostBefore` and an EMCY consumer's
`Event.LostBefore` count the frames lost on the event directly after the
gap; before, a loss could be counted one event later. The totals
(`RPDOStats.Dropped`, `emcy.ConsumerStats.Dropped`,
`pdo.ListenerStats.Lost`, `mpdo.ConsumerStats.Lost`) are unchanged.

## To v0.10.0

No exported identifier is removed or changed (gorelease against v0.9.0
reports additions only). go-canopen v0.10.0 moved to go-canbus v0.12.0. The
changes below are changes of behaviour: the application's code no
longer runs on, or holds up, the goroutines that receive frames,
supervise other nodes or keep time, and `Close` no longer waits without
bound for it.

### Handlers run on a delivery goroutine, through a bounded queue

The handlers of `nmt` (`WithHeartbeatHandler`, `WithGuardHandler`,
`WithStateHandler`, `WithCommandHandler`), `emcy`, `syncobj` and
`timestamp` consumers, `pdo` (an RPDO's `WithReceiveHandler` and
`WithErrorHandler`, a `Listener`'s handler), `mpdo`, `usdo.WithEvents`,
`node` (`WithStateHandler`, `WithHeartbeatHandler`, `WithTimeHandler`,
...) and `cia402.DriveConfig` (`OnError`, `OnTransition`) are called on a
goroutine of the service's own, one call at a time and in order. The
service no longer waits for them.

- A handler that relied on holding the service (to apply back-pressure,
  or to read the service's state before it changes) reads the event
  instead: the state may have changed again by the time it runs
  (`Slave.State`, `Node.State` hold the current one).
- When a handler does not keep up, its queue (`WithEventQueue`, the
  package's `DefaultEventQueue`; `cia402.DriveConfig.EventQueue`) drops
  the oldest event, counts it in `EventsDropped` and announces it with
  the next event (`LostBefore`). A handler that must see every event
  returns at once and queues its work itself, or sets a larger queue.
- A test that checked a handler's effect right after the call or frame
  that causes it now waits for it.
- Dictionary watchers (`od.Dictionary.Watch`) run on a goroutine of the
  dictionary's own, after the write returned; a sub-object that changes
  again before they ran is delivered once, with its latest value. Call
  `Dictionary.SyncWatchers` to wait for the changes made so far.
- The log handler of `WithLogger` is called on a goroutine of its own
  through a bounded queue (`node.Stats.LogsDropped`).

`sdo.WithEvents` and the `lss` slave's handlers stay synchronous (until
v0.12.0 for `sdo.WithEvents` and `lss.WithDecisionHandler`).

### The NMT slave's waits are bounded

The Authorizer and the transition, reset and boot-up handlers of an
`nmt.Slave` (a node's `WithNMTAuthorizer` and its own handlers) run with
a bounded wait, `nmt.WithHandlerTimeout` (default
`nmt.DefaultHandlerTimeout`, 1 s). Past it a command is refused
(`canopen.ErrLateDecision`) or the transition, reset or boot-up goes on;
the late call is left running, and that handler is not called again
until it returned (`SlaveStats.HandlersSkipped`). Set a longer timeout
for a handler that needs it.

`Slave.SetState` and `Slave.Reset` (and the node's) from the transition
handler fail with an error wrapping `canopen.ErrBusy`; before, they
deadlocked. `Slave.Reset` returns when its context ends while another
reset runs.

### `Close` abandons a callback that blocks

`Close` of every service, the node and the master returns within its
bound while a handler, dictionary hook, decision or store call of the
application blocks: the call is abandoned (it goes on on its own
goroutine, and the dictionary refuses the writes it makes from then on
with `canopen.ErrClosed`) and counted (`HandlerAbandoned`, `Abandoned`).
Queued events are delivered for at most one second. A test that relied
on `Close` waiting for a handler waits for the handler itself.

### Parameter store transactions are bounded

A store transaction of `node.WithStore` (a save, a restore of the
defaults, the LSS store; the load of a reset) runs on a goroutine of its
own, bounded by `node.WithStoreTimeouts` (defaults
`node.DefaultStoreTimeout`, 5 s, and `node.DefaultResetStoreTimeout`,
500 ms). Past it the transaction fails with `node.ErrStoreUncertain`
(whether the parameters were saved is not known), and every transaction
is refused with an error wrapping `canopen.ErrBusy` until the store's
call returns; a remote "save" or "load" is refused with SDO abort
0x08000021. A reset whose load does not end in time goes on with the
dictionary's values (`node.Stats.StoreResetSkipped`). `SaveParameters`
from `Store.Save` fails with `ErrBusy`; before, it deadlocked.

### Clocks of the application are bounded

`pdo.WithClock`, `emcy.WithFDClock` and `timestamp.WithClock` run on a
goroutine of their own, bounded by the package's `DefaultClockTimeout`
(10 ms), and never under a lock of the service.

### PDOs

- An RPDO writes its mapped objects on a goroutine of its own when they
  have a hook of the application, so its deadline monitoring (EMCY
  0x8250) goes on; a PDO that waits to be written is replaced by the next
  one (`RPDOStats.Coalesced`): the dictionary gets the latest data.
- The node hands a received SYNC to each PDO (`TPDO.QueueSync`,
  `RPDO.QueueSync`); one PDO's hook delays no other PDO.
- Frames the bus dropped before a received PDO (`canbus.Frame.LostBefore`)
  are counted (`RPDOStats.Dropped`) and announced to
  `WithReceiveEventHandler` (`ReceiveEvent.LostBefore`).

### USDO server

Accesses that run the application's code (the Authorizer, hooks) run on
a goroutine per access, at most `usdo.WithMaxSessions` at a time; one
more is refused with `AbortBusy`. A hook that blocks holds up its own
transfer only.

### go-canbus v0.12.0 and subscription overflow

go-canbus v0.12.0 drops the oldest frame of a full subscription by
default (DropOldest) and reports the frames lost before a delivered one
(`Frame.LostBefore`). go-canopen sets the policy of every subscription it
makes: DropNewest for the request/response protocols (SDO, USDO, LSS),
whose state expects the oldest frame waiting, and DropOldest for the
streams where the latest frame matters (NMT, heartbeat, node guarding,
SYNC, TIME, EMCY, PDOs, MPDOs). The application's own subscriptions on
the same `canbus.Bus` follow go-canbus's default; see go-canbus's
release notes.

## To v0.9.0

Policy 1.8 of otfabric/engineering: COP-2, COP-8 and the containment of
COP-1.
No exported identifier is removed or changed; `node.Stats` gains
`OwnSYNCCoalesced`, `pdo.TPDOStats` and `pdo.RPDOStats` gain `Busy`.

### `pdo.TPDO.Transmit` can fail with `canopen.ErrBusy`

A PDO's access of its mapped objects is a reservation. `Transmit` no
longer waits for another access of the same PDO in progress (a SYNC's
sample, a remote request, an event-driven transmission, another
`Transmit`): it fails at once with an error wrapping `canopen.ErrBusy`
and sends nothing. Before, it waited, and a `Transmit` from a read hook of
the PDO's own mapped object waited for itself for good, together with the
node's SYNC production and `Close`.

- An application that calls `Transmit` from several goroutines for the
  same PDO: treat `errors.Is(err, canopen.ErrBusy)` as "a transmission of
  this PDO is in progress" and retry later if it needs one more.
- A read hook that called `Transmit` of its own PDO to refresh it: the
  call now returns `ErrBusy`. Call `Trigger` instead, or `Transmit` from
  another goroutine after the hook has returned.

### SYNC samples, events and remote requests that find the access held

- A SYNC whose sample finds the access held is not sent and is counted in
  `TPDOStats.WindowMissed`, as a sample that misses its synchronous
  window.
- An event-driven transmission or a remote request that finds it held is
  not made and is counted in `TPDOStats.Busy`; the access in progress
  sends the PDO.
- An RPDO whose application finds the access held is not applied and is
  counted in `RPDOStats.Busy`.

### The node's own SYNC is processed off the SYNC producer

A node that produces SYNC (0x1005 bit 30, 0x1006) no longer runs its
PDOs' processing of that SYNC (read and write hooks, watchers, receive
handlers) on the producer's goroutine, but on a goroutine of its own. The
producer keeps its period while a hook blocks.

- The synchronous window (0x1007) of the node's own SYNC is measured from
  the SYNC's transmission, not from the start of its processing.
- SYNCs produced while the PDOs still process an earlier one are
  coalesced: the latest waits, the ones it replaced are not processed and
  are counted in `node.Stats.OwnSYNCCoalesced`. A synchronous TPDO
  therefore misses those cycles instead of being sent late in a burst.
  Monitor the counter; a growing value means a hook or handler is slower
  than the communication cycle period.
- Hooks and handlers still run on the goroutine of a received SYNC (the
  SYNC consumer): that half of COP-1 is staged.

### Every master event can be dropped or coalesced

The results of the master's own processes (boot, network boot, LSS) and
the supervision events (heartbeat and guarding loss and resumption, node
error) were never dropped. They now wait in a queue of their own, bounded
by `master.WithEventQueue` (default `master.DefaultEventQueue`, 4096),
like the bus-driven events:

- A node's supervision event replaces the one of the same node and kind
  (heartbeat, guarding, node error) that still waits for the handler. The
  handler gets the latest; it no longer sees every loss and resumption of
  a node whose supervision changed while it was busy.
- When the queue is full its oldest event is dropped.
- Both are counted in `master.Stats.EventsDropped`.
- `Master.Close` delivers at most the events still queued in both
  bounded queues.

An application that counted losses from the events: read the
supervision state instead (`Master.State`, the heartbeat consumer's
statistics in `Master.Stats`) and watch `EventsDropped`.
