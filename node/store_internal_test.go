// SPDX-License-Identifier: MIT

package node

import (
	"encoding/binary"
	"errors"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/cdcf"
	"github.com/otfabric/go-canopen/lss"
	"github.com/otfabric/go-canopen/od"
	"github.com/otfabric/go-canopen/store"
)

// storeNode is a node with only what its store transactions use.
func storeNode(s store.Store) *Node {
	return &Node{
		cfg:      config{store: s, storeTO: time.Second},
		log:      slog.New(slog.DiscardHandler),
		storeSem: make(chan struct{}, 1),
	}
}

// TestStoreTransactionOutcomes: a transaction past its bound is
// abandoned (ErrStoreUncertain) and keeps the reservation until it
// returns; one that panics fails with AbortHardware; one that waits for
// the reservation runs once it is free.
func TestStoreTransactionOutcomes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := storeNode(nil)
		hold := make(chan struct{})
		err := n.storeTx("tx", 0, time.Second, func() error { <-hold; return nil })
		if !errors.Is(err, ErrStoreUncertain) || n.storeAbandoned.Load() != 1 {
			t.Errorf("transaction past its bound: %v (abandoned %d)", err, n.storeAbandoned.Load())
		}
		if err := n.storeTx("tx", 0, time.Second, func() error { return nil }); !errors.Is(err, canopen.ErrBusy) {
			t.Errorf("transaction while the abandoned one runs: %v, want ErrBusy", err)
		}
		done := make(chan error, 1)
		go func() { done <- n.storeTx("tx", time.Minute, time.Second, func() error { return nil }) }()
		synctest.Wait()
		close(hold)
		if err := <-done; err != nil {
			t.Errorf("transaction that waited for the reservation: %v", err)
		}
		if err := n.storeTx("tx", 0, time.Second, func() error { panic("store") }); !errors.Is(err, canopen.AbortHardware) {
			t.Errorf("transaction that panics: %v, want AbortHardware", err)
		}
		if err := n.storeTx("tx", 0, time.Second, func() error { return nil }); err != nil {
			t.Errorf("transaction after a failed one: %v", err)
		}
	})
}

// TestStoreHookBusy: a write of the save signature while a transaction
// runs is refused with AbortLocalControl.
func TestStoreHookBusy(t *testing.T) {
	n := storeNode(store.NewMemory())
	n.storeSem <- struct{}{} // a transaction runs
	h := n.storeHook(store.SignatureSave, func(uint8) error {
		return n.storeTx("tx", 0, time.Second, func() error { return nil })
	})
	sig := binary.LittleEndian.AppendUint32(nil, store.SignatureSave)
	if err := h(&od.Variable{SubIndex: 1}, sig); !errors.Is(err, canopen.AbortLocalControl) {
		t.Errorf("save while a transaction runs: %v, want AbortLocalControl", err)
	}
}

// loadFailStore fails its Load.
type loadFailStore struct{ store.Memory }

var errLoad = errors.New("load")

func (*loadFailStore) Load() ([]cdcf.Entry, error) { return nil, errLoad }

// TestStoreLSSKeepsOtherEntries: storing the LSS settings keeps the other
// saved values and replaces the earlier LSS settings; a failing Load
// fails it.
func TestStoreLSSKeepsOtherEntries(t *testing.T) {
	mem := store.NewMemory()
	other := cdcf.Entry{Index: 0x2000, SubIndex: 1, Data: []byte{9}}
	if err := mem.Save([]cdcf.Entry{other, {Index: lssStoreIndex, SubIndex: lssStoreNodeID, Data: []byte{3}}}); err != nil {
		t.Fatal(err)
	}
	n := storeNode(mem)
	if err := n.storeLSS(lss.Settings{NodeID: 9}); err != nil {
		t.Fatal(err)
	}
	saved, _ := mem.Load()
	if len(saved) != 2 || saved[0].Index != other.Index || saved[1].Data[0] != 9 {
		t.Errorf("saved %v, want the other entry and node-ID 9", saved)
	}
	if err := storeNode(&loadFailStore{}).storeLSS(lss.Settings{NodeID: 9}); !errors.Is(err, errLoad) {
		t.Errorf("store with a failing Load: %v", err)
	}
}
