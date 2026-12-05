// SPDX-License-Identifier: MIT

package od

import (
	"bytes"
	"context"
	"sync"
	"sync/atomic"
)

// WatcherStats are the counters of the delivery of value changes to the
// application's watchers.
type WatcherStats struct {
	// Delivered counts the value changes the watchers were called for.
	Delivered uint64 `json:"delivered"`
	// Coalesced counts the value changes not delivered because the same
	// sub-object changed again before its watchers were called: they see
	// the latest value.
	Coalesced uint64 `json:"coalesced"`
	// Failed counts the watcher calls that panicked or called
	// runtime.Goexit.
	Failed uint64 `json:"failed"`
}

// notifier delivers the value changes to the application's watchers on
// a goroutine of the dictionary's own: in the order the sub-objects
// first changed, the latest value of each. At most one change per
// sub-object waits, so what waits is bounded by the dictionary's size.
// The goroutine runs while changes wait and ends when none does.
type notifier struct {
	mu       sync.Mutex
	pending  map[*Variable][]byte
	order    []*Variable
	running  bool
	queued   uint64 // changes accepted (delivered or coalesced in the end)
	finished uint64 // changes delivered or coalesced
	progress chan struct{}

	delivered, coalesced, failed atomic.Uint64
}

// changed records a change of v (called with d.mu held).
func (n *notifier) changed(d *Dictionary, v *Variable, data []byte) {
	n.mu.Lock()
	if n.pending == nil {
		n.pending = map[*Variable][]byte{}
	}
	n.queued++
	if _, ok := n.pending[v]; ok {
		n.coalesced.Add(1)
		n.finished++
	} else {
		n.order = append(n.order, v)
	}
	n.pending[v] = data
	start := !n.running
	n.running = true
	n.mu.Unlock()
	if start {
		go n.work(d)
	}
}

// next takes the change waiting longest, or ends the goroutine.
func (n *notifier) next() (*Variable, []byte, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if len(n.order) == 0 {
		n.running = false
		n.signalLocked()
		return nil, nil, false
	}
	v := n.order[0]
	n.order[0] = nil
	n.order = n.order[1:]
	data := n.pending[v]
	delete(n.pending, v)
	return v, data, true
}

func (n *notifier) signalLocked() {
	if n.progress != nil {
		close(n.progress)
		n.progress = nil
	}
}

func (n *notifier) work(d *Dictionary) {
	for {
		v, data, ok := n.next()
		if !ok {
			return
		}
		for _, w := range d.appWatchers() {
			n.call(d, w, v, data)
		}
		n.done()
	}
}

// done counts a change delivered.
func (n *notifier) done() {
	n.delivered.Add(1)
	n.mu.Lock()
	n.finished++
	n.signalLocked()
	n.mu.Unlock()
}

// call runs one watcher. A panic is stopped; a runtime.Goexit ends this
// goroutine, so the change counts as delivered (the watchers after this
// one do not see it) and another goroutine takes over the delivery.
func (n *notifier) call(d *Dictionary, w Watcher, v *Variable, data []byte) {
	returned := false
	defer func() {
		if returned {
			return
		}
		n.failed.Add(1)
		if recover() == nil {
			n.done()
			go n.work(d)
		}
	}()
	w(v, bytes.Clone(data))
	returned = true
}

// WatcherStats returns the counters of the delivery to the application's
// watchers.
func (d *Dictionary) WatcherStats() WatcherStats {
	n := &d.notes
	return WatcherStats{Delivered: n.delivered.Load(), Coalesced: n.coalesced.Load(), Failed: n.failed.Load()}
}

// SyncWatchers waits until the application's watchers were called for
// every value change made before it was called (or that change was
// coalesced into a later one they were called for). It returns ctx's
// error when ctx ends first. Called from a watcher it would wait for
// itself: do not.
func (d *Dictionary) SyncWatchers(ctx context.Context) error {
	n := &d.notes
	n.mu.Lock()
	target := n.queued
	for n.finished < target {
		if n.progress == nil {
			n.progress = make(chan struct{})
		}
		ch := n.progress
		n.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ch:
		}
		n.mu.Lock()
	}
	n.mu.Unlock()
	return nil
}
