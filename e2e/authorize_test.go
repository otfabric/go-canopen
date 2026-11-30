// SPDX-License-Identifier: MIT

package e2e

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/internal/nettest"
	"github.com/otfabric/go-canopen/master"
	"github.com/otfabric/go-canopen/nmt"
	"github.com/otfabric/go-canopen/node"
	"github.com/otfabric/go-canopen/sdo"
	"github.com/otfabric/go-canopen/usdo"
)

// runAuthorization runs the decision points of a node against a master:
// the SDO server refuses a download of one object and allows the rest,
// the NMT slave refuses stop and a reset (after which the SDO server still
// answers), and the USDO server of a CANopen FD node refuses a download.
// The refused requests reach nothing; the events report each decision.
func runAuthorization(t *testing.T, open opener) {
	ctx := nettest.Ctx(t)
	m, ev := newMaster(t, open(t, false))
	d := nettest.Dict(t, 5, nil)
	var refusedSDO, completedSDO atomic.Int32
	n := startNode(t, open(t, false), d,
		node.WithSDOServerOptions(
			sdo.WithAuthorizer(func(_ context.Context, r sdo.Request) error {
				if r.Op == sdo.OpDownload && r.Index == nettest.IdxParam {
					return canopen.AbortLocalControl
				}
				return nil
			}),
			sdo.WithEvents(func(e sdo.Event) {
				switch {
				case e.Kind == sdo.EventDecided && e.Code != 0:
					refusedSDO.Add(1)
				case e.Kind == sdo.EventCompleted && e.Op == sdo.OpDownload:
					completedSDO.Add(1)
				}
			})),
		node.WithNMTAuthorizer(func(_ context.Context, r nmt.CommandRequest) error {
			if r.Command == canopen.NMTStop || r.Command == canopen.NMTResetCommunication {
				return errors.New("refused by the application")
			}
			return nil
		}))
	ev.wait(t, "boot-up 5", 1, is(master.EventBootUp, 5))
	c, err := m.SDO(5)
	must(t, err)
	if err := c.Download(ctx, nettest.IdxParam, 0, u32(1)); !errors.Is(err, canopen.AbortLocalControl) {
		t.Fatalf("refused download: %v", err)
	}
	if v, err := c.Upload(ctx, nettest.IdxParam, 0); err != nil || string(v) != string(u32(0x12345678)) {
		t.Fatalf("upload after the refusal: % X, %v", v, err)
	}
	must(t, c.Download(ctx, nettest.IdxOut32, 0, u32(7)))
	// The completed event follows the confirmation of the download.
	nettest.Eventually(t, 5*time.Second, "the completed download event", func() bool { return completedSDO.Load() >= 1 })
	if refusedSDO.Load() != 1 || completedSDO.Load() != 1 {
		t.Fatalf("SDO events: %d refused, %d completed downloads", refusedSDO.Load(), completedSDO.Load())
	}

	must(t, m.StartNode(ctx, 5))
	waitNode(t, n, canopen.StateOperational)
	must(t, m.NMT(ctx, 5, canopen.NMTStop))
	must(t, m.NMT(ctx, 0, canopen.NMTResetCommunication))
	nettest.Eventually(t, 5*time.Second, "two NMT refusals", func() bool { return n.Stats().NMT.Refused == 2 })
	if n.State() != canopen.StateOperational || n.Stats().Resets != 0 {
		t.Fatalf("state %v, resets %d after refused commands", n.State(), n.Stats().Resets)
	}
	// After the refused reset the SDO server answers again.
	nettest.Eventually(t, 5*time.Second, "SDO after the refused reset", func() bool {
		_, err := c.Upload(ctx, 0x1000, 0)
		return err == nil
	})

	// CANopen FD: the USDO server's Authorizer.
	fm, fev := newMaster(t, open(t, true), master.WithFD(true), master.WithUSDOClient(0x7F, usdo.WithTimeout(500*time.Millisecond)))
	fd := nettest.Dict(t, 6, nil)
	var clients atomic.Int32
	startNode(t, open(t, true), fd, node.WithFD(true), node.WithUSDOServerOptions(usdo.WithAuthorizer(func(_ context.Context, r usdo.Request) error {
		clients.Store(int32(r.Client))
		if r.Op == usdo.OpDownload {
			return usdo.AbortReadOnly
		}
		return nil
	})))
	fev.wait(t, "boot-up 6", 1, is(master.EventBootUp, 6))
	uc, err := fm.USDO()
	must(t, err)
	if err := uc.Download(ctx, 6, nettest.IdxParam, 0, u32(1)); !errors.Is(err, usdo.AbortReadOnly) {
		t.Fatalf("refused USDO download: %v", err)
	}
	if v, err := uc.Upload(ctx, 6, nettest.IdxParam, 0); err != nil || string(v) != string(u32(0x12345678)) {
		t.Fatalf("USDO upload: % X, %v", v, err)
	}
	if clients.Load() != 0x7F {
		t.Fatalf("claimed client %d, want 127", clients.Load())
	}
}
