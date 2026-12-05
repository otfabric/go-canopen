// SPDX-License-Identifier: MIT

package usdo

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-canopen/od"
)

// TestServerHookBlocksOneSession (C1): a dictionary hook blocks in client
// 1's session; client 2's upload of another object is answered.
func TestServerHookBlocksOneSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := fdPorts(t, 3)
		_, d := startServer(t, p[0], 5)
		c1 := startClient(t, p[1], 1, WithTimeout(time.Hour))
		c2 := startClient(t, p[2], 2, WithTimeout(300*time.Millisecond))
		var arm atomic.Bool
		entered, release := make(chan struct{}), make(chan struct{})
		d.OnRead(idxU8, 0, func(_ *od.Variable, stored []byte) ([]byte, error) {
			if arm.CompareAndSwap(true, false) {
				close(entered)
				<-release
			}
			return stored, nil
		})
		arm.Store(true)
		go func() { _, _ = c1.Upload(context.Background(), 5, idxU8, 0) }()
		<-entered
		_, err := c2.Upload(context.Background(), 5, idxU32, 0)
		if err != nil {
			t.Errorf("client 2's upload of another object while client 1's read hook blocks: %v", err)
		}
		close(release)
		synctest.Wait()
	})
}
