// SPDX-License-Identifier: MIT

package lss

import (
	"context"
	"fmt"
	"time"

	"github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/internal/deliver"
)

// FastscanOptions tune a Fastscan.
type FastscanOptions struct {
	// Timeout is the listening window of each query (default: the
	// master's [WithFastscanTimeout]).
	Timeout time.Duration
	// Retries is how many times an unanswered, idempotent query is sent
	// again before its silence counts as "no" (0: the master's
	// [WithFastscanRetries]; negative: none).
	Retries int
	// Known gives parts of the address that are known: they are verified
	// instead of scanned (CANopenNode's CO_LSSmaster_FS_MATCH), which
	// restricts the scan to devices with these values.
	Known map[Part]uint32
	// Max stops [Master.Fastscan] after this many devices (0: all).
	Max int
}

// fastscan is one Fastscan run within a session.
type fastscan struct {
	s       *session
	window  time.Duration
	base    time.Duration // window before any restart widened it
	slowest time.Duration // longest time an acknowledgement took (timedQuery)
	retries int
	known   map[Part]uint32
}

func (m *Master) newFastscan(s *session, o FastscanOptions) *fastscan {
	fs := &fastscan{s: s, window: o.Timeout, retries: o.Retries, known: o.Known}
	if fs.window <= 0 {
		fs.window = m.cfg.fsTimeout
	}
	fs.base = fs.window
	switch {
	case fs.retries == 0:
		fs.retries = m.cfg.fsRetries
	case fs.retries < 0:
		fs.retries = 0
	}
	return fs
}

// maxWiden bounds how far a repeated step widens the listening window.
const maxWiden = 8

// restart counts a restart of the identification.
func (fs *fastscan) restart() {
	fs.s.m.count(func(st *MasterStats) { st.Restarts++ })
}

// widened sets the listening window for the n-th repetition of a step
// of a listing ([Master.Fastscan]): the configured window doubled n
// times, up to maxWiden times. A step is repeated when silence
// contradicts an earlier answer: the answer was lost, or came after its
// window (a busy slave or a loaded host) and the same window would miss
// it again. Callers return to widened(0) once the step is done, so later
// silences, the normal "no" of Fastscan, cost the configured window. A
// restarted selection sets its window by measuring instead (remeasure).
func (fs *fastscan) widened(n int) {
	fs.window = min(fs.base<<min(n, 3), maxWiden*fs.base)
}

// query sends one Fastscan request and reports whether at least one
// slave acknowledged it within the window. After the first
// acknowledgement it waits a quarter window for those of other slaves
// (identical frames, which a real bus usually merges into one), so that
// they do not leak into the next query; stragglers are discarded before
// the next query. An unanswered query is sent again retries times.
func (fs *fastscan) query(id uint32, bitCheck uint8, sub, next Part, retries int) (bool, error) {
	ok, _, err := fs.timedQuery(id, bitCheck, sub, next, retries, fs.window, fs.window/4)
	return ok, err
}

// timedQuery is query with its own listening window and settle time; it
// also returns how long the first acknowledgement of the answered request
// took.
func (fs *fastscan) timedQuery(id uint32, bitCheck uint8, sub, next Part, retries int, window, settle time.Duration) (bool, time.Duration, error) {
	for attempt := 0; ; attempt++ {
		fs.s.drain()
		fs.s.m.count(func(st *MasterStats) { st.Queries++ })
		if err := fs.s.send(fastscanFrame(id, bitCheck, sub, next)); err != nil {
			return false, 0, err
		}
		sent := time.Now()
		got, first, err := fs.s.listenAt(window, CmdIdentifySlave, settle)
		if err != nil {
			return false, 0, err
		}
		if len(got) > 0 {
			took := first.Sub(sent)
			fs.slowest = max(fs.slowest, took)
			return true, took, nil
		}
		if attempt >= retries {
			return false, 0, nil
		}
		fs.s.m.count(func(st *MasterStats) { st.Retries++ })
	}
}

// reset restarts the Fastscan of every slave (BitCheck 0x80) and reports
// whether any unconfigured slave answered.
func (fs *fastscan) reset() (bool, error) {
	return fs.query(0, fastscanConfirm, PartVendor, PartVendor, fs.retries)
}

// remeasure is the reset of a restarted identification, which sets the
// listening window of that attempt. A restart follows silence where a
// slave should have answered: an answer lost, or one that came after the
// window, which silence cannot tell apart. The answers tell: the window
// is twice the longest time an acknowledgement took so far, at least the
// configured window and at most maxWiden times it. Every candidate
// answers the reset, so it measures too: it listens up to maxWiden
// windows (settling a quarter of the configured one). A link that loses
// frames but answers in time keeps the configured window; a slave (or a
// loaded host) whose answers come late, or close to the end of the
// window, gets a window that fits them.
func (fs *fastscan) remeasure() (bool, error) {
	limit := maxWiden * fs.base
	ok, _, err := fs.timedQuery(0, fastscanConfirm, PartVendor, PartVendor, fs.retries, limit, fs.base/4)
	if err != nil || !ok {
		return false, err
	}
	fs.window = min(max(fs.base, 2*fs.slowest), limit)
	return true, nil
}

// verify checks a whole part and moves the matching slaves to the next
// part (or, after the serial number, to the configuration state). It is
// not idempotent (an answered verification moves the slaves on), so it
// is never repeated.
func (fs *fastscan) verify(v uint32, p, next Part) (bool, error) {
	return fs.query(v, 0, p, next, 0)
}

// position resets the slaves and verifies prefix, so that the slaves
// whose address starts with prefix wait for part len(prefix). ok is
// false when no slave answers.
func (fs *fastscan) position(prefix []uint32) (bool, error) {
	defer fs.widened(0)
	for attempt := 0; attempt <= fs.retries+1; attempt++ {
		if attempt > 0 {
			fs.restart()
		}
		fs.widened(attempt)
		ok, err := fs.reset()
		if err != nil || !ok {
			return false, err
		}
		done := true
		for i, v := range prefix {
			ok, err := fs.verify(v, Part(i), Part(i+1))
			if err != nil {
				return false, err
			}
			if !ok {
				done = false
				break
			}
		}
		if done {
			return true, nil
		}
	}
	return false, nil
}

// maxDevices is the most unconfigured devices a Fastscan lists: a
// network has at most 127 nodes, so more answers come from a slave that
// acknowledges every query.
const maxDevices = 127

// scanPart finds the values of part p among the slaves waiting for it:
// the lowest limit of them, or one (usually the lowest) with first.
//
// Listing decides each bit by explicit acknowledgements (both values are
// queried, silence is repeated), and confirms each value with a second
// full-match query, so that a lost frame can hide a slave but never
// invent one. With first it queries 0, then 1, and takes the first value
// acknowledged: whichever it takes, a slave has that prefix.
func (fs *fastscan) scanPart(p Part, first bool, limit int) ([]uint32, error) {
	if v, ok := fs.known[p]; ok {
		ack, err := fs.query(v, 0, p, p, fs.retries)
		if err != nil || !ack {
			return nil, err
		}
		return []uint32{v}, nil
	}
	if first {
		return fs.scanOne(p)
	}
	var out []uint32
	// walk runs only below an acknowledged prefix: a slave matched it, so
	// it must match the confirmation or one of the two next bits. When
	// none answers, an answer was lost or came after its window; the step
	// is repeated (up to retries+1 times) with a wider window. Silence
	// after that hides the branch, as a lost frame may.
	var walk func(value uint32, k uint8) error
	walk = func(value uint32, k uint8) error {
		for again := 0; ; again++ {
			if len(out) >= limit {
				return nil
			}
			fs.widened(again)
			acked := false
			if k == 0 {
				ack, err := fs.query(value, 0, p, p, fs.retries)
				fs.widened(0)
				if err != nil {
					return err
				}
				if ack {
					out = append(out, value)
					return nil
				}
			} else {
				b := k - 1
				for _, bit := range [2]uint32{0, 1} {
					v := value | bit<<b
					fs.widened(again)
					ack, err := fs.query(v, b, p, p, fs.retries)
					fs.widened(0)
					if err != nil {
						return err
					}
					if ack {
						acked = true
						if err := walk(v, b); err != nil {
							return err
						}
					}
				}
			}
			if acked || again > fs.retries {
				return nil
			}
			fs.s.m.count(func(st *MasterStats) { st.Retries++ })
		}
	}
	err := walk(0, 32)
	return out, err
}

// scanOne finds one value of part p bit by bit, from bit 31 down.
func (fs *fastscan) scanOne(p Part) ([]uint32, error) {
	var value uint32
	for b := 31; b >= 0; b-- {
		found := false
		for try := 0; try <= fs.retries && !found; try++ {
			for _, bit := range [2]uint32{0, 1} {
				v := value | bit<<b
				ack, err := fs.query(v, uint8(b), p, p, 0)
				if err != nil {
					return nil, err
				}
				if ack {
					value, found = v, true
					break
				}
			}
		}
		if !found {
			return nil, nil
		}
	}
	return []uint32{value}, nil
}

// Fastscan lists the LSS addresses of every unconfigured slave (active
// and pending node-ID Unconfigured) in the waiting state, without
// selecting or changing any: it walks the address tree with Fastscan
// queries whose LSSNext keeps the slaves on the part being scanned, and
// re-positions the slaves (reset, then verification of the known prefix)
// for each part. The result is sorted by address.
//
// Each bit costs two queries, each at least one listening window, so a
// device costs about 260 windows (6.5 s with the default 25 ms). A lost
// frame can hide a device (the next Fastscan finds it); it cannot invent
// one. To give unconfigured devices node-IDs, use [Master.AssignAll].
// Answers for more than 127 devices (a slave that acknowledges every
// query, or more than 127 values of one part of the address over the
// whole listing, complete or not) end the listing with [ErrFastscan];
// with Max the walk stops once Max devices are found.
func (m *Master) Fastscan(ctx context.Context, o FastscanOptions) ([]Address, error) {
	s, err := m.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer s.end()
	fs := m.newFastscan(s, o)
	var out []Address
	full := func() bool { return o.Max > 0 && len(out) >= o.Max }
	// found counts the values found per part across all prefixes. Values
	// of one part under distinct prefixes stand for distinct devices, so
	// more than maxDevices values of any part, even when no address is
	// ever completed, mean a slave acknowledges queries no network of at
	// most 127 devices answers; this bounds the walk to about 4*127 part
	// scans.
	var found [PartSerial + 1]int
	// budget is how many more values part p may yield: the devices still
	// wanted (Max), or one beyond maxDevices for the part.
	budget := func(p Part) int {
		b := maxDevices + 1 - found[p]
		if o.Max > 0 {
			b = min(b, o.Max-len(out))
		}
		return b
	}
	// walk scans part p below prefix, which holds the parts before p.
	var walk func(p Part, prefix []uint32) error
	walk = func(p Part, prefix []uint32) error {
		ok, err := fs.position(prefix)
		if err != nil || !ok {
			return err
		}
		vals, err := fs.scanPart(p, false, budget(p))
		if err != nil {
			return err
		}
		if found[p] += len(vals); found[p] > maxDevices {
			return tooMany()
		}
		for _, v := range vals {
			if full() {
				return nil
			}
			next := append(append([]uint32(nil), prefix...), v)
			if p == PartSerial {
				out = append(out, Address{Vendor: next[0], Product: next[1], Revision: next[2], Serial: next[3]})
				if len(out) > maxDevices {
					return tooMany()
				}
				continue
			}
			if err := walk(p+1, next); err != nil {
				return err
			}
		}
		return nil
	}
	err = walk(PartVendor, nil)
	if err != nil && len(out) > maxDevices {
		out = out[:maxDevices]
	}
	return out, err
}

// tooMany reports a Fastscan answered for more devices than a network
// holds.
func tooMany() error {
	return fmt.Errorf("%w: more than %d devices answer (a slave acknowledges every query)", ErrFastscan, maxDevices)
}

// FastscanSelect identifies one unconfigured slave (the lowest address,
// unless frames are lost) with Fastscan and leaves it in the configuration state, as CANopenNode's
// CO_LSSmaster_IdentifyFastscan and python canopen's fast_scan do. ok is
// false when no unconfigured slave answers. When frames are lost the
// identification restarts (up to Retries+3 times) and finally fails with
// ErrFastscan. A restart cannot tell a lost answer from a late one, the
// answers' times can: the restarted identification listens twice the
// longest time an answer took (its first query, which every candidate
// answers, waits up to 8 windows), at least the configured window and at
// most 8 times it.
func (m *Master) FastscanSelect(ctx context.Context, o FastscanOptions) (a Address, ok bool, err error) {
	s, err := m.begin(ctx)
	if err != nil {
		return Address{}, false, err
	}
	defer s.end()
	return m.newFastscan(s, o).selectOne()
}

func (fs *fastscan) selectOne() (Address, bool, error) {
	attempts := fs.retries + fs.s.m.cfg.fsAttempts
	defer fs.widened(0)
	for attempt := range attempts {
		reset := fs.reset
		if attempt > 0 {
			fs.restart()
			reset = fs.remeasure
		}
		ok, err := reset()
		if err != nil || !ok {
			return Address{}, false, err
		}
		var a Address
		done := true
		for p := PartVendor; p <= PartSerial; p++ {
			vals, err := fs.scanPart(p, true, 1)
			if err != nil {
				return Address{}, false, err
			}
			if len(vals) == 0 {
				done = false
				break
			}
			a.SetPart(p, vals[0])
			ok, err := fs.verify(vals[0], p, (p+1)%4)
			if err != nil {
				return Address{}, false, err
			}
			if !ok {
				if p == PartSerial {
					// Only the acknowledgement may be lost: the slave is
					// then in the configuration state, where it no longer
					// answers Fastscan and would take the node-ID meant
					// for the next device selected.
					if err := fs.leave(); err != nil {
						return Address{}, false, err
					}
				}
				done = false
				break
			}
		}
		if done {
			return a, true, nil
		}
	}
	return Address{}, false, fmt.Errorf("%w after %d attempts", ErrFastscan, attempts)
}

// Assignment is a node-ID [Master.AssignAll] gave a device.
type Assignment struct {
	Address Address        `json:"address"`
	NodeID  canopen.NodeID `json:"nodeId"`
}

// AssignError reports an assignment that failed after the configure
// node-ID request was sent: the device may have taken NodeID (its
// confirmation, or the store, failed), so the node-ID must be treated as
// used.
type AssignError struct {
	Address Address
	NodeID  canopen.NodeID
	Err     error
}

// Error describes the failure.
func (e *AssignError) Error() string {
	return fmt.Sprintf("lss: assign node-ID %d to %v: %v", e.NodeID, e.Address, e.Err)
}

// Unwrap returns the cause.
func (e *AssignError) Unwrap() error { return e.Err }

// AssignOption configures [Master.AssignAll].
type AssignOption func(*assignConfig)

type assignConfig struct {
	store   bool
	fs      FastscanOptions
	max     int
	avoid   map[canopen.NodeID]bool
	handler func(Assignment)
	run     *assignRun // for handler: nil without one, or while another's runs
}

// AssignStore makes every device store its new node-ID (store
// configuration) before it leaves the configuration state.
func AssignStore() AssignOption { return func(c *assignConfig) { c.store = true } }

// AssignFastscan sets the Fastscan options (Max is ignored).
func AssignFastscan(o FastscanOptions) AssignOption { return func(c *assignConfig) { c.fs = o } }

// AssignMax stops after n devices (0: all).
func AssignMax(n int) AssignOption { return func(c *assignConfig) { c.max = n } }

// AssignAvoid skips node-IDs that are already in use.
func AssignAvoid(ids ...canopen.NodeID) AssignOption {
	return func(c *assignConfig) {
		for _, id := range ids {
			c.avoid[id] = true
		}
	}
}

// AssignHandler calls h with each assignment as it is made, in order, on a
// goroutine of its own: the run does not wait for h, and h cannot delay
// the services on the bus or those of another caller. A service of the
// master h calls is a service of another caller: it waits for the run to
// end ([Master.AssignAll]). Before it returns, AssignAll waits until h got
// every assignment, until its context ends or the master is closed: then
// h, when it still runs, is left running and counted
// (MasterStats.HandlerAbandoned), and the assignments it did not get are
// counted (MasterStats.EventsDropped); AssignAll returns all of them in
// any case. Inside a [Master.Configure] function, which holds the master,
// AssignAll does not wait for h, which gets the assignments meanwhile;
// [Master.Close] then waits for it, at most one second, and counts as
// AssignAll does.
//
// A master runs the handler of one AssignAll at a time: while one is still
// running, or has assignments waiting, from another call, h is not called,
// and the assignments are counted in MasterStats.EventsDropped. A handler that does not return normally
// is logged, and the run goes on.
func AssignHandler(h func(Assignment)) AssignOption { return func(c *assignConfig) { c.handler = h } }

// AssignAll gives every unconfigured device a node-ID, from first upwards
// (skipping [AssignAvoid]): one by one, it identifies a device with
// Fastscan (which leaves it in the configuration state), checks that this
// device and no other is in the configuration state, configures its
// node-ID (and stores it with [AssignStore]) and switches it back to
// waiting, upon which the device applies the node-ID (NMT reset
// communication) and leaves the Fastscan population. It ends when no
// unconfigured device answers, also when the last device took the last
// free node-ID; it fails with [ErrNoNodeID] only when a device is left
// without one.
//
// A device that keeps answering Fastscan with a pending node-ID (Lely
// lely-core's slave does until its next NMT reset communication) would be
// identified again: a device is given one node-ID per run. When Fastscan
// identifies a device that was given a node-ID already, AssignAll lists
// the remaining devices with [Master.Fastscan] instead (which selects
// none, so such a device cannot hide the others) and configures each by
// switch state selective.
//
// A node-ID is never offered twice: once a configure node-ID request is
// sent, the node-ID counts as used even when no confirmation arrives (the
// call then fails with an [*AssignError] naming it). Before each identification the master switches every
// slave to waiting and checks with "inquire node-ID" that none stayed in
// the configuration state, and again when the acknowledgement of the
// selection is lost; after it, it inquires the whole address and requires
// answers from the identified device only. An answer lost on the bus
// cannot be told from no answer, so these checks do not exclude two slaves
// in the configuration state on a link that loses frames (LIMITATIONS.md).
// The assignments made are returned also when an error ends the run.
//
// AssignAll is one sequence: from its first frame to its last no service
// called from another goroutine runs (it waits). The wait for the
// [AssignHandler] is not part of it.
func (m *Master) AssignAll(ctx context.Context, first canopen.NodeID, opts ...AssignOption) ([]Assignment, error) {
	if err := first.Check(); err != nil {
		return nil, fmt.Errorf("lss: %w", err)
	}
	c := assignConfig{avoid: map[canopen.NodeID]bool{}}
	for _, o := range opts {
		if o != nil {
			o(&c)
		}
	}
	c.fs.Max = 0
	if h := c.handler; h != nil {
		// Room for every node-ID: no assignment is dropped.
		c.run = m.startAssign(h, m.inSequence(ctx))
	}
	out, err := m.assignAll(ctx, first, &c)
	switch r := c.run; {
	case r == nil:
	case r.nested:
		r.q.Finish()
	default:
		m.drain(ctx, r.q)
	}
	return out, err
}

// assignRun is the delivery of one AssignAll to its handler. The master
// has one ([Master.assign]): the next starts when the handler of the last
// got everything and returned.
type assignRun struct {
	q      *deliver.Queue[Assignment]
	nested bool // in a Configure function: Close waits for it
}

// startAssign returns the run for h, nil while the last one is not over.
func (m *Master) startAssign(h func(Assignment), nested bool) *assignRun {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.state == 2 || m.assign != nil && !m.assign.q.Over() {
		return nil
	}
	m.assign = &assignRun{nested: nested,
		q: deliver.New("assign handler", int(canopen.MaxNodeID), m.cfg.log, func(as Assignment, _ uint64) { h(as) })}
	return m.assign
}

// drain waits until the assign handler got every assignment, ctx ends or
// the master is closed.
func (m *Master) drain(ctx context.Context, q *deliver.Queue[Assignment]) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(m.closing.ctx, cancel)()
	q.CloseCtx(ctx)
	m.countAssign(q.Stats())
}

// countAssign counts what the handler of a run did not get.
func (m *Master) countAssign(st deliver.Stats) {
	m.count(func(ms *MasterStats) {
		ms.HandlerAbandoned += st.Abandoned
		ms.EventsDropped += st.Discarded
	})
}

// assignAll is the sequence of [Master.AssignAll].
func (m *Master) assignAll(ctx context.Context, first canopen.NodeID, c *assignConfig) ([]Assignment, error) {
	ctx, done, err := m.sequence(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	var out []Assignment
	assigned := map[Address]bool{}
	next := first
	conflicts := 0
	for c.max == 0 || len(out) < c.max {
		for next <= canopen.MaxNodeID && c.avoid[next] {
			next++
		}
		if err := m.leaveConfiguration(ctx, c.fs); err != nil {
			return out, err
		}
		a, ok, err := m.FastscanSelect(ctx, c.fs)
		if err != nil {
			return out, err
		}
		if !ok {
			break
		}
		if assigned[a] {
			// The device answers Fastscan with its pending node-ID
			// (Lely): list the others instead of selecting it again.
			if err := m.SwitchStateGlobal(ctx, Waiting); err != nil {
				return out, err
			}
			return m.assignListed(ctx, c, out, assigned, next)
		}
		if next > canopen.MaxNodeID {
			_ = m.SwitchStateGlobal(context.WithoutCancel(ctx), Waiting)
			return out, ErrNoNodeID
		}
		alone, err := m.checkSelected(ctx, c.fs, a)
		if err != nil {
			return out, err
		}
		if !alone {
			m.count(func(st *MasterStats) { st.Conflicts++ })
			if conflicts++; conflicts > m.cfg.retries+m.cfg.fsAttempts {
				_ = m.SwitchStateGlobal(context.WithoutCancel(ctx), Waiting)
				return out, fmt.Errorf("%w: selection of %v not confirmed", ErrConflict, a)
			}
			continue
		}
		conflicts = 0
		id := next
		next++
		if err := m.assignSelected(ctx, c, a, id); err != nil {
			return out, err
		}
		out = m.assigned(c, out, assigned, a, id)
	}
	return out, m.leaveConfiguration(ctx, c.fs)
}

// assignSelected gives the slave in the configuration state (address a)
// the node-ID id, stores it when asked, and switches every slave back to
// waiting.
func (m *Master) assignSelected(ctx context.Context, c *assignConfig, a Address, id canopen.NodeID) error {
	err := m.SetNodeID(ctx, id)
	if err == nil && c.store {
		err = m.Store(ctx)
	}
	if werr := m.SwitchStateGlobal(context.WithoutCancel(ctx), Waiting); err == nil {
		err = werr
	}
	if err != nil {
		return &AssignError{Address: a, NodeID: id, Err: err}
	}
	return nil
}

// assigned records an assignment.
func (m *Master) assigned(c *assignConfig, out []Assignment, done map[Address]bool, a Address, id canopen.NodeID) []Assignment {
	as := Assignment{Address: a, NodeID: id}
	done[a] = true
	m.count(func(st *MasterStats) { st.Assigned++ })
	m.cfg.log.Info("lss node-ID assigned", "address", a.String(), "node", id)
	switch {
	case c.run != nil:
		c.run.q.Push(as)
	case c.handler != nil:
		m.count(func(st *MasterStats) { st.EventsDropped++ })
	}
	return append(out, as)
}

// assignListed is the end of [Master.AssignAll] when a device keeps
// answering Fastscan after it was given a node-ID: the devices that
// answer are listed with [Master.Fastscan], and each one without a
// node-ID from this run is selected by switch state selective and given
// the next node-ID.
func (m *Master) assignListed(ctx context.Context, c *assignConfig, out []Assignment, done map[Address]bool, next canopen.NodeID) ([]Assignment, error) {
	m.cfg.log.Info("lss: a device answers Fastscan with a pending node-ID; listing the remaining devices")
	list, err := m.Fastscan(ctx, c.fs)
	if err != nil {
		return out, err
	}
	for _, a := range list {
		if done[a] {
			continue
		}
		if c.max != 0 && len(out) >= c.max {
			break
		}
		for next <= canopen.MaxNodeID && c.avoid[next] {
			next++
		}
		if next > canopen.MaxNodeID {
			return out, ErrNoNodeID
		}
		if err := m.SwitchStateSelective(ctx, a); err != nil {
			return out, err
		}
		alone, err := m.checkSelected(ctx, c.fs, a)
		if err != nil {
			return out, err
		}
		if !alone {
			m.count(func(st *MasterStats) { st.Conflicts++ })
			_ = m.SwitchStateGlobal(context.WithoutCancel(ctx), Waiting)
			return out, fmt.Errorf("%w: selection of %v not confirmed", ErrConflict, a)
		}
		id := next
		next++
		if err := m.assignSelected(ctx, c, a, id); err != nil {
			return out, err
		}
		out = m.assigned(c, out, done, a, id)
	}
	return out, m.leaveConfiguration(ctx, c.fs)
}

// leaveConfiguration switches every slave to waiting and checks, with
// "inquire node-ID", that none answers: two silent checks in a row are
// required.
func (m *Master) leaveConfiguration(ctx context.Context, o FastscanOptions) error {
	s, err := m.begin(ctx)
	if err != nil {
		return err
	}
	defer s.end()
	return m.newFastscan(s, o).leave()
}

// leave is [Master.leaveConfiguration] within a session. The switch is
// sent before every check, as it is unconfirmed: a check is silent also
// when its request or the answer was lost.
func (fs *fastscan) leave() error {
	s, m := fs.s, fs.s.m
	silent := 0
	for round := 0; round < 2*(m.cfg.retries+m.cfg.fsAttempts); round++ {
		if err := s.send(frame(MasterID, CmdSwitchGlobal, byte(Waiting))); err != nil {
			return err
		}
		s.drain()
		if err := s.send(frame(MasterID, CmdInquireNodeID)); err != nil {
			return err
		}
		got, err := s.listen(fs.window, CmdInquireNodeID, 0)
		if err != nil {
			return err
		}
		if len(got) > 0 {
			silent = 0
			continue
		}
		if silent++; silent == 2 {
			return nil
		}
	}
	m.count(func(st *MasterStats) { st.Conflicts++ })
	return fmt.Errorf("%w: a slave stays in the configuration state", ErrConflict)
}

// checkSelected inquires the whole address of the slave(s) in the
// configuration state and reports whether a answered alone: every answer
// must equal a, and every part must be answered.
func (m *Master) checkSelected(ctx context.Context, o FastscanOptions, a Address) (bool, error) {
	s, err := m.begin(ctx)
	if err != nil {
		return false, err
	}
	defer s.end()
	fs := m.newFastscan(s, o)
	for p := PartVendor; p <= PartSerial; p++ {
		cs := CmdInquireVendor + Command(p)
		var got []canbus.Frame
		for attempt := 0; attempt <= fs.retries && len(got) == 0; attempt++ {
			s.drain()
			if err := s.send(frame(MasterID, cs)); err != nil {
				return false, err
			}
			if got, err = s.listen(fs.window, cs, fs.window); err != nil {
				return false, err
			}
		}
		if len(got) == 0 {
			return false, nil
		}
		for i := range got {
			if u32(&got[i]) != a.Part(p) {
				return false, nil
			}
		}
	}
	return true, nil
}
