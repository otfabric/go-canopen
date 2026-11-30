// SPDX-License-Identifier: MIT

package lss

import (
	"context"
	"errors"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/internal/testbus"
)

var authAddr = Address{Vendor: 1, Product: 2, Revision: 3, Serial: 0x3001}

// effects counts the calls of every configuration handler of a slave.
type effects struct{ nodeID, bitRate, activate, store atomic.Int32 }

func (e *effects) total() int32 {
	return e.nodeID.Load() + e.bitRate.Load() + e.activate.Load() + e.store.Load()
}

func (e *effects) options() []SlaveOption {
	return []SlaveOption{
		WithNodeIDHandler(func(canopen.NodeID) error { e.nodeID.Add(1); return nil }),
		WithBitTimingHandler(func(uint8, BitTiming) error { e.bitRate.Add(1); return nil }),
		WithActivateHandler(func(Settings, time.Duration) { e.activate.Add(1) }),
		WithStoreHandler(func(Settings) error { e.store.Add(1); return nil }),
	}
}

// configure runs fn in the configuration state of a slave with the
// given options and every handler, and returns the slave and its
// handler calls.
func configure(t *testing.T, fn func(ctx context.Context, m *Master) error, opts ...SlaveOption) (*Slave, *effects, error) {
	t.Helper()
	ports := testbus.Ports(t, 2)
	m := startMaster(t, ports[0])
	var e effects
	s := startSlave(t, ports[1], authAddr, 5, append(e.options(), opts...)...)
	err := m.Configure(ctxT(t), authAddr, func(ctx context.Context) error { return fn(ctx, m) })
	return s, &e, err
}

// services are the configuration services a slave asks about, with the
// error code a plain refusal answers (none for activate).
var services = []struct {
	name string
	cmd  Command
	code uint8
	call func(ctx context.Context, m *Master) error
}{
	{"node-ID", CmdConfigureNodeID, CodeOutOfRange, func(ctx context.Context, m *Master) error { return m.SetNodeID(ctx, 6) }},
	{"bit timing", CmdConfigureBitTiming, CodeOutOfRange, func(ctx context.Context, m *Master) error { return m.SetBitTiming(ctx, BitTiming(4)) }},
	{"bit timing table", CmdConfigureBitTiming, CodeOutOfRange, func(ctx context.Context, m *Master) error { return m.SetBitTimingTable(ctx, 1, 0) }},
	{"activate", CmdActivateBitTiming, 0, func(ctx context.Context, m *Master) error { return m.ActivateBitTiming(ctx, 0) }},
	{"store", CmdStore, CodeStoreFailed, func(ctx context.Context, m *Master) error { return m.Store(ctx) }},
}

func TestAuthorizeRefusesEveryService(t *testing.T) {
	for _, svc := range services {
		t.Run(svc.name, func(t *testing.T) {
			var asked atomic.Int32
			decisions := make(chan Decision, 4)
			s, e, err := configure(t, svc.call,
				WithAuthorizer(func(_ context.Context, r Request) error {
					asked.Add(1)
					if r.Command != svc.cmd || r.ID == 0 {
						t.Errorf("request %+v", r)
					}
					return errors.New("no")
				}),
				WithDecisionHandler(func(d Decision) { decisions <- d }))
			var ce *ConfigError
			switch {
			case svc.code == 0 && err != nil:
				t.Fatal(err)
			case svc.code != 0 && (!errors.As(err, &ce) || ce.Code != svc.code):
				t.Fatalf("error %v, want code %d", err, svc.code)
			}
			d := <-decisions
			if !d.Refused || d.Err == nil || d.Code != svc.code || d.Command != svc.cmd {
				t.Fatalf("decision %+v", d)
			}
			if asked.Load() != 1 || e.total() != 0 || s.Pending() != (Settings{NodeID: 5}) {
				t.Fatalf("asked %d, handler calls %d, pending %+v", asked.Load(), e.total(), s.Pending())
			}
		})
	}
}

func TestAuthorizeAllowsEveryService(t *testing.T) {
	for _, svc := range services {
		t.Run(svc.name, func(t *testing.T) {
			decisions := make(chan Decision, 4)
			_, e, err := configure(t, svc.call,
				WithAuthorizer(func(context.Context, Request) error { return nil }),
				WithDecisionHandler(func(d Decision) { decisions <- d }))
			if err != nil {
				t.Fatal(err)
			}
			d := <-decisions
			if d.Refused || d.Code != CodeOK {
				t.Fatalf("decision %+v", d)
			}
			eventually(t, time.Second, func() bool { return e.total() == 1 })
		})
	}
}

func TestAuthorizeRequestFields(t *testing.T) {
	reqs := make(chan Request, 8)
	_, _, err := configure(t, func(ctx context.Context, m *Master) error {
		for _, f := range []func() error{
			func() error { return m.SetNodeID(ctx, 9) },
			func() error { return m.SetBitTimingTable(ctx, 0, 3) },
			func() error { return m.ActivateBitTiming(ctx, 20*time.Millisecond) },
			func() error { return m.Store(ctx) },
		} {
			if err := f(); err != nil {
				return err
			}
		}
		return nil
	}, WithAuthorizer(func(_ context.Context, r Request) error { reqs <- r; return nil }))
	if err != nil {
		t.Fatal(err)
	}
	want := Settings{NodeID: 9, BitTimingSet: true, BitTiming: 3}
	for _, ok := range []func(Request) bool{
		func(r Request) bool { return r.Command == CmdConfigureNodeID && r.NodeID == 9 },
		func(r Request) bool { return r.Command == CmdConfigureBitTiming && r.Selector == 0 && r.BitTiming == 3 },
		func(r Request) bool {
			return r.Command == CmdActivateBitTiming && r.Delay == 20*time.Millisecond && r.Pending == want
		},
		func(r Request) bool { return r.Command == CmdStore && r.Pending == want },
	} {
		if r := <-reqs; !ok(r) {
			t.Fatalf("request %+v", r)
		}
	}
}

func TestAuthorizeConfigErrorCode(t *testing.T) {
	_, e, err := configure(t, services[0].call, WithAuthorizer(func(context.Context, Request) error {
		return &ConfigError{Code: CodeImplementSpec, Spec: 7}
	}))
	var ce *ConfigError
	if !errors.As(err, &ce) || ce.Code != CodeImplementSpec || ce.Spec != 7 || e.total() != 0 {
		t.Fatalf("error %v, handler calls %d", err, e.total())
	}
}

// A refusal before the range or table check is not asked about: the
// checks of CiA 305 come first.
func TestAuthorizeAfterChecks(t *testing.T) {
	var asked atomic.Int32
	_, _, err := configure(t, func(ctx context.Context, m *Master) error {
		return m.SetBitTimingTable(ctx, 0, 12)
	}, WithAuthorizer(func(context.Context, Request) error { asked.Add(1); return nil }))
	if !errors.As(err, new(*ConfigError)) || asked.Load() != 0 {
		t.Fatalf("error %v, asked %d", err, asked.Load())
	}
}

func TestAuthorizerFailures(t *testing.T) {
	for _, tc := range []struct {
		name   string
		decide func()
	}{
		{"panic", func() { panic("boom") }},
		{"goexit", runtime.Goexit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			decisions := make(chan Decision, 4)
			s, e, err := configure(t, func(ctx context.Context, m *Master) error {
				if err := m.SetNodeID(ctx, 6); !errors.As(err, new(*ConfigError)) {
					t.Errorf("first: %v", err)
				}
				return m.SetNodeID(ctx, 7) // the slave goes on
			}, WithDecisionHandler(func(d Decision) { decisions <- d }), WithAuthorizer(func(context.Context, Request) error {
				if calls.Add(1) == 1 {
					tc.decide()
				}
				return nil
			}))
			if err != nil {
				t.Fatal(err)
			}
			if d := <-decisions; !d.Refused || !errors.Is(d.Err, canopen.ErrDecisionFailed) {
				t.Fatalf("decision %+v", d)
			}
			if e.nodeID.Load() != 1 || s.Pending().NodeID != 7 {
				t.Fatalf("handler calls %d, pending %+v", e.nodeID.Load(), s.Pending())
			}
		})
	}
}

func TestAuthorizerLateAfterClose(t *testing.T) {
	ports := testbus.Ports(t, 2)
	m := startMaster(t, ports[0])
	var e effects
	entered := make(chan struct{})
	decisions := make(chan Decision, 1)
	s := startSlave(t, ports[1], authAddr, 5, append(e.options(),
		WithDecisionHandler(func(d Decision) { decisions <- d }),
		WithAuthorizer(func(ctx context.Context, _ Request) error {
			close(entered)
			<-ctx.Done()
			return nil
		}))...)
	go func() {
		<-entered
		_ = s.Close()
	}()
	_ = m.Configure(ctxT(t), authAddr, func(ctx context.Context) error { return m.SetNodeID(ctx, 6) })
	d := <-decisions
	if !d.Refused || !errors.Is(d.Err, canopen.ErrLateDecision) || e.total() != 0 || s.Pending().NodeID != 5 {
		t.Fatalf("decision %+v, handler calls %d, pending %+v", d, e.total(), s.Pending())
	}
}

func TestAuthorizerClosesSlave(t *testing.T) {
	ports := testbus.Ports(t, 2)
	m := startMaster(t, ports[0])
	var s *Slave
	closed := make(chan error, 1)
	s = startSlave(t, ports[1], authAddr, 5, WithAuthorizer(func(context.Context, Request) error {
		closed <- s.Close()
		return nil
	}))
	_ = m.Configure(ctxT(t), authAddr, func(ctx context.Context) error { return m.SetNodeID(ctx, 6) })
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close from the authorizer did not return")
	}
}

func TestDecisionHandlerFailureChangesNothing(t *testing.T) {
	for _, fail := range []func(){func() { panic("boom") }, runtime.Goexit} {
		s, e, err := configure(t, services[0].call, WithDecisionHandler(func(Decision) { fail() }))
		if err != nil || e.nodeID.Load() != 1 || s.Pending().NodeID != 6 {
			t.Fatalf("error %v, handler calls %d, pending %+v", err, e.nodeID.Load(), s.Pending())
		}
	}
}
