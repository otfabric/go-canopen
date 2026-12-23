// SPDX-License-Identifier: MIT

package callback

import (
	"context"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// heldValue is a panic value whose text needs the application: String
// blocks until it is closed.
type heldValue chan struct{}

func (v heldValue) String() string { <-v; return "held" }

// goexitValue ends the goroutine that formats it.
type goexitValue struct{}

func (goexitValue) String() string { runtime.Goexit(); return "" }

// TestPanicValueFormattedInCall (C1, C2): the value of a panic is
// formatted on the goroutine of the call, within the caller's bound; the
// caller and Report never run its String.
func TestPanicValueFormattedInCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hold := make(heldValue)
		log, buf := recorded()
		fail, r := CallCtx(context.Background(), time.Second, "cb", Func(func() { panic(hold) }), nil)
		reported := make(chan struct{})
		go func() { fail.Report(log); close(reported) }()
		synctest.Wait()
		select {
		case <-reported:
		default:
			t.Error("Report waits for the String of the panic's value")
		}
		if r != Abandoned {
			t.Errorf("result %v, want Abandoned: the value's String has not returned", r)
		}
		close(hold)
		<-reported
		if fail := Try("cb", func() { panic(hold) }); fail == nil || !strings.Contains(fail.Error(), "held") {
			t.Errorf("failure %v, want the value's text", fail)
		}
		_ = buf
	})
}

// TestPanicValueEndsGoroutine: a String that calls runtime.Goexit does not
// keep the caller waiting, and the goroutine that reports is not ended.
func TestPanicValueEndsGoroutine(t *testing.T) {
	log, buf := recorded()
	done := make(chan bool)
	go func() {
		ended := true
		defer func() { done <- ended }()
		fail := Try("cb", func() { panic(goexitValue{}) })
		fail.Report(log)
		ended = false
	}()
	select {
	case ended := <-done:
		if ended {
			t.Error("the goroutine that reports the failure ended")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the caller still waits")
	}
	if !strings.Contains(buf.String(), msgFailed) {
		t.Errorf("not logged: %q", buf.String())
	}
}
