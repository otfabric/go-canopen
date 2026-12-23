// SPDX-License-Identifier: MIT

// Package sdoshare is what the successive SDO servers of one device share.
// Package node replaces its SDO server at every NMT reset (and at a
// refused one); the application's code the servers call stays the same, so
// a decision or a dictionary hook that one server abandoned, and that
// still runs, occupies a place in the next server too, and the events
// keep one queue.
package sdoshare

import (
	"sync"
	"time"

	"github.com/otfabric/go-canopen/internal/callback"
	"github.com/otfabric/go-canopen/internal/deliver"
)

// MaxCalls is how many decisions, and how many dictionary accesses that
// run hooks, may run at once: the one the server waits for and the ones it
// abandoned that did not return yet.
const MaxCalls = 4

// State is the state shared: see [New].
type State struct {
	// Authorizer runs the decisions, Hook the dictionary accesses that run
	// the application's hooks.
	Authorizer, Hook callback.Slot

	mu     sync.Mutex
	events Events
}

// Events is the queue of the servers' events (a *deliver.Queue).
type Events interface {
	deliver.Closer
	Stats() deliver.Stats
}

// New returns a State.
func New() *State {
	return &State{Authorizer: callback.Slot{Max: MaxCalls}, Hook: callback.Slot{Max: MaxCalls}}
}

// Queue returns the queue of the events, made by build when there is none.
func (s *State) Queue(build func() Events) Events {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.events == nil {
		s.events = build()
	}
	return s.events
}

// Stats returns the counters of the queue (zero without one).
func (s *State) Stats() deliver.Stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.events == nil {
		return deliver.Stats{}
	}
	return s.events.Stats()
}

// Close closes the queue, as deliver.Queue.Close does.
func (s *State) Close(bound time.Duration) {
	s.mu.Lock()
	q := s.events
	s.mu.Unlock()
	if q != nil {
		q.Close(bound)
	}
}

// Owns reports whether the caller is the handler of the events.
func (s *State) Owns() bool {
	s.mu.Lock()
	q := s.events
	s.mu.Unlock()
	return q != nil && q.Owns()
}

// option is set by package sdo.
var option func(*State) any

// SetOption installs the function that makes an sdo.ServerOption of a
// State.
func SetOption(f func(*State) any) { option = f }

// Option returns the sdo.ServerOption that makes a server use s, which
// whoever made s closes.
func Option(s *State) any { return option(s) }
