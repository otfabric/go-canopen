// SPDX-License-Identifier: MIT

package node

import (
	"testing"
	"time"
)

func TestQueueAndStoreOptions(t *testing.T) {
	c := newConfig([]Option{WithEventQueue(0), WithStoreTimeouts(0, -1)})
	if c.queue != 1 || c.storeTO != DefaultStoreTimeout || c.resetTO != DefaultResetStoreTimeout {
		t.Errorf("queue %d, store %v, reset %v: want 1 and the defaults", c.queue, c.storeTO, c.resetTO)
	}
	c = newConfig([]Option{WithEventQueue(3), WithStoreTimeouts(time.Second, time.Millisecond)})
	if c.queue != 3 || c.storeTO != time.Second || c.resetTO != time.Millisecond {
		t.Errorf("queue %d, store %v, reset %v", c.queue, c.storeTO, c.resetTO)
	}
}
