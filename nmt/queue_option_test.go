// SPDX-License-Identifier: MIT

package nmt

import (
	"testing"
	"time"
)

func TestQueueAndTimeoutOptions(t *testing.T) {
	c := newConfig([]Option{WithEventQueue(0), WithHandlerTimeout(-time.Second)})
	if c.queueSize() != 1 || c.timeout() != DefaultHandlerTimeout {
		t.Errorf("queue %d, timeout %v: want 1 and the default", c.queueSize(), c.timeout())
	}
	c = newConfig([]Option{WithEventQueue(7), WithHandlerTimeout(time.Second)})
	if c.queueSize() != 7 || c.timeout() != time.Second {
		t.Errorf("queue %d, timeout %v: want 7 and 1s", c.queueSize(), c.timeout())
	}
}
