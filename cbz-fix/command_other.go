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
