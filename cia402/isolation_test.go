// SPDX-License-Identifier: MIT

package cia402

import (
	"sync/atomic"
	"testing"
	"time"
)

// TestDriveCallbacksBounded (C6): while OnTransition blocks, 20000
// controlword writes that make transitions leave at most the event queue
// of callbacks waiting; the ones dropped are counted.
func TestDriveCallbacksBounded(t *testing.T) {
	var arm atomic.Bool
	entered, release := make(chan struct{}), make(chan struct{})
	td := newTestDrive(t, DriveConfig{OnTransition: func(from, to State, n int) {
		if arm.CompareAndSwap(true, false) {
			close(entered)
			<-release
		}
	}})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	td.drive.Step(time.Millisecond)
	arm.Store(true)
	go func() { _ = td.write(IndexControlword, 0, u16(0x06)) }()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("OnTransition not called")
	}
	const writes = 20000
	for i := range writes {
		cw := uint16(0x06)
		if i%2 == 0 {
			cw = 0x07
		}
		_ = td.write(IndexControlword, 0, u16(cw))
	}
	td.drive.mu.Lock()
	n := len(td.drive.events)
	td.drive.mu.Unlock()
	if n > 1024 {
		t.Errorf("%d transition callbacks pending after %d controlword writes while OnTransition blocks: no bound", n, writes)
	}
	if td.drive.EventsDropped() == 0 {
		t.Errorf("no callback counted as dropped after %d writes while OnTransition blocks (queue %d)", writes, DefaultEventQueue)
	}
	close(release)
}
