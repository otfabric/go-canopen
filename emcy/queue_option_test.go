// SPDX-License-Identifier: MIT

package emcy

import "testing"

func TestWithEventQueue(t *testing.T) {
	for _, c := range []struct{ n, want int }{{0, 1}, {-3, 1}, {5, 5}} {
		cfg := newConfig([]Option{WithEventQueue(c.n)})
		if got := cfg.queueSize(); got != c.want {
			t.Errorf("WithEventQueue(%d): %d, want %d", c.n, got, c.want)
		}
	}
	if got := newConfig(nil); got.queueSize() != DefaultEventQueue {
		t.Errorf("default queue %d", got.queueSize())
	}
}
