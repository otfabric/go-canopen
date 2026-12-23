// SPDX-License-Identifier: MIT

package node

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/cdcf"
	"github.com/otfabric/go-canopen/internal/callback"
	"github.com/otfabric/go-canopen/nmt"
	"github.com/otfabric/go-canopen/od"
	"github.com/otfabric/go-canopen/store"
)

// ErrNoStore reports a store or restore request on a node without
// [WithStore].
var ErrNoStore = errors.New("node: no parameter store")

// ErrStoreUncertain reports a store transaction after which it is not
// known whether the parameters were saved: one that did not end within its
// bound ([WithStoreTimeouts]), whose store call goes on on its own
// goroutine (every transaction is refused until that call returns), and
// one whose Save returned an error or did not return normally, which can
// have replaced the saved values before it failed.
var ErrStoreUncertain = errors.New("node: outcome of the parameter store transaction unknown")

// errStoreBusy is the error of a transaction requested while another
// runs (or an abandoned one still runs).
var errStoreBusy = fmt.Errorf("node: parameter store in use: %w", canopen.ErrBusy)

// storeTx runs f, a transaction of the application's store, with the
// store's reservation held: it waits at most wait for the reservation
// (0: not at all) and at most bound for f, which runs on a goroutine of
// its own. A transaction that does not end in time is abandoned: it keeps
// the reservation until it returns, so that no other transaction runs
// meanwhile, and the caller gets ErrStoreUncertain. A store call that
// does not return normally is logged and fails the transaction. A failure of
// Save ([Node.storeSave]) wraps ErrStoreUncertain. The store's error is
// formatted where the store ran: its methods are the application's too.
func (n *Node) storeTx(name string, wait, bound time.Duration, f func() error) error {
	if !n.reserveStore(wait) {
		n.storeBusy.Add(1)
		return fmt.Errorf("node: %s: %w", name, errStoreBusy)
	}
	n.storeSaving.Store(false)
	var err error
	fail, r := callback.CallCtx(context.Background(), bound, "store", callback.Func(func() {
		if e := f(); e != nil {
			err = fmt.Errorf("node: %s: %w", name, e)
		}
	}), n.releaseStore)
	if r == callback.Abandoned {
		n.storeAbandoned.Add(1)
		n.log.Warn("node: parameter store did not answer in time", "transaction", name, "bound", bound)
		return fmt.Errorf("node: %s: no answer within %v: %w", name, bound, ErrStoreUncertain)
	}
	saving := n.storeSaving.Load()
	n.releaseStore()
	if fail != nil {
		fail.Report(n.log)
		if saving {
			return fmt.Errorf("node: %s: store call did not return normally: %w: %w", name, ErrStoreUncertain, canopen.AbortHardware)
		}
		return fmt.Errorf("node: %s: store call did not return normally: %w", name, canopen.AbortHardware)
	}
	return err
}

// storeSave is the Save of a transaction. A Save that fails can have
// replaced the values already: its error wraps ErrStoreUncertain.
func (n *Node) storeSave(entries []cdcf.Entry) error {
	n.storeSaving.Store(true)
	if err := n.cfg.store.Save(entries); err != nil {
		return fmt.Errorf("%w: %w", ErrStoreUncertain, err)
	}
	n.storeSaving.Store(false)
	return nil
}

// reserveStore takes the store's reservation, waiting at most wait.
func (n *Node) reserveStore(wait time.Duration) bool {
	select {
	case n.storeSem <- struct{}{}:
		return true
	default:
	}
	if wait <= 0 {
		return false
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case n.storeSem <- struct{}{}:
		return true
	case <-t.C:
		return false
	}
}

func (n *Node) releaseStore() { <-n.storeSem }

// loadStored applies the saved values of the areas a reset (or the
// creation of the node, kind 0) restores: everything for a reset node or
// the creation, the communication area for a reset communication.
func (n *Node) loadStored(kind nmt.ResetKind) error {
	return n.loadStoredWithin(kind, n.cfg.storeTO, n.cfg.storeTO)
}

// loadStoredReset is loadStored in an NMT reset: the wait for a
// transaction in progress and the load together are bounded by the reset
// bound, so that the NMT slave goes on with its next command. Past it the
// reset goes on with the values the dictionary holds.
func (n *Node) loadStoredReset(kind nmt.ResetKind) error {
	start := time.Now()
	err := n.loadStoredWithin(kind, n.cfg.resetTO, func() time.Duration {
		return max(n.cfg.resetTO-time.Since(start), time.Millisecond)
	}())
	if err != nil {
		n.storeSkipped.Add(1)
	}
	return err
}

func (n *Node) loadStoredWithin(kind nmt.ResetKind, wait, bound time.Duration) error {
	s := n.cfg.store
	if s == nil {
		return nil
	}
	var entries []cdcf.Entry
	if err := n.storeTx("load parameters", wait, bound, func() (err error) {
		entries, err = s.Load()
		return err
	}); err != nil {
		return err
	}
	first, last := nmt.CommunicationAreaFirst, nmt.ApplicationAreaLast
	if kind == nmt.ResetCommunication {
		last = nmt.CommunicationAreaLast
	}
	if err := store.Apply(n.d, entries, first, last); err != nil {
		// A value the dictionary no longer accepts (another firmware):
		// the others are applied, the default stays for this one.
		n.log.Warn("node: stored parameters not applied", "error", err)
	}
	return nil
}

// installStore registers the hooks of 0x1010 and 0x1011 on the
// dictionary (with a store, when the objects exist).
func (n *Node) installStore() {
	if n.cfg.store == nil {
		return
	}
	one := func(*od.Variable, []byte) ([]byte, error) {
		// Bit 0: the device saves (restores) on command.
		return []byte{1, 0, 0, 0}, nil
	}
	if n.has(store.IndexStore) {
		n.unhook = append(n.unhook,
			n.d.OnWrite(store.IndexStore, -1, n.storeHook(store.SignatureSave, n.SaveParameters)),
			n.d.OnRead(store.IndexStore, -1, subsOnly(one)))
	}
	if n.has(store.IndexRestore) {
		n.unhook = append(n.unhook,
			n.d.OnWrite(store.IndexRestore, -1, n.storeHook(store.SignatureLoad, n.RestoreDefaults)),
			n.d.OnRead(store.IndexRestore, -1, subsOnly(one)))
	}
}

// subsOnly applies a read hook to sub-indices 1.. only.
func subsOnly(h od.ReadHook) od.ReadHook {
	return func(v *od.Variable, stored []byte) ([]byte, error) {
		if v.SubIndex == 0 {
			return stored, nil
		}
		return h(v, stored)
	}
}

// storeHook refuses a write without the signature (CiA 301: abort "data
// cannot be transferred or stored") and runs the request otherwise.
func (n *Node) storeHook(sig uint32, do func(uint8) error) od.WriteHook {
	return func(v *od.Variable, data []byte) error {
		if v.SubIndex == 0 {
			return nil
		}
		if len(data) != 4 || binary.LittleEndian.Uint32(data) != sig {
			return canopen.AbortTransfer
		}
		if err := do(v.SubIndex); err != nil {
			n.log.Warn("node: parameter store request failed", "sub", v.SubIndex, "error", err)
			if errors.Is(err, canopen.ErrBusy) {
				return canopen.AbortLocalControl
			}
			if ac, ok := errors.AsType[canopen.AbortCode](err); ok {
				return ac
			}
			return canopen.AbortHardware
		}
		return nil
	}
}

// SaveParameters saves the current values of a group of parameters (the
// sub-index of 0x1010: [store.All], [store.Communication],
// [store.Application], [store.Manufacturer]) to the store of
// [WithStore], as a write of "save" to 0x1010 does. The parameters are
// the sub-objects with access rw ([store.Parameter]). Values saved
// earlier for other groups are kept. It fails with an error wrapping
// [canopen.ErrBusy] while another store transaction runs, and with one
// wrapping [ErrStoreUncertain] when the store does not answer in time or
// its Save fails: the values may have been saved ([WithStore]).
func (n *Node) SaveParameters(group uint8) error {
	s := n.cfg.store
	if s == nil {
		return ErrNoStore
	}
	first, last, ok := store.Range(group)
	if !ok {
		return fmt.Errorf("node: store group %d: %w", group, canopen.AbortTransfer)
	}
	// The snapshot is the library's, taken before the store runs.
	snap := store.Snapshot(n.d, first, last)
	if err := n.storeTx("save parameters", 0, n.cfg.storeTO, func() error {
		saved, err := s.Load()
		if err != nil {
			return err
		}
		return n.storeSave(store.Merge(saved, snap, first, last))
	}); err != nil {
		return err
	}
	n.log.Info("node parameters saved", "group", group)
	return nil
}

// RestoreDefaults deletes the saved values of a group of parameters (the
// sub-index of 0x1011), as a write of "load" to 0x1011 does: the default
// values apply from the next reset (node or communication, as the group
// requires) on. The current values do not change.
func (n *Node) RestoreDefaults(group uint8) error {
	s := n.cfg.store
	if s == nil {
		return ErrNoStore
	}
	first, last, ok := store.Range(group)
	if !ok {
		return fmt.Errorf("node: restore group %d: %w", group, canopen.AbortTransfer)
	}
	if err := n.storeTx("restore defaults", 0, n.cfg.storeTO, func() error {
		saved, err := s.Load()
		if err != nil {
			return err
		}
		return n.storeSave(store.Without(saved, first, last))
	}); err != nil {
		return err
	}
	n.log.Info("node defaults restored", "group", group)
	return nil
}
