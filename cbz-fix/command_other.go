//go:build !unix && !windows

package main

import (
	"os"
	"os/exec"
)

// isolate does nothing where there are no process groups.
func isolate(*exec.Cmd) {}

// quitSignals is empty: without isolate, children get the same signals.
var quitSignals []os.Signal

// pipeSignals is empty: there is no SIGPIPE to catch.
var pipeSignals []os.Signal
