// SPDX-License-Identifier: MIT

package syncobj

import (
	"context"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/otfabric/go-canopen/internal/callback"
	"github.com/otfabric/go-canopen/internal/testbus"
)

// onConsumer records whether it was called on the consumer's goroutine.
type onConsumer struct{ ch chan bool }

func (o *onConsumer) handle(Event) {
	pcs := make([]uintptr, 64)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(1, pcs)])
	for {
		f, more := frames.Next()
		if strings.HasSuffix(f.Function, "(*Consumer).run") {
			o.ch <- true
			return
		}
		if !more {
			o.ch <- false
			return
		}
	}
}

// A handler of the library's own runs on the consumer's goroutine, one of
// the application's on a goroutine of its own.
func TestLibraryHandlerInline(t *testing.T) {
	app := &onConsumer{ch: make(chan bool, 1)}
	lib := &onConsumer{ch: make(chan bool, 1)}
	appHandler := func(e Event) { app.handle(e) }
	callback.Library(lib.handle)
	for _, c := range []struct {
		h      func(Event)
		o      *onConsumer
		inline bool
	}{{appHandler, app, false}, {lib.handle, lib, true}} {
		a, b := testbus.Pair(t)
		cons, err := NewConsumer(b, WithHandler(c.h))
		if err != nil {
			t.Fatal(err)
		}
		if err := cons.Start(); err != nil {
			t.Fatal(err)
		}
		p, _ := NewProducer(a)
		_ = p.Send(context.Background())
		select {
		case got := <-c.o.ch:
			if got != c.inline {
				t.Errorf("on the consumer's goroutine: %v, want %v", got, c.inline)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no SYNC")
		}
		_ = cons.Close()
	}
}
