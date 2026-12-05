// SPDX-License-Identifier: MIT

package timestamp

import "testing"

func TestWithEventQueue(t *testing.T) {
	if c := newConfig([]Option{WithEventQueue(0)}); c.queue != 1 {
		t.Errorf("WithEventQueue(0): %d, want 1", c.queue)
	}
	if c := newConfig([]Option{WithEventQueue(9)}); c.queue != 9 {
		t.Errorf("WithEventQueue(9): %d", c.queue)
	}
}
