// SPDX-License-Identifier: MIT

package callback

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

func recorded() (*slog.Logger, *bytes.Buffer) {
	var buf bytes.Buffer
	return slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})), &buf
}

// TestDoAndTry: a call that returns is not logged; one that does not is
// stopped, and logged at error level with its name, what it ended with
// and its stack: by Do at once, after Try when Report is called.
func TestDoAndTry(t *testing.T) {
	log, buf := recorded()
	if !Do(log, "state handler", func() {}) {
		t.Error("Do of a call that returns = false")
	}
	if fail := Try("state handler", func() {}); fail != nil {
		t.Errorf("Try of a call that returns = %v", fail)
	}
	var none *Failure
	none.Report(log)
	if buf.Len() != 0 {
		t.Fatalf("logged for calls that returned: %s", buf)
	}

	if Do(log, "state handler", func() { panic("no route") }) {
		t.Error("Do of a call that does not return normally = true")
	}
	entry := buf.String()
	for _, want := range []string{"level=ERROR", `msg="callback did not return normally"`, `callback="state handler"`, `value="no route"`, "stack=", "callback_test.go"} {
		if !strings.Contains(entry, want) {
			t.Errorf("entry lacks %s: %s", want, entry)
		}
	}

	buf.Reset()
	fail := Try("write hook", func() { panic(42) })
	if fail == nil {
		t.Fatal("Try of a call that does not return normally = nil")
	}
	if got := fail.Error(); got != "write hook did not return normally: 42" {
		t.Errorf("Error() = %q", got)
	}
	if buf.Len() != 0 {
		t.Fatalf("Try logged: %s", buf)
	}
	fail.Report(log)
	if entry := buf.String(); !strings.Contains(entry, `callback="write hook"`) || !strings.Contains(entry, "value=42") {
		t.Errorf("Report: %s", entry)
	}
}
