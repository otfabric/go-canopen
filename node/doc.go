// SPDX-License-Identifier: MIT

// Package node is a complete CANopen device (CiA 301) built from an object
// dictionary: [New] chooses the communication services from the objects
// the dictionary has, [Node.Start] starts them and sends the boot-up
// message, and the NMT state machine enables and disables them.
//
//	d, _ := od.Standard(od.Config{NodeID: 5, HeartbeatMs: 100, RPDOs: 4, TPDOs: 4})
//	// add the application objects, map them into the PDOs...
//	n, _ := node.New(bus, d)
//	_ = n.Start()
//	defer n.Close()
//
// # Services
//
//   - NMT slave: boot-up, the state machine and the resets. A reset node
//     restores 0x2000..0x9FFF and 0x1000..0x1FFF, a reset communication
//     0x1000..0x1FFF, to their defaults (a pending node-ID, see
//     [Node.SetNodeID], applies first, so node-ID-relative COB-IDs follow
//     it).
//   - SDO server on 0x1200 (or the default COB-IDs).
//   - Heartbeat producer (0x1017) and consumer (0x1016); node guarding
//     responder with life guarding (0x100C, 0x100D).
//   - EMCY producer (0x1014, 0x1015, error register 0x1001, error history
//     0x1003), available to the application as [Node.EMCY].
//   - SYNC consumer (0x1005), which drives the synchronous PDOs, and SYNC
//     producer (with 0x1006 and 0x1019), which runs while 0x1005 bit 30 is
//     set and a period (0x1006) is configured; the node's own SYNC drives
//     its PDOs too. The producer only sends: the PDOs process the node's
//     own SYNC on a goroutine of their own, within the synchronous window
//     (0x1007) measured from the SYNC's transmission, so a dictionary hook
//     or PDO handler that blocks does not delay the network's SYNC. Each
//     PDO whose processing runs the application's code takes a SYNC on a
//     goroutine of its own (pdo.TPDO.QueueSync, pdo.RPDO.QueueSync): a
//     SYNC that arrives while the PDO still processes an earlier one
//     waits, a later one replaces it and the replaced one is counted by
//     the PDO (pdo.TPDOStats.SyncsDropped, pdo.RPDOStats.Coalesced), so
//     one PDO that blocks delays no other. The same holds for a received
//     SYNC.
//   - TIME consumer and producer (0x1012 bits 31 and 30).
//   - Every RPDO and TPDO whose communication and mapping objects exist,
//     with the reconfiguration rules of CiA 301 installed (pdo.Protect).
//
// The services follow writes of their objects while they run (an SDO
// write of 0x1017 changes the heartbeat period at once, for example).
//
// # NMT states
//
// As CiA 301 table 79 requires: in Pre-operational the SDO server
// answers and the PDOs are disabled; in Operational both run; in Stopped
// only NMT and error control (heartbeat, node guarding) remain, the SDO
// server (the USDO server of a CANopen FD node) ignores requests (from
// the stop command on, in the order the frames arrived), and EMCY, SYNC
// and TIME messages are not sent
// (they are counted in [Stats].Suppressed; an error raised while stopped
// is still recorded in 0x1001 and 0x1003).
//
// The node switches its services before its NMT slave takes a new state
// (nmt.WithTransitionHandler), and the slave makes one transition at a
// time: what reports the state ([Node.State], the heartbeat, node
// guarding, the handler of [WithStateHandler]) is never ahead of the
// services. Once the node reports Operational its PDOs run (a master
// that sends process data on the Operational heartbeat loses none), and
// once it reports any other state they have stopped; while a transition
// runs, the node reports the state it leaves (CiA 301 v4.0.2 9.4.2.2.3:
// "Transitioning to OPERATIONAL creates all PDOs"). A [Node.SetState]
// returns once the state and its services switched. Enabling the PDOs
// cannot fail: a PDO whose configuration is not usable (its mapping
// refers to an object the dictionary lacks, for example) is inactive,
// logged when the configuration is read ("PDO configuration not usable,
// PDO inactive"), and the node enters Operational with the PDOs that are
// usable, as CiA 301 has a PDO that is not valid not exist.
//
// At boot-up the node has two states for a moment. [Node.State] reports
// Pre-operational from the moment the node's servers answer, just before
// the boot-up message, while the NMT slave (nmt.Slave.State), the
// heartbeat and the node guarding responder follow the boot-up message:
// they report Initialising until it was sent, so the boot-up message is
// the first error control message of the node. A master that answers
// the boot-up message at once (program control, configuration) is served
// in Pre-operational. EMCY, SYNC and TIME messages, and [Stats].State,
// follow the NMT slave.
//
// # Resets
//
// After an NMT reset the services continue with the restored dictionary:
// they follow the restored values like any other change (PDO COB-IDs,
// heartbeat period...), the heartbeat producer and the guarding responder
// take the new node-ID, the heartbeat consumer restarts its supervision
// (each node supervised by 0x1016 waits for its first heartbeat again),
// and the SDO server is renewed on the COB-IDs of
// 0x1200 (its counters restart). The error state restarts as well: the
// active errors and the history are cleared without an emergency message
// (the boot-up message tells the network about the reset); errors whose
// cause persists must be raised again. The drive of [WithDrive] does so
// for a drive fault after the boot-up.
//
// # Errors
//
// The node raises these emergencies on its own, each cleared (with the
// error reset message once no error remains) when its cause disappears:
//
//   - 0x8130 heartbeat or life guarding loss, while any node supervised by
//     0x1016 or the life guarding is lost (MSEF byte 0: the node-ID, 0 for
//     life guarding). The error behaviour object 0x1029 sub-index 1, when
//     present, then selects the reaction: 0 Pre-operational (from
//     Operational), 1 none, 2 Stopped. Without 0x1029 the state does not
//     change. A resumption clears the error but does not restore the
//     state: the NMT master decides that.
//   - 0x8210 PDO length error, 0x8220 PDO length exceeded, 0x8250 RPDO
//     timeout, reported by the RPDOs (MSEF bytes 0..1: the PDO number).
//     Leaving Operational clears them, as the disabled RPDOs forget them.
//   - 0x8240 unexpected SYNC length.
//   - the drive's error codes with [WithDrive].
//
// # Store and restore
//
// With [WithStore] the node keeps its parameters (the sub-objects with
// access rw, see store.Parameter) in a store.Store: the saved values are
// loaded at New and after every NMT reset (after the defaults of the
// reset areas were restored: so a reset node yields the saved values of
// every area, a reset communication those of 0x1000..0x1FFF). Writing
// "save" to 0x1010 sub-index 1..4 saves a group (all, communication,
// application 0x6000..0x9FFF, manufacturer 0x2000..0x5FFF; [Node.SaveParameters]),
// writing "load" to 0x1011 deletes it so that the defaults apply from the
// next reset ([Node.RestoreDefaults]). A wrong signature is refused with
// the abort "data cannot be transferred or stored" (CiA 301). store.AddObjects
// adds 0x1010, 0x1011 and the verify configuration 0x1020.
//
// # LSS
//
// With [WithLSS] the node is an LSS slave (CiA 305) addressed by its
// identity object 0x1018. A dictionary node-ID of 0xFF (lss.Unconfigured)
// starts it unconfigured: it stays in NMT Initialising and sends nothing
// until LSS gives it a node-ID, then boots. Configured node-IDs apply at
// the next reset communication (an unconfigured node resets on its own
// when the LSS master switches it back to waiting); with [WithStore] the
// LSS "store configuration" persists the node-ID, which [New] applies.
//
// # MPDO
//
// Every PDO whose mapping sub-index 00h is 0xFE (SAM) or 0xFF (DAM) is
// served by an mpdo.Producer (TPDO) or mpdo.Consumer (RPDO), created at
// New and whenever a mapping becomes an MPDO later; they run in
// Operational, report their emergencies (0x8230, 0x8210) like the RPDOs,
// and the object scanner and dispatcher lists are validated
// (mpdo.ProtectLists). [Node.MPDOProducer] sends.
//
// # SYNC window
//
// Synchronous PDOs are bound to the synchronous window 0x1007, measured
// from the reception of each SYNC: TPDOs not sent within it and RPDOs
// received after it are discarded (and counted).
//
// # CANopen FD
//
// With [WithFD] the node is a CANopen FD device (CiA 1301): PDOs of up to
// 64 bytes, SYNC, EMCY (20 bytes), boot-up and heartbeat in CAN FD
// frames, and a USDO server (package usdo) in place of the SDO server,
// which like it answers nothing before the node's boot-up message and
// nothing from an NMT stop command on (usdo.WithStopFence).
// Node guarding is left out (CAN FD has no remote frames).
//
// # Program download
//
// With [WithProgram] the node serves the program download objects of CiA
// 302-3 (0x1F50 program data, 0x1F51 program control, 0x1F56
// application software identification, 0x1F57 flash status) and leaves
// the flashing to a program.Handler; see package program.
//
// # Close and callbacks
//
// [Node.Close] closes every service, and the services remove the hooks
// and watchers they installed on the dictionary: a dictionary may be
// given to successive nodes (see [od.Dictionary.HookCount]). Close is
// safe to call more than once and from several goroutines; every call
// returns only when the node's services have stopped, and its wait for
// the application's code is bounded: a hook, store call or handler still
// running is abandoned (it goes on on its own goroutine, the dictionary
// refuses its writes) and counted ([Stats.HandlerAbandoned] and the
// services' counters). After it the node sends nothing: [Node.SetState],
// [Node.Reset] and [Node.SendTime] fail with canopen.ErrClosed, as the
// methods of its services do, and a reset in progress sends no boot-up
// message.
//
// The application's code never runs on a goroutine that receives frames
// or supervises. The options' handlers run on delivery goroutines of the
// node, one call at a time and in order, fed by bounded queues
// ([WithEventQueue]) that drop their oldest event when full and count it
// ([Stats.EventsDropped], the events' LostBefore). The dictionary's hooks
// run on a goroutine of their own while the service that accesses the
// dictionary waits; its watchers run on the dictionary's own goroutine
// (see od.Watcher). The store of [WithStore] runs as a bounded
// transaction ([WithStoreTimeouts], [ErrStoreUncertain]). A callback may
// call the node's methods, and Close: Close then does not wait for the
// goroutine the callback runs on, which ends when the callback returns.
// A callback that panics or calls runtime.Goexit is logged at error
// level with its stack ("callback did not return normally",
// [WithLogger]), and the node goes on: a request whose hook did so is
// refused with canopen.AbortGeneral.
//
// The application decides the operations a peer asks of the node at the
// node's boundary: SDO (or USDO) transfers with sdo.WithAuthorizer in
// [WithSDOServerOptions] (usdo.WithAuthorizer in
// [WithUSDOServerOptions]), NMT commands with [WithNMTAuthorizer], LSS
// configuration with lss.WithAuthorizer in [WithLSS]. A CAN frame names
// no sender: none of them authenticates a peer (SECURITY.md).
package node
