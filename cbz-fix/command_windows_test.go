//go:build windows

package main

import "testing"

// command starts children in a hidden console of their own, so no Ctrl+C or
// Ctrl+Break at ours reaches them.
func TestCommand_NoConsole(t *testing.T) {
	attr := command(t.Context(), "magick").SysProcAttr
	if attr == nil || attr.CreationFlags&createNoWindow == 0 {
		t.Errorf("SysProcAttr = %+v, want CREATE_NO_WINDOW", attr)
	}
}
