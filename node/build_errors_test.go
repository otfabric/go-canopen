// SPDX-License-Identifier: MIT

package node_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/internal/nettest"
	"github.com/otfabric/go-canopen/internal/testbus"
	"github.com/otfabric/go-canopen/node"
	"github.com/otfabric/go-canopen/od"
)

// noSub0 is a RECORD with sub-index 01h only, as a malformed EDS or a
// hand-built dictionary can have it: the dictionary takes it (Add), and
// the value a service reads from sub-index 00h is missing.
func noSub0(index uint16, dt canopen.DataType, def any) *od.Object {
	v := od.Sub(1, "value", dt, od.AccessRW, def)
	v.Index = index
	return &od.Object{Index: index, Name: "malformed", Type: od.ObjectRecord, Subs: []*od.Variable{v}}
}

// TestNewRefusesMalformedServiceObjects: a guard time (0x100C) or COB-ID
// TIME (0x1012) object without sub-index 00h cannot configure the node
// guarding responder or the TIME consumer. New returns the service's error, and
// the services it had built are closed: no goroutine is left.
func TestNewRefusesMalformedServiceObjects(t *testing.T) {
	for _, tc := range []struct {
		name, service string
		add           func(d *od.Dictionary) error
	}{
		{"guard time", "nmt: guard time 0x100C", func(d *od.Dictionary) error {
			d.Remove(od.IndexGuardTime)
			d.Remove(od.IndexLifeTimeFactor)
			if err := d.Add(noSub0(od.IndexGuardTime, canopen.Unsigned16, uint16(100))); err != nil {
				return err
			}
			return d.Add(od.NewVar(od.IndexLifeTimeFactor, "Life time factor", canopen.Unsigned8, od.AccessRW, uint8(3)))
		}},
		{"COB-ID TIME", "timestamp: COB-ID TIME 0x1012", func(d *od.Dictionary) error {
			d.Remove(od.IndexCOBIDTime)
			return d.Add(noSub0(od.IndexCOBIDTime, canopen.Unsigned32, uint32(0x100)))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bus := testbus.Ports(t, 1)[0]
			d := nettest.Dict(t, 5, nil)
			// The heartbeat consumer is built before both, so that its
			// queue is closed again too.
			if d.Object(od.IndexConsumerHeartbeat) == nil {
				t.Fatal("test dictionary without 0x1016")
			}
			if err := tc.add(d); err != nil {
				t.Fatal(err)
			}
			nettest.CheckLeaks(t)
			n, err := node.New(bus, d)
			if n != nil || !errors.Is(err, canopen.AbortNoSubIndex) || !strings.Contains(err.Error(), tc.service) {
				t.Fatalf("New: %v; want %q failing with %v", err, tc.service, canopen.AbortNoSubIndex)
			}
		})
	}
}
