//go:build windows

package main

import "testing"

// command starts children without a console, so no Ctrl+C or Ctrl+Break
// reaches them.
func TestCommand_NoConsole(t *testing.T) {
	attr := command(t.Context(), "magick").SysProcAttr
	if attr == nil || attr.CreationFlags&createNoWindow == 0 {
		t.Errorf("SysProcAttr = %+v, want CREATE_NO_WINDOW", attr)
	}
}
