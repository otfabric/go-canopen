// SPDX-License-Identifier: MIT

package pdo

import "testing"

func TestWithEventQueue(t *testing.T) {
	for _, c := range []struct{ n, want int }{{0, 1}, {4, 4}} {
		o := buildOptions([]Option{WithEventQueue(c.n)})
		if got := o.queueSize(); got != c.want {
			t.Errorf("WithEventQueue(%d): %d, want %d", c.n, got, c.want)
		}
	}
}
