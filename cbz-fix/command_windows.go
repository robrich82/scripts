//go:build windows

package main

import (
	"context"
	"os/exec"
	"syscall"
)

// command runs name to completion: in its own process group the console's
// Ctrl+C doesn't reach it, and ctx's cancel doesn't kill it (a killed magick
// leaves its spooled input in %TEMP%). Callers check ctx between commands.
func command(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(context.WithoutCancel(ctx), name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP}
	return cmd
}
