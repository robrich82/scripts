//go:build windows

package main

import (
	"os/exec"
	"syscall"
)

// createNoWindow is CREATE_NO_WINDOW, which syscall doesn't define.
const createNoWindow = 0x08000000

// isolate starts cmd without a console, so neither Ctrl+C nor Ctrl+Break at
// the console reaches it (its stdio are pipes). Cancelling cmd kills it.
func isolate(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNoWindow}
}
