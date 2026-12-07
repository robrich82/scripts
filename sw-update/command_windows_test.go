//go:build windows

package main

import (
	"os"
	"slices"
	"syscall"
	"testing"
)

// command starts children in a hidden console of their own, so no Ctrl+C or
// Ctrl+Break at ours reaches them.
func TestCommand_NoConsole(t *testing.T) {
	attr := command(t.Context(), "tool").SysProcAttr
	if attr == nil || attr.CreationFlags&createNoWindow == 0 {
		t.Errorf("SysProcAttr = %+v, want CREATE_NO_WINDOW", attr)
	}
}

// A closed console, logoff or shutdown arrives as SIGTERM, which must be caught
// so sw-update kills a version detector before it ends.
func TestQuitSignals_SIGTERM(t *testing.T) {
	if !slices.Contains(quitSignals, os.Signal(syscall.SIGTERM)) {
		t.Errorf("quitSignals = %v, want SIGTERM", quitSignals)
	}
}
