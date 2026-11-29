//go:build !windows

package main

import (
	"os/exec"
	"syscall"
)

// ownProcessGroup keeps the terminal's SIGINT from reaching cmd, so only the
// cancelled context stops it.
func ownProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}
