// SPDX-License-Identifier: MIT

// Package goid returns the identifier of the calling goroutine.
//
// A service runs application code (a handler, a dictionary hook) and
// waits for it, and waits for its own goroutine in Close. A Close called
// from such a handler would wait for itself; with the identifier Close
// can tell that it runs on behalf of the goroutine it would wait for.
//
// Package callback runs the application's code on a goroutine of its own
// while the caller waits ([ActFor]): that goroutine reports the
// identifier of the goroutine that waits for it, so that every check made
// with [ID] sees the call as made on the service's goroutine.
package goid

import (
	"bytes"
	"math"
	"runtime"
	"sync"
)

// acting maps the raw identifier of a goroutine that runs a call on
// behalf of another to the identifier of that other goroutine.
var acting struct {
	sync.Mutex
	m map[uint64]uint64
}

// ID returns the identifier of the calling goroutine, 0 if the runtime
// does not report it. A goroutine that runs a call on behalf of another
// ([ActFor]) returns the identifier of that other goroutine.
func ID() uint64 {
	id := Raw() // 0 is never registered by ActFor
	acting.Lock()
	if owner, ok := acting.m[id]; ok {
		id = owner
	}
	acting.Unlock()
	return id
}

// Raw returns the identifier the runtime gives the calling goroutine,
// 0 if it does not report one.
func Raw() uint64 {
	buf := bufs.Get().(*[64]byte)
	id := parse(buf[:runtime.Stack(buf[:], false)])
	bufs.Put(buf)
	return id
}

// bufs are the buffers Raw reads the stack's first line into: kept, so
// that a call allocates nothing.
var bufs = sync.Pool{New: func() any { return new([64]byte) }}

// ActFor makes [ID] on the calling goroutine return owner until [Done] is
// called with the identifier ActFor returns (the caller's raw
// identifier; 0 when either is unknown, which registers nothing).
func ActFor(owner uint64) uint64 {
	self := Raw()
	if self == 0 || owner == 0 {
		return 0
	}
	acting.Lock()
	if acting.m == nil {
		acting.m = map[uint64]uint64{}
	}
	acting.m[self] = owner
	acting.Unlock()
	return self
}

// Done ends what [ActFor] registered for self.
func Done(self uint64) {
	if self == 0 {
		return
	}
	acting.Lock()
	delete(acting.m, self)
	acting.Unlock()
}

// parse reads the identifier from the first line of a goroutine's stack:
// "goroutine 12 [running]:".
func parse(stack []byte) uint64 {
	rest, ok := bytes.CutPrefix(stack, []byte("goroutine "))
	if !ok {
		return 0
	}
	n := bytes.IndexByte(rest, ' ')
	if n <= 0 || n > 20 {
		return 0
	}
	var id uint64
	for _, c := range rest[:n] {
		if c < '0' || c > '9' {
			return 0
		}
		d := uint64(c - '0')
		if id > (math.MaxUint64-d)/10 {
			return 0 // does not fit
		}
		id = id*10 + d
	}
	return id
}
