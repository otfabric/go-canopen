// SPDX-License-Identifier: MIT

package mpdo

import "testing"

func TestWithEventQueue(t *testing.T) {
	for _, c := range []struct{ n, want int }{{0, 1}, {4, 4}} {
		if got := buildOptions([]Option{WithEventQueue(c.n)}).queue; got != c.want {
			t.Errorf("WithEventQueue(%d): %d, want %d", c.n, got, c.want)
		}
	}
}
