// SPDX-License-Identifier: MIT

package lss

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

// TestBlockedDecisionHandlerDelaysNothing (C1): a decision handler that
// does not return changes no service of the slave.
func TestBlockedDecisionHandlerDelaysNothing(t *testing.T) {
	hold := make(chan struct{})
	defer close(hold)
	s, e, err := configure(t, func(ctx context.Context, m *Master) error {
		for range 2 {
			if err := m.SetNodeID(ctx, 6); err != nil {
				return err
			}
		}
		return m.Store(ctx)
	}, WithDecisionHandler(func(Decision) { <-hold }))
	if err != nil || e.nodeID.Load() != 2 || e.store.Load() != 1 || s.Pending().NodeID != 6 {
		t.Errorf("error %v, %d node-IDs, %d stores, pending %+v", err, e.nodeID.Load(), e.store.Load(), s.Pending())
	}
}

// TestDecisionLoss (C6): the decisions a handler does not take are
// bounded, counted, and announced in the next one; Close waits at most one
// second.
func TestDecisionLoss(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hold := make(chan struct{})
		got := make(chan Decision, 2*decisionQueue)
		const more = decisionQueue + 10
		s, _, err := configure(t, func(ctx context.Context, m *Master) error {
			for range 1 + more {
				if err := m.SetNodeID(ctx, 6); err != nil {
					return err
				}
				synctest.Wait() // the handler holds the first
			}
			return nil
		}, WithDecisionHandler(func(d Decision) { <-hold; got <- d }))
		if err != nil {
			t.Fatal(err)
		}
		if n := s.Stats().EventsDropped; n != 10 {
			t.Errorf("%d decisions dropped, want 10", n)
		}
		hold <- struct{}{}
		hold <- struct{}{}
		synctest.Wait()
		if a, b := <-got, <-got; a.LostBefore != 0 || b.LostBefore != 10 {
			t.Errorf("LostBefore %d, %d, want 0, 10", a.LostBefore, b.LostBefore)
		}
		start := time.Now()
		_ = s.Close()
		if d := time.Since(start); d > time.Second {
			t.Errorf("Close took %v", d)
		}
		if st := s.Stats(); st.HandlerAbandoned != 1 || st.EventsDropped != 1+more-3 {
			t.Errorf("abandoned %d, dropped %d", st.HandlerAbandoned, st.EventsDropped)
		}
		close(hold)
	})
}

// TestAssignHandlerHoldsNothing (C1, C3): an assign handler that does not
// return holds neither the bus services of another caller nor, past its
// context, AssignAll, which returns every assignment.
func TestAssignHandlerHoldsNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, slaves := network(t, 1, 3)
		hold := make(chan struct{})
		entered := make(chan struct{}, len(slaves))
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		type result struct {
			as  []Assignment
			err error
		}
		done := make(chan result, 1)
		go func() {
			as, err := m.AssignAll(ctx, 10, AssignHandler(func(Assignment) { entered <- struct{}{}; <-hold }))
			done <- result{as, err}
		}()
		<-entered
		other, cancel2 := context.WithTimeout(context.Background(), 50*time.Second)
		defer cancel2()
		if err := m.SwitchStateGlobal(other, Waiting); err != nil {
			t.Errorf("a service of another caller while the handler blocks: %v", err)
		}
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		select {
		case r := <-done:
			if r.err != nil || len(r.as) != len(slaves) {
				t.Errorf("AssignAll = %v, %v, want %d assignments", r.as, r.err, len(slaves))
			}
		default:
			t.Error("AssignAll has not returned a minute after its context ended")
		}
		close(hold)
		synctest.Wait()
	})
}

// TestAssignHandlerServices: a handler that calls the master's services is
// served once the run ended, and AssignAll waits for it; closing the
// master ends the wait; inside a Configure function there is none.
func TestAssignHandlerServices(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, slaves := network(t, 1, 2)
		called := 0
		as, err := m.AssignAll(context.Background(), 10, AssignHandler(func(Assignment) {
			if err := m.SwitchStateGlobal(context.Background(), Waiting); err != nil {
				t.Error(err)
			}
			called++
		}))
		if err != nil || len(as) != len(slaves) || called != len(slaves) {
			t.Errorf("AssignAll = %v, %v; handler called %d times", as, err, called)
		}
	})
	synctest.Test(t, func(t *testing.T) {
		m, _ := network(t, 1, 2)
		hold, entered := make(chan struct{}), make(chan struct{}, 2)
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = m.AssignAll(context.Background(), 10, AssignHandler(func(Assignment) { entered <- struct{}{}; <-hold }))
		}()
		<-entered
		time.Sleep(time.Minute) // the run ended: AssignAll waits for the handler
		_ = m.Close()
		<-done
		if st := m.Stats(); st.HandlerAbandoned != 1 || st.EventsDropped != 1 {
			t.Errorf("abandoned %d, dropped %d, want 1 and 1", st.HandlerAbandoned, st.EventsDropped)
		}
		close(hold)
	})
	synctest.Test(t, func(t *testing.T) {
		m, slaves := network(t, 1, 2)
		ctx, done, err := m.sequence(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		called := make(chan error, 2)
		as, err := m.AssignAll(ctx, 10, AssignHandler(func(Assignment) { called <- m.SwitchStateGlobal(context.Background(), Waiting) }))
		if err != nil || len(as) != len(slaves) {
			t.Errorf("AssignAll in a sequence = %v, %v", as, err)
		}
		done()
		for range slaves {
			if err := <-called; err != nil {
				t.Error(err)
			}
		}
	})
}

// TestAssignHandlersBounded (C1, C5, C6): handlers that do not return cost
// a master one goroutine, however many runs; the assignments of the runs
// after are returned and counted, and a handler is called again once the
// last one returned.
func TestAssignHandlersBounded(t *testing.T) {
	for _, nested := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			m, slaves := network(t, 1, 1)
			hold := make(chan struct{})
			running := 0
			run := func(h func(Assignment)) {
				t.Helper()
				_ = m.SwitchStateGlobal(context.Background(), Waiting)
				if err := slaves[0].SetNodeID(Unconfigured); err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
				defer cancel()
				done := func() {}
				if nested {
					var err error
					if ctx, done, err = m.sequence(ctx); err != nil {
						t.Fatal(err)
					}
				}
				as, err := m.AssignAll(ctx, 10, AssignHandler(h))
				done()
				if err != nil || len(as) != 1 {
					t.Fatalf("AssignAll = %v, %v", as, err)
				}
				synctest.Wait()
			}
			for range 5 {
				run(func(Assignment) { running++; <-hold })
			}
			if running != 1 {
				t.Errorf("nested %v: %d handlers run, want 1", nested, running)
			}
			if st := m.Stats(); st.EventsDropped != 4 {
				t.Errorf("nested %v: %d assignments counted, want 4", nested, st.EventsDropped)
			}
			start := time.Now()
			if nested {
				_ = m.Close()
				if d := time.Since(start); d > time.Second {
					t.Errorf("Close took %v", d)
				}
			}
			if st := m.Stats(); st.HandlerAbandoned != 1 {
				t.Errorf("nested %v: %d handlers abandoned, want 1", nested, st.HandlerAbandoned)
			}
			close(hold)
			synctest.Wait()
			if !nested {
				called := false
				run(func(Assignment) { called = true })
				if !called {
					t.Error("no handler called after the last one returned")
				}
			}
		})
	}
}
