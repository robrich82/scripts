//go:build windows

package main

import (
	"os/exec"
	"syscall"
)

// ownProcessGroup keeps the console's Ctrl+C from reaching cmd, so only the
// cancelled context stops it.
func ownProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP}
}
