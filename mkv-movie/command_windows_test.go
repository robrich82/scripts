//go:build windows

package main

import (
	"os"
	"slices"
	"syscall"
	"testing"
	"unsafe"
)

// isolated reports whether this process has a console to itself.
func isolated() bool {
	var pids [2]uint32
	n, _, _ := syscall.NewLazyDLL("kernel32.dll").NewProc("GetConsoleProcessList").Call(uintptr(unsafe.Pointer(&pids[0])), uintptr(len(pids)))
	return n == 1
}

// command starts children in a hidden console of their own, so no Ctrl+C or
// Ctrl+Break at ours reaches them.
func TestCommand_NoConsole(t *testing.T) {
	attr := command(t.Context(), "mkvextract").SysProcAttr
	if attr == nil || attr.CreationFlags&createNoWindow == 0 {
		t.Errorf("SysProcAttr = %+v, want CREATE_NO_WINDOW", attr)
	}
}

// A closed console, logoff or shutdown arrives as SIGTERM, which must be caught
// so mkv-movie kills mkvextract before it ends.
func TestQuitSignals_SIGTERM(t *testing.T) {
	if !slices.Contains(quitSignals, os.Signal(syscall.SIGTERM)) {
		t.Errorf("quitSignals = %v, want SIGTERM", quitSignals)
	}
}
