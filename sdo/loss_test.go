// SPDX-License-Identifier: MIT

package sdo

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/internal/testbus"
)

// lossy is a bus whose sent SDO frames pass through edit: the frame's
// index among those sent (from 0) and the frame; it returns the frame
// to send and whether to send it at all. A dropped frame is lost on the
// wire: the receiver never sees it. The frame with index twice-1 is
// received twice (an error in the last bit of its end of frame makes
// the sender repeat it).
type lossy struct {
	canopen.Bus
	mu    sync.Mutex
	n     int
	edit  func(n int, f frame) (frame, bool)
	twice int
}

func (l *lossy) Send(ctx context.Context, cf *canbus.Frame) error {
	f, ok := payload(cf)
	if !ok {
		return l.Bus.Send(ctx, cf)
	}
	l.mu.Lock()
	n := l.n
	l.n++
	l.mu.Unlock()
	f, keep := l.edit(n, f)
	if !keep {
		return nil
	}
	out := *cf
	copy(out.Data[:8], f[:])
	if n == l.twice-1 {
		if err := l.Bus.Send(ctx, &out); err != nil {
			return err
		}
	}
	return l.Bus.Send(ctx, &out)
}

// drop loses the frames with the given indices.
func drop(idx ...int) func(int, frame) (frame, bool) {
	return func(n int, f frame) (frame, bool) {
		for _, i := range idx {
			if n == i {
				return f, false
			}
		}
		return f, true
	}
}

// unsized also clears the size and CRC bits of the first frame (the
// initiate or its response): a peer that indicates no size and has no
// CRC, which CiA 301 allows.
func unsized(next func(int, frame) (frame, bool)) func(int, frame) (frame, bool) {
	return func(n int, f frame) (frame, bool) {
		if n == 0 {
			f[0] &^= 6
			f[4], f[5], f[6], f[7] = 0, 0, 0, 0
		}
		return next(n, f)
	}
}

type lossCase struct {
	name                     string
	upload                   bool
	block                    bool
	clientTx                 func(int, frame) (frame, bool) // edits the client's frames
	serverTx                 func(int, frame) (frame, bool) // edits the server's frames
	clientTwice, serverTwice int                            // index+1 of a frame received twice
	retries                  int
	wantOK                   bool // the transfer recovers
	wantClean                bool // else it fails with an abort or a timeout
}

// TestTransferFrameLoss loses chosen frames of segmented and block
// transfers and checks that a transfer either delivers the right data or
// fails cleanly. Block size 4, 100 bytes: four blocks of 28 bytes.
func TestTransferFrameLoss(t *testing.T) {
	pass := drop()
	// Client frames, block download: 0 initiate, 1..4 block 1, 5..8 block 2.
	// Server frames, block upload: 0 initiate response, 1..4 block 1, 5..8 block 2.
	// Segmented download: client 0 initiate, 1.. segments.
	// Segmented upload: server 0 initiate response, 1.. segments.
	cases := []lossCase{
		{name: "segmented download, segment lost", clientTx: drop(2), serverTx: pass, wantClean: true},
		{name: "segmented download, segment lost, retried", clientTx: drop(2), serverTx: pass, retries: 1, wantOK: true},
		{name: "segmented download, confirmation lost", clientTx: pass, serverTx: drop(2), wantClean: true},
		{name: "segmented upload, segment lost", upload: true, clientTx: pass, serverTx: drop(2), wantClean: true},
		{name: "segmented upload, request lost, retried", upload: true, clientTx: drop(2), serverTx: pass, retries: 1, wantOK: true},
		{name: "block download, segment 2 of block 2 lost", block: true, clientTx: drop(6), serverTx: pass, wantOK: true},
		{name: "block download, segment 1 of block 2 lost", block: true, clientTx: drop(5), serverTx: pass, wantOK: true},
		{name: "block download, acknowledgement of block 1 lost", block: true, clientTx: pass, serverTx: drop(1), wantOK: true},
		{name: "block download unsized without CRC, segment 1 of block 2 lost", block: true, clientTx: unsized(drop(5)), serverTx: pass, wantOK: true},
		{name: "block download unsized without CRC, segment 2 of block 2 lost", block: true, clientTx: unsized(drop(6)), serverTx: pass, wantOK: true},
		// Nothing of block 2 arrives: the server cannot tell this from a
		// lost acknowledgement. Repeating that acknowledgement skips the
		// block: the size check aborts, and without size and CRC the
		// transfer times out instead.
		{name: "block download, block 2 lost", block: true, clientTx: drop(5, 6, 7, 8), serverTx: pass, wantClean: true},
		{name: "block download unsized without CRC, block 2 lost", block: true, clientTx: unsized(drop(5, 6, 7, 8)), serverTx: pass, wantClean: true},
		{name: "block download unsized without CRC, acknowledgement of block 1 lost", block: true, clientTx: unsized(pass), serverTx: drop(1), wantClean: true},
		{name: "block upload, segment 2 of block 2 lost", upload: true, block: true, clientTx: pass, serverTx: drop(6), wantOK: true},
		{name: "block upload, segment 1 of block 2 lost", upload: true, block: true, clientTx: pass, serverTx: drop(5), wantOK: true},
		{name: "block upload, acknowledgement of block 1 lost", upload: true, block: true, clientTx: drop(2), serverTx: pass, wantOK: true},
		{name: "block upload unsized without CRC, segment 1 of block 2 lost", upload: true, block: true, clientTx: pass, serverTx: unsized(drop(5)), wantOK: true},
		{name: "block upload unsized without CRC, segment 2 of block 2 lost", upload: true, block: true, clientTx: pass, serverTx: unsized(drop(6)), wantOK: true},
		{name: "block upload, block 2 lost", upload: true, block: true, clientTx: pass, serverTx: drop(5, 6, 7, 8), wantClean: true},
		{name: "block upload unsized without CRC, block 2 lost", upload: true, block: true, clientTx: pass, serverTx: unsized(drop(5, 6, 7, 8)), wantClean: true},
		{name: "block upload unsized without CRC, acknowledgement of block 1 lost", upload: true, block: true, clientTx: drop(2), serverTx: unsized(pass), wantClean: true},
		// The acknowledgement of block 1 is lost and the block's last
		// segment received twice: the repetition is not taken for a
		// segment of block 2, so the receiver repeats the
		// acknowledgement (checked) or waits for the timeout.
		{name: "block download, acknowledgement of block 1 lost, segment 4 received twice", block: true, clientTx: pass, clientTwice: 5, serverTx: drop(1), wantOK: true},
		{name: "block download unsized without CRC, acknowledgement of block 1 lost, segment 4 received twice", block: true, clientTx: unsized(pass), clientTwice: 5, serverTx: drop(1), wantClean: true},
		{name: "block upload, acknowledgement of block 1 lost, segment 4 received twice", upload: true, block: true, clientTx: drop(2), serverTx: pass, serverTwice: 5, wantOK: true},
		{name: "block upload unsized without CRC, acknowledgement of block 1 lost, segment 4 received twice", upload: true, block: true, clientTx: drop(2), serverTx: unsized(pass), serverTwice: 5, wantClean: true},
		// After the last block no block can be skipped: a lost
		// acknowledgement of it is repeated, unchecked or not.
		{name: "block upload unsized without CRC, acknowledgement of the last block lost", upload: true, block: true, clientTx: drop(5), serverTx: unsized(pass), wantOK: true},
		{name: "block download unsized without CRC, acknowledgement of the last block lost", block: true, clientTx: unsized(pass), serverTx: drop(4), wantOK: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, b := testbus.Pair(t)
				d := testDict(t)
				startServer(t, &lossy{Bus: b, edit: tc.serverTx, twice: tc.serverTwice}, d, WithTimeout(100*time.Millisecond), WithBlockSize(4))
				mode := BlockNever
				if tc.block {
					mode = BlockAlways
				}
				// The server times out first: a lost request ends in its
				// abort, which the client retries. Equal timeouts would
				// race the two.
				c := newClient(t, &lossy{Bus: a, edit: tc.clientTx, twice: tc.clientTwice}, WithTimeout(150*time.Millisecond),
					WithBlockSize(4), WithBlockMode(mode), WithRetries(tc.retries))
				want := pattern(100)
				ctx := context.Background()
				var got []byte
				var err error
				if tc.upload {
					if err := d.Set(idxDomain, 0, want); err != nil {
						t.Fatal(err)
					}
					got, err = c.Upload(ctx, idxDomain, 0)
				} else {
					err = c.Download(ctx, idxDomain, 0, want)
					got, _ = d.Get(idxDomain, 0)
				}
				switch {
				case err == nil && !bytes.Equal(got, want):
					t.Fatalf("success with wrong data: %d bytes, want %d", len(got), len(want))
				case err == nil && !tc.wantOK:
					t.Fatalf("success, want a clean failure")
				case err != nil && !cleanError(err):
					t.Fatalf("unclean error %v", err)
				case err != nil && tc.wantOK:
					t.Fatalf("err = %v, want the transfer to recover", err)
				}
				t.Logf("err = %v; client %+v", err, c.Stats())
			})
		})
	}
}
