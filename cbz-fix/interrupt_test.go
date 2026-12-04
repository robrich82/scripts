package main

import (
	"os"
	"strings"
	"testing"
	"time"
)

// watchSignalsOn runs watchSignals, sending it "interrupt" or "quit" for each
// of sends, and returns the stop/kill/restore calls it made and its notices.
func watchSignalsOn(t *testing.T, sends ...string) (calls, notices string) {
	t.Helper()
	interrupts, quits := make(chan os.Signal), make(chan os.Signal)
	var w strings.Builder
	var got []string
	record := func(name string) func() { return func() { got = append(got, name) } }
	done := make(chan struct{})
	go func() {
		watchSignals(&w, interrupts, quits, record("stop"), record("kill"), record("restore"))
		close(done)
	}()
	for _, s := range sends {
		ch := interrupts
		if s == "quit" {
			ch = quits
		}
		select {
		case ch <- os.Interrupt:
		case <-done:
			t.Fatalf("watchSignals returned before %s", s)
		}
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("watchSignals still running")
	}
	return strings.Join(got, " "), w.String()
}

func TestWatchSignals(t *testing.T) {
	cases := []struct {
		sends     []string
		wantCalls string
		notices   int
	}{
		// kill comes before restore, so the kill is requested before a third
		// Ctrl+C gets the default handling.
		{[]string{"interrupt", "interrupt"}, "stop kill restore", 2},
		// After a quit, the next Ctrl+C or quit gets the default handling too.
		{[]string{"quit"}, "stop kill restore", 0},
		{[]string{"interrupt", "quit"}, "stop kill restore", 2},
	}
	for _, tc := range cases {
		calls, notices := watchSignalsOn(t, tc.sends...)
		if calls != tc.wantCalls {
			t.Errorf("%v: calls %q, want %q", tc.sends, calls, tc.wantCalls)
		}
		if n := strings.Count(notices, "interrupted:"); n != tc.notices {
			t.Errorf("%v: %d notices, want %d: %q", tc.sends, n, tc.notices, notices)
		}
	}
}

// The first stop leaves the kill context running; kill cancels it.
func TestNewInterruptContext(t *testing.T) {
	ctx, stop, kill := newInterruptContext()
	killCtx := killContext(ctx)
	stop()
	if ctx.Err() == nil || killCtx.Err() != nil {
		t.Fatalf("after stop: ctx %v, kill context %v; want ctx cancelled only", ctx.Err(), killCtx.Err())
	}
	kill()
	if killCtx.Err() == nil {
		t.Error("kill left the kill context running")
	}
}
