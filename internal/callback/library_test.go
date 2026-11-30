// SPDX-License-Identifier: MIT

package callback

import (
	"log/slog"
	"runtime"
	"strings"
	"testing"

	"github.com/otfabric/go-canopen/internal/odcode"
)

type marked struct{}

func (marked) f() {}
func (marked) g() {}
func unmarked()   {}
func viaLib()     {}

func TestLibrary(t *testing.T) {
	var a, b marked
	Library(a.f)
	if !IsLibrary(a.f) || !IsLibrary(b.f) {
		t.Error("method value of a marked method not marked")
	}
	if IsLibrary(a.g) || IsLibrary(unmarked) || IsLibrary(func() {}) || IsLibrary(nil) {
		t.Error("unmarked function marked")
	}
}

func TestAccess(t *testing.T) {
	defer odcode.Set(nil)
	app := true
	odcode.Set(func(any, uint16, uint8, bool) bool { return app })
	for _, app = range []bool{true, false} {
		var onCaller bool
		if !Access(nil, nil, 0x2000, 0, true, func() { onCaller = !inRun() }) {
			t.Errorf("app %v: access failed", app)
		}
		if onCaller == app {
			t.Errorf("app %v: on the caller's goroutine %v", app, onCaller)
		}
		if Access(slog.New(slog.DiscardHandler), nil, 0x2000, 0, true, func() { panic("hook") }) {
			t.Errorf("app %v: a panic returned normally", app)
		}
	}
	if f := Lib(viaLib); !IsLibrary(f) {
		t.Error("Lib did not mark")
	}
}

// inRun reports whether it is called on the goroutine of a guarded call.
func inRun() bool {
	pcs := make([]uintptr, 32)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(1, pcs)])
	for {
		f, more := frames.Next()
		if strings.HasSuffix(f.Function, "callback.run") {
			return true
		}
		if !more {
			return false
		}
	}
}
