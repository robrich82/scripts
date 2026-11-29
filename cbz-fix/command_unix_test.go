//go:build unix

package main

import "testing"

// command starts children in their own process group, so the terminal's
// SIGINT doesn't reach them, and cancels them by signalling that group.
func TestCommand_OwnProcessGroup(t *testing.T) {
	cmd := command(t.Context(), "magick")
	if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setpgid {
		t.Errorf("SysProcAttr = %+v, want Setpgid", cmd.SysProcAttr)
	}
	if cmd.Cancel == nil {
		t.Error("Cancel unset: a cancel would kill only the group leader")
	}
}
