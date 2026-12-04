# Upgrading

Notes for the releases whose behaviour changes need action from the
application. RELEASE.md lists every change.

## To v0.9.0

Policy 1.8 of otfabric/engineering: COP-2 and the containment of COP-1.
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
