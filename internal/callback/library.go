// SPDX-License-Identifier: MIT

package callback

import (
	"log/slog"
	"reflect"
	"sync"

	"github.com/otfabric/go-canopen/internal/odcode"
)

// library holds the code pointers of the functions Library marked.
var library sync.Map

// Library marks f, a function or method value of the library itself, as
// one a service may call on its own goroutine, without the goroutine of
// its own the application's code runs on: f calls the application's code
// only through calls guarded where they are made. It is for the handlers
// one service of a node installs in another on a cyclic path (the node's
// SYNC handler), where the hand-off would delay what the next frame
// depends on. A function's identity is its code: every method value of
// one method is marked.
func Library(f any) { library.Store(code(f), struct{}{}) }

// IsLibrary reports whether Library marked f; false for nil.
func IsLibrary(f any) bool {
	if f == nil {
		return false
	}
	_, ok := library.Load(code(f))
	return ok
}

// code is the code pointer of the function f.
func code(f any) uintptr { return reflect.ValueOf(f).Pointer() }

// Access runs f, a remote access of the sub-object of the dictionary d
// (a write when write is set), and reports whether it returned normally:
// on the calling goroutine when the access calls no code of the
// application (odcode.Runs), else as Do does.
func Access(log *slog.Logger, d any, index uint16, sub uint8, write bool, f func()) bool {
	if !odcode.Runs(d, index, sub, write) {
		fail := Inline("dictionary hook", f)
		fail.Report(log)
		return fail == nil
	}
	return Do(log, "dictionary hook", f)
}

// Lib marks f as Library does and returns it.
func Lib[F any](f F) F {
	Library(f)
	return f
}
