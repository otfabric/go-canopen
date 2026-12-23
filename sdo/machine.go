// SPDX-License-Identifier: MIT

package sdo

import (
	"context"
	"encoding/binary"
	"log/slog"

	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/internal/callback"
	"github.com/otfabric/go-canopen/internal/odcode"
	"github.com/otfabric/go-canopen/od"
)

// serverState is the state of the server's transfer.
type serverState uint8

const (
	stIdle             serverState = iota
	stDownloadSegment              // segmented download: waiting for a segment
	stUploadSegment                // segmented upload: waiting for a segment request
	stBlockDownload                // block download: receiving a sub-block
	stBlockDownloadEnd             // block download: last segment acknowledged, waiting for the end
	stBlockUploadInit              // block upload: initiated, waiting for the start
	stBlockUploadAck               // block upload: block sent, waiting for its acknowledgement
	stBlockUploadEnd               // block upload: end sent, waiting for its confirmation
	stateCount
)

// machine is the server's protocol state machine, free of time and I/O:
// the caller feeds it received messages (handle), and calls timeout when
// the transfer was idle for the timeout and reack when a block receiver
// should repeat its acknowledgement. Messages to send go to out.
type machine struct {
	d *od.Dictionary
	// guard, when set, runs the dictionary accesses, which may call the
	// application's hooks and watchers (on a goroutine of their own when
	// they do): it returns the error of an access that did not return
	// normally (AbortGeneral) or was not made (AbortLocalControl).
	guard func(callback.Caller) error
	acc   *access // the dictionary access in progress; replaced when abandoned
	// gen is the term of the server (callback.Term) the message being
	// handled, and so the transfer in progress, belongs to.
	gen uint64
	out func(frame) error
	// decide, when set, is the Authorizer of the server: it decides a
	// transfer before the dictionary is accessed (WithAuthorizer).
	decide func(Request) error
	// event, when set, reports the server's facts (WithEvents).
	event func(Event)
	// c2s and s2c are the COB-IDs of the channel, for the Requests.
	c2s, s2c canopen.COBID
	maxSize  int
	blkSize  uint8 // block size asked for in block downloads
	crcOK    bool  // the server supports the CRC
	st       *serverStats

	state  serverState
	id     uint64       // the transfer's Request.ID; 0 when idle
	op     Operation    // the transfer's operation
	xfer   TransferType // the transfer type the client asked for
	index  uint16
	sub    uint8
	toggle byte
	buf    []byte // received or to-send data
	size   int    // indicated size of a download
	sized  bool
	pos    int  // segmented upload position
	crc    bool // CRC in use for this block transfer

	// Block transfer.
	seq        uint8 // download: last in-sequence segment; upload: segments sent in the block
	blk        uint8 // upload: current block size
	blockStart int   // upload: offset of the block's first segment
	final      bool  // upload: the block holds the last segment
	lastLen    int   // upload: data bytes in the last segment
	last       frame // last message sent, repeated by reack
	// heard reports a download segment out of sequence since the last
	// acknowledgement: the client is sending a block, so it has that
	// acknowledgement. A repetition of the last segment taken (a frame
	// received twice) is no such evidence.
	heard   bool
	lastSeg frame // the last segment taken
}

// active reports whether a transfer is in progress.
func (m *machine) active() bool { return m.state != stIdle }

// receiving reports whether the server receives a block, so that it
// repeats its acknowledgement when the client goes quiet.
func (m *machine) receiving() bool {
	return m.state == stBlockDownload || m.state == stBlockDownloadEnd
}

func (m *machine) reset() {
	m.state = stIdle
	m.id, m.op, m.xfer = 0, 0, 0
	m.buf = nil
	m.toggle, m.seq, m.pos, m.blockStart, m.size, m.sized = 0, 0, 0, 0, 0, false
	m.heard, m.lastSeg = false, frame{}
}

func (m *machine) send(f frame) {
	m.last = f
	_ = m.out(f)
}

// emit reports an event of the current transfer.
func (m *machine) emit(kind EventKind, code canopen.AbortCode, err error) {
	if m.event != nil {
		m.event(Event{Kind: kind, ID: m.id, Op: m.op, Transfer: m.xfer, Index: m.index, SubIndex: m.sub, Code: code, Err: err})
	}
}

// completed counts a transfer that ended successfully and reports it.
func (m *machine) completed() {
	if m.op == OpDownload {
		m.st.downloads.Add(1)
	} else {
		m.st.uploads.Add(1)
	}
	m.emit(EventCompleted, 0, nil)
}

// aborted counts an abort the client sent and ends the transfer.
func (m *machine) aborted(f frame) {
	m.st.abortsReceived.Add(1)
	m.emit(EventAbortReceived, canopen.AbortCode(f.u32()), nil)
	m.reset()
}

// abort sends an abort for the current transfer (or the given object)
// and ends it.
func (m *machine) abort(index uint16, sub uint8, code canopen.AbortCode) {
	m.st.abortsSent.Add(1)
	err := m.out(abortFrame(index, sub, code))
	if m.event != nil {
		ev := Event{Kind: EventAbortSent, ID: m.id, Op: m.op, Transfer: m.xfer, Index: index, SubIndex: sub, Code: code, Err: err}
		m.event(ev)
	}
	m.reset()
}

func (m *machine) abortCurrent(code canopen.AbortCode) { m.abort(m.index, m.sub, code) }

// timeout aborts a transfer that saw no progress for the timeout.
func (m *machine) timeout() {
	if m.active() {
		m.st.timeouts.Add(1)
		m.abortCurrent(canopen.AbortTimeout)
	}
}

// reack repeats the acknowledgement of a block receiver: the segments
// received in sequence so far in this block (the sender resumes after
// them; none when the block's first segment was lost but later ones
// arrived), or, when nothing of the block arrived, the last message sent
// (the previous acknowledgement or the initiate response, which may have
// been lost).
//
// When nothing arrived, the client may instead have lost the whole block
// after receiving that acknowledgement: repeating it then acknowledges a
// block the server never received, and the client resumes after it.
// The indicated size or the CRC turns that into an abort; a transfer
// with neither is left to time out instead.
func (m *machine) reack() {
	if !m.receiving() {
		return
	}
	if m.state == stBlockDownload {
		if m.seq > 0 || m.heard {
			m.st.reacks.Add(1)
			m.send(ackFrame(m.seq, m.blkSize))
			m.seq, m.heard = 0, false
			return
		}
		if !m.sized && !m.crc && m.last[0]&blkMask == scsBlockDownload<<5|blkAck && m.last[1] > 0 {
			return
		}
	}
	m.st.reacks.Add(1)
	_ = m.out(m.last) // a repetition: the bus's error changes nothing
}

// isInitiate reports whether byte 0 starts a new transfer.
func isInitiate(b0 byte) bool {
	switch b0 >> 5 {
	case ccsInitiateDownload, ccsInitiateUpload:
		return true
	case ccsBlockUpload:
		return b0&3 == blkInitiate
	case ccsBlockDownload:
		return b0&1 == blkInitiate
	}
	return false
}

// handle processes a received message. It reports whether the transfer
// progressed (the inactivity timeout restarts).
func (m *machine) handle(f frame) bool {
	m.st.requests.Add(1)
	switch m.state {
	case stBlockDownload:
		return m.blockSegment(f)
	case stBlockDownloadEnd:
		return m.blockDownloadEnd(f)
	default: // no special case
	}
	if f.cs() == csAbort {
		if m.active() {
			m.aborted(f)
		} else {
			m.st.ignored.Add(1)
		}
		return false
	}
	if isInitiate(f[0]) {
		if m.active() {
			// A new initiate in the middle of a transfer: the client
			// gave up on the old one (typically a retry after its
			// timeout). The old transfer ends silently.
			m.st.restarts.Add(1)
			m.reset()
		}
		return m.initiate(f)
	}
	switch m.state {
	case stDownloadSegment:
		if f.cs() == ccsDownloadSegment {
			return m.downloadSegment(f)
		}
	case stUploadSegment:
		if f.cs() == ccsUploadSegment {
			return m.uploadSegment(f)
		}
	case stBlockUploadInit:
		if f[0]&blkMask == ccsBlockUpload<<5|blkStart {
			m.sendBlock()
			m.state = stBlockUploadAck
			return true
		}
	case stBlockUploadAck:
		switch f[0] & blkMask {
		case ccsBlockUpload<<5 | blkAck:
			return m.blockUploadAck(f)
		case ccsBlockUpload<<5 | blkStart: // repeated start
			m.st.ignored.Add(1)
			return false
		}
	case stBlockUploadEnd:
		switch f[0] & blkMask {
		case ccsBlockUpload<<5 | blkEnd:
			m.st.bytesUp.Add(uint64(len(m.buf)))
			m.completed()
			m.reset()
			return true
		case ccsBlockUpload<<5 | blkAck:
			// The client repeats its last acknowledgement: the end
			// message was lost.
			if f[1] == m.seq {
				_ = m.out(m.last) // a repetition, as in reack
			}
			m.st.ignored.Add(1)
			return false
		case ccsBlockUpload<<5 | blkStart:
			m.st.ignored.Add(1)
			return false
		}
	default: // no special case
	}
	if m.active() {
		m.abortCurrent(canopen.AbortCommand)
	} else {
		m.abort(0, 0, canopen.AbortCommand)
	}
	return false
}

// initiate starts a transfer.
func (m *machine) initiate(f frame) bool {
	m.index, m.sub = f.mux()
	m.id = transferIDs.Add(1)
	b0 := f[0]
	switch b0 >> 5 {
	case ccsInitiateDownload:
		m.op, m.xfer = OpDownload, TransferSegmented
		if b0&2 != 0 {
			m.xfer = TransferExpedited
		}
		v := m.writable()
		if v == nil {
			return false
		}
		if b0&2 != 0 { // expedited
			n := 4
			if b0&1 != 0 {
				n = 4 - int(b0>>2&3)
			} else if s := v.DataType.Size(); s >= 1 && s <= 4 {
				n = s // size not indicated: the object's size
			}
			return m.store(f[4 : 4+n])
		}
		if !m.initDownloadSize(b0&1 != 0, f.u32()) {
			return false
		}
		m.state = stDownloadSegment
		m.send(muxFrame(scsInitiateDownload<<5, m.index, m.sub, 0))
		return true
	case ccsInitiateUpload:
		m.op, m.xfer = OpUpload, TransferSegmented
		data, ok := m.read()
		if !ok {
			return false
		}
		m.startUpload(data)
		return true
	case ccsBlockUpload:
		m.op, m.xfer = OpUpload, TransferBlock
		blk, pst := f[4], f[5]
		if blk < 1 || blk > MaxBlockSize {
			m.abortCurrent(canopen.AbortBlockSize)
			return false
		}
		data, ok := m.read()
		if !ok {
			return false
		}
		if pst > 0 && len(data) <= int(pst) {
			m.st.switches.Add(1)
			m.startUpload(data)
			return true
		}
		m.buf, m.blk, m.blockStart = data, blk, 0
		m.crc = m.crcOK && b0&4 != 0
		m.state = stBlockUploadInit
		size, ok := sizeField(len(data))
		if !ok {
			m.abortCurrent(canopen.AbortOutOfMemory)
			return false
		}
		m.send(muxFrame(scsBlockUpload<<5|m.crcBit()|2, m.index, m.sub, size))
		return true
	default: // ccsBlockDownload
		m.op, m.xfer = OpDownload, TransferBlock
		if m.writable() == nil || !m.initDownloadSize(b0&2 != 0, f.u32()) {
			return false
		}
		m.crc = m.crcOK && b0&4 != 0
		m.seq = 0
		m.state = stBlockDownload
		m.send(muxFrame(scsBlockDownload<<5|m.crcBit(), m.index, m.sub, uint32(m.blkSize)))
		return true
	}
}

func (m *machine) crcBit() byte {
	if m.crcOK {
		return 4
	}
	return 0
}

// writable checks that the object exists and may be written, and aborts
// otherwise. The dictionary's Write checks again at the end.
func (m *machine) writable() *od.Variable {
	v, err := m.d.Variable(m.index, m.sub)
	if err != nil {
		m.abortCurrent(abortCodeOf(err))
		return nil
	}
	if !v.Access.Writable() {
		m.abortCurrent(canopen.AbortReadOnly)
		return nil
	}
	return v
}

func (m *machine) initDownloadSize(sized bool, size uint32) bool {
	m.sized, m.size = sized, int(size)
	if sized && int64(size) > int64(m.maxSize) {
		m.abortCurrent(canopen.AbortOutOfMemory)
		return false
	}
	if sized {
		// The capacity is computed without adding to the size, which may
		// be as large as the largest int.
		m.buf = make([]byte, 0, min(m.size, 64<<10))
	}
	return true
}

// access is a dictionary access of the transfer as a callback.Caller,
// kept in the machine so that guarding it allocates nothing.
// An abandoned access keeps its own: its goroutine may still write it.
type access struct {
	d     *od.Dictionary
	index uint16
	sub   uint8
	write bool
	data  []byte // written, or read
	err   error
}

// Call accesses the object and keeps the abort code of its error: the
// error can be a hook's, and inspecting it runs the application's code.
func (a *access) Call() {
	var err error
	if a.write {
		err = a.d.Write(a.index, a.sub, a.data)
	} else {
		a.data, err = a.d.Read(a.index, a.sub)
	}
	if err != nil {
		a.err = abortCodeOf(err)
	}
}

// guarded sets the guard of a server's machine: an access that runs a
// hook or watcher of the application runs on a goroutine of its own
// (callback.Guard), one that runs none on the server's goroutine,
// without the hand-off; both are logged on log when they do not return
// normally. When ctx (the server's: Close) ends while a hook runs, the
// hook is abandoned: it goes on on its own goroutine, the dictionary
// refuses its writes, and the access fails. While it runs, slot refuses the
// next access that runs a hook with AbortLocalControl. The end of the
// term the transfer started in does the same, and an access of either kind
// writes nothing after it.
func (m *machine) guarded(ctx context.Context, log *slog.Logger, slot *callback.Slot, term *callback.Term) {
	m.guard = func(c callback.Caller) error {
		if odcode.Runs(m.d, m.index, m.sub, m.acc.write) {
			fail, r := term.Call(ctx, m.gen, slot, "dictionary hook", c)
			switch r {
			case callback.Abandoned:
				m.acc = new(access) // the abandoned goroutine keeps the old one
				return canopen.AbortGeneral
			case callback.Refused:
				return canopen.AbortLocalControl
			case callback.Returned:
			}
			return failure(fail, log)
		}
		fail, r := term.Inline(m.gen, "dictionary hook", c)
		if r == callback.Refused {
			return canopen.AbortGeneral // not sent: the server was disabled
		}
		return failure(fail, log)
	}
}

// failure logs the failure of an access and returns its error.
func failure(fail *callback.Failure, log *slog.Logger) error {
	if fail == nil {
		return nil
	}
	fail.Report(log)
	return canopen.AbortGeneral
}

// do runs the access, guarded when the machine has a guard.
func (m *machine) do(write bool, data []byte) ([]byte, error) {
	if m.acc == nil {
		m.acc = new(access)
	}
	a := m.acc
	a.d, a.index, a.sub, a.write, a.data, a.err = m.d, m.index, m.sub, write, data, nil
	if m.guard == nil {
		a.Call()
	} else if err := m.guard(a); err != nil {
		return nil, err // a may be the abandoned access: not touched
	}
	data, err := a.data, a.err
	a.data, a.err = nil, nil
	return data, err
}

// dictRead is a remote read of the object of the transfer.
func (m *machine) dictRead() ([]byte, error) { return m.do(false, nil) }

// dictWrite is a remote write of the object of the transfer.
func (m *machine) dictWrite(data []byte) error {
	_, err := m.do(true, data)
	return err
}

func (m *machine) read() ([]byte, bool) {
	if m.decide != nil && !m.authorized(nil) {
		return nil, false
	}
	data, err := m.dictRead()
	if err != nil {
		m.abortCurrent(abortCodeOf(err))
		return nil, false
	}
	return data, true
}

// store writes downloaded data and confirms (expedited and segmented
// download, whose confirmation is the initiate response).
func (m *machine) store(data []byte) bool {
	if !m.write(data) {
		return false
	}
	m.st.bytesDown.Add(uint64(len(data)))
	m.send(muxFrame(scsInitiateDownload<<5, m.index, m.sub, 0))
	m.completed()
	m.reset()
	return true
}

// write writes the complete data of a download, after the Authorizer
// allowed it, and aborts otherwise.
func (m *machine) write(data []byte) bool {
	if m.decide != nil && !m.authorized(data) {
		return false
	}
	if err := m.dictWrite(data); err != nil {
		m.abortCurrent(abortCodeOf(err))
		return false
	}
	return true
}

// authorized asks the Authorizer about the transfer, after the checks
// of the dictionary: for an upload that the object exists and is
// readable, for a download (data) that it exists and data fits its
// type, size and limits (the initiation checked that it is writable). A
// refusal is aborted.
func (m *machine) authorized(data []byte) bool {
	v, err := m.d.Variable(m.index, m.sub)
	switch {
	case err != nil:
		m.abortCurrent(abortCodeOf(err))
		return false
	case m.op == OpUpload && !v.Access.Readable():
		m.abortCurrent(canopen.AbortWriteOnly)
		return false
	}
	if m.op == OpDownload {
		if err := od.Validate(v, data); err != nil {
			m.abortCurrent(abortCodeOf(err))
			return false
		}
	} else {
		data = nil
	}
	err = m.decide(Request{ID: m.id, Op: m.op, Transfer: m.xfer, Index: m.index, SubIndex: m.sub, Data: data, ClientToServer: m.c2s, ServerToClient: m.s2c})
	var code canopen.AbortCode
	if j, ok := err.(*judged); ok {
		code, err = j.code, j.err
	} else if err != nil {
		code = refusal(err)
	}
	m.emit(EventDecided, code, err)
	if err != nil {
		m.abortCurrent(code)
		return false
	}
	return true
}

// startUpload answers an upload: expedited for 1..4 bytes, else
// segmented with the size indicated.
func (m *machine) startUpload(data []byte) {
	if n := len(data); n >= 1 && n <= 4 {
		f := muxFrame(scsInitiateUpload<<5|byte(4-n)<<2|3, m.index, m.sub, 0)
		copy(f[4:], data)
		m.st.bytesUp.Add(uint64(n))
		m.send(f)
		m.completed()
		m.reset()
		return
	}
	size, ok := sizeField(len(data))
	if !ok {
		m.abortCurrent(canopen.AbortOutOfMemory)
		return
	}
	m.buf, m.pos, m.toggle = data, 0, 0
	m.state = stUploadSegment
	m.send(muxFrame(scsInitiateUpload<<5|1, m.index, m.sub, size))
}

func (m *machine) uploadSegment(f frame) bool {
	t := f[0] >> 4 & 1
	if t != m.toggle {
		m.abortCurrent(canopen.AbortToggle)
		return false
	}
	end := min(m.pos+segData, len(m.buf))
	chunk := m.buf[m.pos:end]
	var r frame
	r[0] = scsUploadSegment<<5 | t<<4 | u8(segData-len(chunk))<<1
	copy(r[1:], chunk)
	m.pos = end
	m.toggle ^= 1
	if end >= len(m.buf) {
		r[0] |= 1
		m.st.bytesUp.Add(uint64(len(m.buf)))
		m.send(r)
		m.completed()
		m.reset()
		return true
	}
	m.send(r)
	return true
}

// limit returns the most data the download may carry and the abort code
// for more.
func (m *machine) limit() (int, canopen.AbortCode) {
	if m.sized && m.size < m.maxSize {
		return m.size, canopen.AbortLengthHigh
	}
	return m.maxSize, canopen.AbortOutOfMemory
}

// checkSize compares a finished download with the indicated size.
func (m *machine) checkSize(n int) bool {
	switch {
	case !m.sized || n == m.size:
		return true
	case n > m.size:
		m.abortCurrent(canopen.AbortLengthHigh)
	default:
		m.abortCurrent(canopen.AbortLengthLow)
	}
	return false
}

func (m *machine) downloadSegment(f frame) bool {
	t := f[0] >> 4 & 1
	if t != m.toggle {
		m.abortCurrent(canopen.AbortToggle)
		return false
	}
	data := f[1 : 8-int(f[0]>>1&7)]
	if lim, code := m.limit(); len(m.buf)+len(data) > lim {
		m.abortCurrent(code)
		return false
	}
	m.buf = append(m.buf, data...)
	m.toggle ^= 1
	if f[0]&1 == 0 {
		m.send(frame{scsDownloadSegment<<5 | t<<4})
		return true
	}
	if !m.checkSize(len(m.buf)) {
		return false
	}
	if !m.write(m.buf) {
		return false
	}
	m.st.bytesDown.Add(uint64(len(m.buf)))
	m.send(frame{scsDownloadSegment<<5 | t<<4})
	m.completed()
	m.reset()
	return true
}

// blockSegment receives a segment of a block download. Segments out of
// sequence (lost, repeated or reordered ones) are ignored: the
// acknowledgement tells the client where to resume.
func (m *machine) blockSegment(f frame) bool {
	if f.isAbort() {
		m.aborted(f)
		return false
	}
	if len(m.buf) == 0 && m.seq == 0 && f[0]&blkMask == ccsBlockDownload<<5|blkEnd {
		// Empty data: the client ends the transfer without a segment
		// (python canopen does). No segment can look like this: the
		// first one has sequence number 1.
		return m.blockDownloadEnd(f)
	}
	seq, last := f[0]&0x7F, f[0]&0x80 != 0
	if seq != m.seq+1 {
		m.st.ignored.Add(1)
		m.heard = m.heard || f != m.lastSeg
		return false
	}
	need := len(m.buf) + segData
	if last {
		need = len(m.buf) // the last segment holds 0..7 bytes: checked at the end
	}
	if lim, code := m.limit(); need > lim {
		m.abortCurrent(code)
		return false
	}
	m.buf = append(m.buf, f[1:8]...)
	m.seq, m.lastSeg = seq, f
	switch {
	case last:
		m.send(ackFrame(seq, m.blkSize))
		m.state, m.heard = stBlockDownloadEnd, false
	case seq == m.blkSize:
		m.send(ackFrame(seq, m.blkSize))
		m.seq, m.heard = 0, false
	}
	return true
}

// blockDownloadEnd waits for the end of a block download. Anything other
// than the end or an abort is ignored: late or repeated segments of the
// last block look like arbitrary commands.
func (m *machine) blockDownloadEnd(f frame) bool {
	if f.isAbort() {
		m.aborted(f)
		return false
	}
	if f[0]&blkMask != ccsBlockDownload<<5|blkEnd {
		m.st.ignored.Add(1)
		return false
	}
	// n bytes of the last segment were padding; without any segment
	// (empty data) there is nothing to drop.
	n := min(int(f[0]>>2&7), len(m.buf))
	data := m.buf[:len(m.buf)-n]
	// The last segment was taken whole: without an indicated size, its
	// data may still exceed the limit by up to 7 bytes.
	if lim, code := m.limit(); len(data) > lim {
		m.abortCurrent(code)
		return false
	}
	if !m.checkSize(len(data)) {
		return false
	}
	if m.crc && CRC16(data) != binary.LittleEndian.Uint16(f[1:3]) {
		m.abortCurrent(canopen.AbortCRC)
		return false
	}
	if !m.write(data) {
		return false
	}
	m.st.blocks.Add(1)
	m.st.bytesDown.Add(uint64(len(data)))
	m.send(frame{scsBlockDownload<<5 | blkEnd})
	m.completed()
	m.reset()
	return true
}

// sendBlock sends the next block of a block upload.
func (m *machine) sendBlock() {
	m.seq, m.final = 0, false
	pos := m.blockStart
	for m.seq < m.blk {
		end := min(pos+segData, len(m.buf))
		m.seq++
		var f frame
		f[0] = m.seq
		copy(f[1:], m.buf[pos:end])
		last := end >= len(m.buf)
		if last {
			f[0] |= 0x80
			m.final, m.lastLen = true, end-pos
		}
		m.send(f)
		pos = end
		if last {
			return
		}
	}
}

func (m *machine) blockUploadAck(f frame) bool {
	ack, blk := f[1], f[2]
	if ack > m.seq {
		m.abortCurrent(canopen.AbortSequence)
		return false
	}
	if blk < 1 || blk > MaxBlockSize {
		m.abortCurrent(canopen.AbortBlockSize)
		return false
	}
	if m.final && ack == m.seq {
		var crc uint16
		if m.crc {
			crc = CRC16(m.buf)
		}
		e := frame{scsBlockUpload<<5 | u8(segData-m.lastLen)<<2 | blkEnd, byte(crc), byte(crc >> 8)}
		m.state = stBlockUploadEnd
		m.st.blocks.Add(1)
		m.send(e)
		return true
	}
	m.blockStart += int(ack) * segData
	m.blk = blk
	m.sendBlock()
	return true
}
