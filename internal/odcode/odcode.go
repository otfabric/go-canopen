// SPDX-License-Identifier: MIT

// Package odcode tells a service whether a remote access of a dictionary
// runs the application's code: a hook of the sub-object, or for a write
// a watcher, that callback.Library did not mark. Package od provides the
// answer (Set); a service runs an access that runs none on its own
// goroutine, without the hand-off of callback.
package odcode

// runs is set by package od.
var runs func(d any, index uint16, sub uint8, write bool) bool

// Set installs the answer of package od.
func Set(f func(d any, index uint16, sub uint8, write bool) bool) { runs = f }

// Runs reports whether a remote access (a write when write is set) of
// the sub-object of d runs the application's code; true for a d that is
// no dictionary of package od.
func Runs(d any, index uint16, sub uint8, write bool) bool {
	return runs == nil || runs(d, index, sub, write)
}
