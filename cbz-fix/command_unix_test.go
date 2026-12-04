//go:build unix

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func init() {
	// hup and ignored-hup send themselves SIGHUP after interruptContext, the
	// latter having ignored it first as nohup does, and say whether ctx ended.
	helperModes["hup"] = func() { hangUp(false) }
	helperModes["ignored-hup"] = func() { hangUp(true) }
}

func hangUp(ignore bool) {
	if ignore {
		signal.Ignore(syscall.SIGHUP)
	}
	ctx := interruptContext()
	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
		fmt.Println("kill:", err)
		return
	}
	select {
	case <-ctx.Done():
		fmt.Println("stopped")
	case <-time.After(500 * time.Millisecond):
		fmt.Println("kept running")
	}
}

// A hangup stops cbz-fix, unless it was started ignoring hangups (nohup).
func TestInterruptContext_HangUp(t *testing.T) {
	for mode, want := range map[string]string{"hup": "stopped", "ignored-hup": "kept running"} {
		cmd := exec.CommandContext(t.Context(), os.Args[0])
		cmd.Env = append(os.Environ(), helperEnv+"="+mode)
		out, err := cmd.Output()
		if got := strings.TrimSpace(string(out)); err != nil || got != want {
			t.Errorf("%s: said %q (%v), want %q", mode, got, err, want)
		}
	}
}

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
	wantKilled(t, result)
	for deadline := time.Now().Add(5 * time.Second); running(pid); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatal("grandchild survived the kill")
		}
	}
}

// The kill is SIGTERM, which ImageMagick catches to remove its temp files.
func TestCommand_KillIsSIGTERM(t *testing.T) {
	ctx, stop, kill := newInterruptContext()
	out, result := startHelper(ctx, t, kill, "term")
	if line := readLine(t, out); line != "ready" {
		t.Fatalf("helper said %q", line)
	}

	stop()
	kill()
	if line := readLine(t, out); line != "term" {
		t.Errorf("helper said %q, want term", line)
	}
	wantKilled(t, result)
}

// Cancelling a child that has already exited is not an error.
func TestCommand_CancelAfterExit(t *testing.T) {
	cmd := command(t.Context(), os.Args[0], "-test.run=^$")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Cancel(); !errors.Is(err, os.ErrProcessDone) {
		t.Errorf("Cancel = %v, want os.ErrProcessDone", err)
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
