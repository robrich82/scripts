//go:build unix

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// command starts children in their own process group, so the terminal's
// SIGINT doesn't reach them.
func TestCommand_OwnProcessGroup(t *testing.T) {
	cmd := command(t.Context(), "magick")
	if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setpgid {
		t.Errorf("SysProcAttr = %+v, want Setpgid", cmd.SysProcAttr)
	}
}

// The kill reaches the child's whole process group, not just the child.
func TestCommand_KillReachesProcessGroup(t *testing.T) {
	ctx, stop, kill := newInterruptContext()
	out, result := startHelper(ctx, t, kill, "group")
	pidLine := readLine(t, out)
	pid, err := strconv.Atoi(pidLine)
	if err != nil {
		t.Fatalf("helper said %q", pidLine)
	}
	if line := readLine(t, out); line != "ready" {
		t.Fatalf("helper said %q", line)
	}

	stop()
	kill()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("commandErr = %v, want context.Canceled", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("child still running after the kill")
	}
	for deadline := time.Now().Add(5 * time.Second); running(pid); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatal("grandchild survived the kill")
		}
	}
}

// running reports whether pid exists and isn't a zombie waiting to be reaped.
func running(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return false
	}
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return true // no /proc: trust kill
	}
	return !strings.Contains(string(stat), ") Z ")
}
