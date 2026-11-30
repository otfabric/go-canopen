// SPDX-License-Identifier: MIT

package goid

import "testing"

func TestID(t *testing.T) {
	id := ID()
	if id == 0 {
		t.Fatal("ID() = 0 on the test goroutine")
	}
	if again := ID(); again != id {
		t.Errorf("ID() = %d, then %d: not stable within a goroutine", id, again)
	}
	other := make(chan uint64)
	go func() { other <- ID() }()
	if o := <-other; o == 0 || o == id {
		t.Errorf("ID() of another goroutine = %d, want non-zero and not %d", o, id)
	}
}

// TestActFor: a goroutine acting for another reports the other's
// identifier until Done; unknown identifiers register nothing.
func TestActFor(t *testing.T) {
	owner := ID()
	got := make(chan [3]uint64)
	go func() {
		raw := Raw()
		self := ActFor(owner)
		during := ID()
		Done(self)
		got <- [3]uint64{raw, during, ID()}
	}()
	r := <-got
	if r[1] != owner {
		t.Errorf("ID() while acting = %d, want the owner %d", r[1], owner)
	}
	if r[2] != r[0] || r[2] == owner {
		t.Errorf("ID() after Done = %d, want its own %d", r[2], r[0])
	}
	if ActFor(0) != 0 {
		t.Error("ActFor(0) registered")
	}
	Done(0)
	if ID() != owner {
		t.Error("the owner's identifier changed")
	}
}

func TestParse(t *testing.T) {
	for _, tc := range []struct {
		stack string
		want  uint64
	}{
		{"goroutine 12 [running]:\n", 12},
		{"goroutine 1 [running]:\n", 1},
		{"goroutine 18446744073709551615 [select]:\n", 18446744073709551615},
		{"goroutine 18446744073709551616 [select]:\n", 0}, // does not fit
		{"goroutine 0 [running]:\n", 0},
		{"thread 12 [running]", 0},
		{"goroutine 12", 0},
		{"goroutine x [running]", 0},
		{"goroutine -3 [running]", 0},
		{"goroutine  [running]", 0},
		{"goroutine 123456789012345678901 [running]", 0},
		{"", 0},
	} {
		if got := parse([]byte(tc.stack)); got != tc.want {
			t.Errorf("parse(%q) = %d, want %d", tc.stack, got, tc.want)
		}
	}
}
