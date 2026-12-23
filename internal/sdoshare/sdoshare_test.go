// SPDX-License-Identifier: MIT

package sdoshare

import (
	"testing"
	"time"

	"github.com/otfabric/go-canopen/internal/deliver"
)

func TestState(t *testing.T) {
	s := New()
	if s.Stats() != (deliver.Stats{}) || s.Owns() {
		t.Error("a state without events counts")
	}
	s.Close(time.Second)
	owns := make(chan bool, 1)
	built := 0
	build := func() Events {
		built++
		return deliver.New("h", 1, nil, func(int, uint64) { owns <- s.Owns() })
	}
	q := s.Queue(build)
	if s.Queue(build) != q || built != 1 {
		t.Errorf("%d queues built, want one", built)
	}
	q.(*deliver.Queue[int]).Push(1)
	if !<-owns {
		t.Error("the handler does not own the state")
	}
	s.Close(time.Second)
	if st := s.Stats(); st.Delivered != 1 {
		t.Errorf("stats %+v", st)
	}
	SetOption(func(st *State) any { return st })
	if Option(s) != any(s) {
		t.Error("the option installed is not used")
	}
}
