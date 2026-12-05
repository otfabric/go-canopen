// SPDX-License-Identifier: MIT

package usdo

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canbus/virtual"
	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/internal/testbus"
)

// lossy is a bus that loses the frames it sends whose index among those
// sent (from 0) is in drop: the receiver never sees them.
type lossy struct {
	canopen.Bus
	mu   sync.Mutex
	n    int
	drop func(n int) bool
}

func (l *lossy) Send(ctx context.Context, f *canbus.Frame) error {
	l.mu.Lock()
	n := l.n
	l.n++
	l.mu.Unlock()
	if l.drop(n) {
		return nil
	}
	return l.Bus.Send(ctx, f)
}

func dropRange(from, to int) func(int) bool {
	return func(n int) bool { return n >= from && n <= to }
}

func never(int) bool { return false }

// TestTransferFrameLoss loses chosen frames of segmented and bulk
// transfers and checks that each fails cleanly: USDO repeats nothing, so
// no lost frame can be recovered, and none may yield wrong data.
func TestTransferFrameLoss(t *testing.T) {
	const segs = 300 // more than 256: the counter wraps
	// Client frames: 0 initiate, 1..segs-1 segments, segs the last one.
	// Server frames, upload: 0 initiate response, 1.. segments.
	cases := []struct {
		name               string
		upload, bulk       bool
		clientTx, serverTx func(int) bool
	}{
		{name: "segmented download, segment lost", clientTx: dropRange(2, 2), serverTx: never},
		{name: "segmented download, confirmation lost", clientTx: never, serverTx: dropRange(2, 2)},
		{name: "segmented download, last segment lost", clientTx: dropRange(segs, segs), serverTx: never},
		{name: "bulk download, segment lost", bulk: true, clientTx: dropRange(2, 2), serverTx: never},
		{name: "bulk download, 256 segments lost (counter wraps)", bulk: true, clientTx: dropRange(2, 257), serverTx: never},
		{name: "bulk download, 255 segments lost", bulk: true, clientTx: dropRange(2, 256), serverTx: never},
		{name: "bulk download, last segment lost", bulk: true, clientTx: dropRange(segs, segs), serverTx: never},
		{name: "upload, segment lost", upload: true, clientTx: never, serverTx: dropRange(2, 2)},
		{name: "upload, request lost", upload: true, clientTx: dropRange(2, 2), serverTx: never},
		{name: "upload, last segment lost", upload: true, clientTx: never, serverTx: dropRange(segs, segs)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := testbus.Ports(t, 2, virtual.WithFD())
				_, d := startServer(t, &lossy{Bus: p[0], drop: tc.serverTx}, 5, WithTimeout(100*time.Millisecond))
				c := startClient(t, &lossy{Bus: p[1], drop: tc.clientTx}, 1, WithTimeout(100*time.Millisecond))
				want := pattern(segs*SegmentSize, 3)
				old := pattern(10, 9)
				if err := d.Set(idxDomain, 0, old); err != nil {
					t.Fatal(err)
				}
				ctx := context.Background()
				var got []byte
				var err error
				if tc.upload {
					if err := d.Set(idxDomain, 0, want); err != nil {
						t.Fatal(err)
					}
					got, err = c.Upload(ctx, 5, idxDomain, 0)
				} else {
					err = c.Download(ctx, 5, idxDomain, 0, want, UseBulk(tc.bulk))
					got, _ = d.Get(idxDomain, 0)
				}
				var ae *AbortError
				switch {
				case err == nil:
					t.Fatalf("success (%d bytes, equal %v), want a clean failure", len(got), bytes.Equal(got, want))
				case !errors.As(err, &ae) && !errors.Is(err, canopen.ErrTimeout):
					t.Fatalf("unclean error %v", err)
				case !tc.upload && !bytes.Equal(got, old):
					t.Fatalf("failed download stored %d bytes", len(got))
				}
				t.Logf("err = %v", err)
			})
		})
	}
}
