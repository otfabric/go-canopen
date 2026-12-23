// SPDX-License-Identifier: MIT

// Package sdo implements the CANopen service data object (CiA 301 7.2.4):
// a [Client] that reads (uploads) and writes (downloads) sub-objects of a
// remote object dictionary, and a [Server] that serves an [od.Dictionary].
// Both support expedited, segmented and block transfer, with the block
// CRC (CRC-16-CCITT, see [CRC16]), block size negotiation (1..127) and the
// upload protocol switch threshold.
//
// # Usage
//
// A device serves its dictionary:
//
//	d, _ := od.Standard(od.Config{NodeID: 5})
//	srv, _ := sdo.NewServer(bus, d)
//	_ = srv.Start()
//	defer srv.Close()
//
// A master reads and writes it:
//
//	c, _ := sdo.NewClient(bus, 5, sdo.WithBlockMode(sdo.BlockAuto))
//	devType, err := c.ReadUint(ctx, 0x1000, 0)
//	err = c.WriteUint16(ctx, 0x1017, 0, 1000) // heartbeat every second
//	var ae *canopen.AbortError
//	if errors.As(err, &ae) && ae.Remote { /* the device refused: ae.Code */ }
//
// # Transfers
//
// The client downloads 1..4 bytes expedited and other sizes (including 0)
// segmented, unless block transfer is selected ([WithBlockMode],
// [UseBlockMode]). Block uploads offer a protocol switch threshold: the
// server answers objects up to that size with a normal upload. Transfers
// on one client are serialized; one server channel runs one transfer at a
// time.
//
// The server checks at the initiate that a download target exists and is
// writable, buffers segmented and block downloads (up to [WithMaxSize],
// beyond it [canopen.AbortOutOfMemory]) and writes them once complete;
// the dictionary's abort code (access, length, range, hooks) reaches the
// client unchanged. A hook error that is not an abort code becomes
// [canopen.AbortGeneral].
//
// # Interpretations
//
// Where CiA 301 leaves room, this package chooses:
//
//   - A new initiate request during a transfer abandons the old transfer
//     silently and starts the new one (a client that timed out and
//     retries is the common cause). Inside a block download's sub-block
//     every message is a segment, so there an initiate cannot be
//     recognized.
//   - Only byte 0 = 0x80 is an abort while block segments may arrive (a
//     last segment reads 0x81..0xFF). Elsewhere every message with
//     specifier 4 is one.
//   - A block transfer of empty data may end without a segment (the end
//     message right after the start, as Lely CANopen's server and python
//     canopen's client do) or with one empty segment (as this package and
//     CANopenNode send): both are accepted.
//   - Expedited downloads without the size indicated carry the object's
//     size when it is 1..4 bytes, else 4 bytes.
//   - A size indicated at the initiate that the data does not match is
//     aborted with [canopen.AbortLengthHigh] or [canopen.AbortLengthLow].
//   - The client ignores initiate responses and aborts for another object
//     (stale responses of earlier transfers, such as the abort a server
//     sends for a repeated segment that reached it after its transfer
//     ended) and waits on. So it does for an initiate response for its
//     object of another kind than its request (a download's confirmation
//     while an upload waits): it answers an earlier request, such as a
//     repeated one. CiA 301 would abort with
//     [canopen.AbortCommand]; a server that answers with the wrong kind
//     makes the transfer time out instead.
//   - Before each segment request (upload) or segment (download) the
//     client discards the responses already received: they answer stale
//     requests, such as a request of an earlier attempt delayed past this
//     transfer's initiate. An abort among them ends the transfer.
//   - Block segments out of sequence (lost, repeated, reordered) are
//     ignored; the receiver acknowledges the last segment received in
//     sequence when the block ends, or after a quarter of the timeout
//     without traffic, and the sender resumes after it. When the block's
//     first segment was lost but later ones arrived, that is none
//     (ackseq 0): the sender has the previous acknowledgement, and sends
//     the block again from its first segment. When nothing of a block
//     arrived, the receiver repeats its previous message (the
//     acknowledgement or initiate response that was probably lost); a
//     second copy of the last segment taken counts as nothing. The
//     receiver cannot tell a lost acknowledgement from a block lost
//     whole, and repeating the acknowledgement after a lost block skips
//     it: the indicated size or the CRC turns that into an abort. A
//     transfer with neither does not repeat an acknowledgement that
//     moved the sender on, and ends in a timeout instead. While waiting
//     for the end of a block transfer, late segments and repeated
//     acknowledgements are ignored.
//   - Received SDO frames shorter than 8 bytes are zero-padded; frames are
//     always sent with 8 bytes.
//
// # Error detection
//
// Segmented transfers carry no checksum: CiA 301 relies on the CAN CRC.
// A corrupted segment is not detectable by the SDO protocol; repeated
// segments and responses are (the toggle bit), and the transfer is
// aborted with [canopen.AbortToggle]. Block transfers with the CRC
// detect corruption of the data and of the acknowledgements (which
// misplace data) with [canopen.AbortCRC] or a length abort. Under faults
// the protocol therefore either completes with the right data or fails
// with an abort or a timeout, except for corruption in segmented
// transfers, which only the CAN layer prevents. Two limits remain even
// for block transfers: a corrupted command byte can turn a request into
// another valid one that the server executes (the client then reports a
// protocol error, but the server may have acted), and a corrupted
// initiate can disable the CRC or the block protocol for that transfer.
// A block transfer without an indicated size and without the CRC has
// only its sequence numbers: there, a lost acknowledgement together
// with a segment of the previous block that the bus repeats out of
// order can repeat a block undetected.
//
// # Timeouts and retries
//
// The client's timeout bounds the wait for each response; the server's
// bounds the pause between requests of a transfer, and aborts it with
// [canopen.AbortTimeout]. With [WithRetries] the client repeats a
// transfer after its own timeout and after a server's timeout abort
// (the server times out first when a request was lost). The client keeps
// one subscription for its lifetime; it discards stale messages before
// each transfer and resubscribes after a failed one.
//
// A [Server] asks the application about every transfer before it
// accesses the dictionary ([WithAuthorizer]) and reports the facts of
// every transfer ([WithEvents]), on a goroutine of their own. The dictionary's hooks run on a
// goroutine of their own while the server waits: one that panics or
// calls runtime.Goexit aborts its transfer with canopen.AbortGeneral, and
// the server goes on; [Server.Close] abandons one still running. An SDO request names no client: its COB-ID is all
// the server knows of the sender.
package sdo
