// SPDX-License-Identifier: MIT

package od

import (
	"testing"

	"github.com/otfabric/go-canopen/internal/callback"
	"github.com/otfabric/go-canopen/internal/odcode"
)

type libHooks struct{}

func (libHooks) read(_ *Variable, b []byte) ([]byte, error) { return b, nil }
func (libHooks) write(*Variable, []byte) error              { return nil }
func (libHooks) watch(*Variable, []byte)                    {}

// A remote access runs the application's code when a hook of its
// sub-object (or of every sub-object of its index), or for a write a
// watcher, is not marked as the library's.
func TestRunsApp(t *testing.T) {
	d := testDict(t)
	var l libHooks
	callback.Library(l.read)
	callback.Library(l.write)
	callback.Library(l.watch)
	runs := func(write bool) bool { return odcode.Runs(d, 0x2000, 0, write) }
	check := func(what string, read, write bool) {
		t.Helper()
		if runs(false) != read || runs(true) != write {
			t.Errorf("%s: read %v, write %v; want %v, %v", what, runs(false), runs(true), read, write)
		}
	}
	check("no hooks", false, false)
	rm := []func(){d.OnRead(0x2000, 0, l.read), d.OnWrite(0x2000, -1, l.write), d.Watch(l.watch)}
	check("the library's", false, false)
	unwatch := d.Watch(func(*Variable, []byte) {})
	check("an application watcher (on the dictionary's goroutine)", false, false)
	unwatch()
	unwatch() // a second cancel changes nothing
	check("watcher cancelled", false, false)
	rmr := d.OnRead(0x2000, -1, func(_ *Variable, b []byte) ([]byte, error) { return b, nil })
	check("an application read hook of the index", true, false)
	rmr()
	rmw := d.OnWrite(0x2000, 0, func(*Variable, []byte) error { return nil })
	check("an application write hook", false, true)
	rmw()
	for _, f := range rm {
		f()
	}
	check("all removed", false, false)
	if !odcode.Runs(struct{}{}, 0x2000, 0, false) {
		t.Error("no dictionary: assumed not to run the application's code")
	}
}
