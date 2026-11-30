//go:build windows

package main

import (
	"os"
	"os/exec"
	"syscall"
)

// createNoWindow is CREATE_NO_WINDOW, which syscall doesn't define.
const createNoWindow = 0x08000000

// isolate gives cmd a hidden console of its own, so Ctrl+C and Ctrl+Break at
// ours don't reach it. Cancelling cmd kills it, which can leave magick's
// spooled input in %TEMP%.
func isolate(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNoWindow}
}

// quitSignals end cbz-fix without reaching its isolated children: Go reports
// a closed console, logoff or shutdown as SIGTERM.
var quitSignals = []os.Signal{syscall.SIGTERM}
