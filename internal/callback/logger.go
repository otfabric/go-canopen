// SPDX-License-Identifier: MIT

package callback

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"
)

// LogQueue is how many log records wait at most for the application's
// log handler; a record that finds the queue full is dropped and counted.
const LogQueue = 1024

// msgDropped is the message of the record that reports, once the handler
// takes records again, how many were dropped.
const msgDropped = "log records dropped"

// Logger returns l with its handler isolated: the library's goroutines
// (the ones receiving frames, timers, supervision) never call the
// application's slog.Handler. A record is copied into a bounded queue
// (LogQueue) and handed to the handler on a goroutine of its own, which
// runs while records wait and ends when none does; a record that does
// not fit is dropped, counted (LogDropped) and reported by a record of
// its own once the handler takes records again. Enabled answers from the
// levels the handler reported on that goroutine, so it does not call the
// handler either; WithAttrs and WithGroup are applied there too. A
// handler that panics or calls runtime.Goexit loses its record and the
// delivery goes on. A nil l stays nil, and so does a logger with
// [slog.DiscardHandler], the library's default.
//
// The values of a record are the library's own (numbers, strings,
// identifiers) except errors an application callback returned: those are
// formatted on the logging goroutine.
func Logger(l *slog.Logger) *slog.Logger {
	if l == nil {
		return nil
	}
	h := l.Handler()
	if _, ok := h.(*guard); ok || h == slog.DiscardHandler {
		return l
	}
	s := &sink{h: h, buf: make([]logItem, LogQueue)}
	for i := range s.levels {
		s.levels[i].Store(true) // until the logging goroutine asked the handler
	}
	g := &guard{s: s}
	s.push(logItem{refresh: true})
	return slog.New(g)
}

// LogDropped returns how many records of a logger returned by [Logger]
// (or derived from one) were dropped; 0 for any other logger.
func LogDropped(l *slog.Logger) uint64 {
	if l == nil {
		return 0
	}
	if g, ok := l.Handler().(*guard); ok {
		return g.s.dropped.Load()
	}
	return 0
}

// busy counts the sinks whose goroutine runs, for SettleLogs.
var busy atomic.Int64

// SettleLogs waits until every record queued so far was handed to its
// handler (or dropped), at most d, and reports whether it got there. For
// tests that read what a handler wrote.
func SettleLogs(d time.Duration) bool {
	end := time.Now().Add(d)
	for busy.Load() > 0 {
		if time.Now().After(end) {
			return false
		}
		time.Sleep(time.Millisecond)
	}
	return true
}

// logItem is a queued record and the guard (attributes and groups) it
// was logged through; refresh asks the goroutine to read the levels.
type logItem struct {
	g       *guard
	r       slog.Record
	refresh bool
}

// sink is the queue of one application handler.
type sink struct {
	h       slog.Handler
	levels  [4]atomic.Bool // Debug, Info, Warn, Error enabled
	dropped atomic.Uint64

	mu      sync.Mutex
	buf     []logItem
	head, n int
	lost    uint64 // dropped since a record was last handled
	running bool
}

func levelIndex(l slog.Level) int {
	switch {
	case l < slog.LevelInfo:
		return 0
	case l < slog.LevelWarn:
		return 1
	case l < slog.LevelError:
		return 2
	default:
		return 3
	}
}

func (s *sink) push(it logItem) {
	s.mu.Lock()
	if s.n == len(s.buf) {
		s.lost++
		s.mu.Unlock()
		s.dropped.Add(1)
		return
	}
	s.buf[(s.head+s.n)%len(s.buf)] = it
	s.n++
	start := !s.running
	if start {
		s.running = true
		busy.Add(1)
	}
	s.mu.Unlock()
	if start {
		go s.work()
	}
}

func (s *sink) next() (it logItem, lost uint64, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.n == 0 {
		s.running = false
		busy.Add(-1)
		return it, 0, false
	}
	it = s.buf[s.head]
	s.buf[s.head] = logItem{}
	s.head = (s.head + 1) % len(s.buf)
	s.n--
	lost, s.lost = s.lost, 0
	return it, lost, true
}

// work hands the queued records to the handler; it ends when none is
// left, after reading the handler's levels again.
func (s *sink) work() {
	for {
		it, lost, ok := s.next()
		if !ok {
			return
		}
		if lost > 0 {
			r := slog.NewRecord(time.Now(), slog.LevelWarn, msgDropped, 0)
			r.AddAttrs(slog.Uint64("dropped", lost))
			s.call(func() {
				if s.h.Enabled(context.Background(), slog.LevelWarn) {
					_ = s.h.Handle(context.Background(), r)
				}
			})
		}
		if it.refresh {
			s.call(s.refresh)
			continue
		}
		s.call(func() {
			h := it.g.handler()
			if h.Enabled(context.Background(), it.r.Level) {
				_ = h.Handle(context.Background(), it.r)
			}
		})
		if s.idle() {
			s.call(s.refresh)
		}
	}
}

func (s *sink) idle() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.n == 0
}

// refresh reads the handler's levels.
func (s *sink) refresh() {
	for i, l := range [...]slog.Level{slog.LevelDebug, slog.LevelInfo, slog.LevelWarn, slog.LevelError} {
		s.levels[i].Store(s.h.Enabled(context.Background(), l))
	}
}

// call runs f, a call of the application's handler, on the logging
// goroutine. A panic is stopped; a runtime.Goexit ends this goroutine, so
// another takes over the queue.
func (s *sink) call(f func()) {
	returned := false
	defer func() {
		if returned {
			return
		}
		if recover() == nil {
			go s.work() // runtime.Goexit: this goroutine ends
		}
		s.dropped.Add(1) // the record is lost
	}()
	f()
	returned = true
}

// guard is the slog.Handler of a logger returned by Logger: it queues
// records for the sink and keeps the attributes and groups to apply on
// the logging goroutine.
type guard struct {
	s      *sink
	parent *guard
	attrs  []slog.Attr
	group  string

	derived atomic.Pointer[slog.Handler] // set on the logging goroutine
}

// Enabled answers from the levels the handler last reported.
func (g *guard) Enabled(_ context.Context, level slog.Level) bool {
	return g.s.levels[levelIndex(level)].Load()
}

// Handle queues a copy of r and returns at once.
func (g *guard) Handle(_ context.Context, r slog.Record) error {
	g.s.push(logItem{g: g, r: r.Clone()})
	return nil
}

func (g *guard) WithAttrs(attrs []slog.Attr) slog.Handler {
	if len(attrs) == 0 {
		return g
	}
	return &guard{s: g.s, parent: g, attrs: append([]slog.Attr(nil), attrs...)}
}

func (g *guard) WithGroup(name string) slog.Handler {
	if name == "" {
		return g
	}
	return &guard{s: g.s, parent: g, group: name}
}

// handler returns the application's handler with g's attributes and
// groups; called on the logging goroutine only.
func (g *guard) handler() slog.Handler {
	if g.parent == nil {
		return g.s.h
	}
	if h := g.derived.Load(); h != nil {
		return *h
	}
	h := g.parent.handler()
	if g.group != "" {
		h = h.WithGroup(g.group)
	} else {
		h = h.WithAttrs(g.attrs)
	}
	g.derived.Store(&h)
	return h
}
