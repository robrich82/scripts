//go:build unix

package main

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// isolate starts cmd in its own process group, so the terminal's SIGINT
// doesn't reach it. Cancelling cmd sends the group SIGTERM.
func isolate(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
}

// quitSignals would end mkv-tvshow by default without reaching its isolated
// children, so it catches them and kills the children itself.
var quitSignals = []os.Signal{syscall.SIGTERM, syscall.SIGHUP}

// pipeSignals is SIGPIPE, which ends mkv-tvshow on a write to a broken stdout or
// stderr unless caught. Caught (not ignored, which the children would inherit), the
// write fails instead.
var pipeSignals = []os.Signal{syscall.SIGPIPE}
