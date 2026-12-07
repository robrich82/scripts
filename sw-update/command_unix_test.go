//go:build unix

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func init() {
	// group starts a sleeping grandchild in its process group and prints the
	// grandchild's pid, then sleeps.
	helperModes["group"] = func() {
		gc := exec.CommandContext(context.Background(), os.Args[0])
		gc.Env = append(os.Environ(), helperEnv+"=sleep")
		if err := gc.Start(); err != nil {
			fmt.Fprintln(os.Stderr, "start grandchild:", err)
			os.Exit(1)
		}
		ready()
		fmt.Println(gc.Process.Pid)
		time.Sleep(time.Minute)
	}
	// term says "term" when it gets SIGTERM, then exits.
	helperModes["term"] = func() {
		terms := make(chan os.Signal, 1)
		signal.Notify(terms, syscall.SIGTERM)
		ready()
		select {
		case <-terms:
			fmt.Println("term")
		case <-time.After(time.Minute):
		}
	}

	// ignore-term ignores SIGTERM, says ready and sleeps.
	helperModes["ignore-term"] = func() {
		signal.Ignore(syscall.SIGTERM)
		ready()
		time.Sleep(time.Minute)
	}
	// launcher-hang starts a sleeping grandchild that shares its stdout,
	// writes its pid to the file pidEnv names, and exits.
	helperModes["launcher-hang"] = func() { launchHanging(false) }
	// launcher-escape is launcher-hang with the grandchild in its own
	// session, out of reach of a kill sent to the group.
	helperModes["launcher-escape"] = func() { launchHanging(true) }

	// The modes below run interruptContext and signal themselves.
	helperModes["int3"] = func() {
		ctx := interruptContext()
		raise(syscall.SIGINT)
		waitFor(ctx, "stopped")
		raise(syscall.SIGINT)
		waitFor(killContext(ctx), "killed")
		interruptUntilDead()
	}
	helperModes["hup"] = func() { quitTwice(syscall.SIGHUP) } // a closed terminal
	helperModes["sigterm"] = func() { quitTwice(syscall.SIGTERM) }
	// The broken-pipe modes run with stdout and stderr on a broken pipe.
	// Before a stop, a write ends the process by SIGPIPE as usual.
	helperModes["broken-pipe-idle"] = func() {
		interruptContext()
		// The ready file shows the death below isn't TestMain's write about an
		// unknown mode, which a broken pipe ends the same way.
		if err := os.WriteFile(os.Getenv(readyEnv), nil, 0o600); err != nil {
			failHelper("write ready file:", err)
		}
		fmt.Println("x")
		failHelper("survived a write to a broken pipe")
	}
	// After Ctrl+C, the notice's and the summary's writes fail instead.
	helperModes["broken-pipe"] = func() {
		ctx := interruptContext()
		raise(syscall.SIGINT)
		waitFor(ctx, "stopped")
		time.Sleep(100 * time.Millisecond) // the notice's write
		fmt.Println("summary")
	}
	// nohup: an ignored hangup doesn't stop sw-update.
	helperModes["ignored-hup"] = func() {
		signal.Ignore(syscall.SIGHUP)
		ctx := interruptContext()
		raise(syscall.SIGHUP)
		sayStopped(ctx)
	}
	// A background job in a script: with SIGINT ignored, no other signal
	// becomes an interrupt, since notify doesn't Notify an empty list (which
	// would relay every signal).
	helperModes["ignored-int"] = func() {
		signal.Ignore(syscall.SIGINT)
		ctx := interruptContext()
		raise(syscall.SIGWINCH)
		sayStopped(ctx)
	}
}

// diagEnv names a file a helper reports its failure to instead of stderr, for
// a child whose stderr is a broken pipe.
const diagEnv = "SWUPDATE_TEST_DIAG"

// launchHanging is the launcher-hang and launcher-escape modes.
func launchHanging(escape bool) {
	gc := exec.CommandContext(context.Background(), os.Args[0])
	gc.Env = append(os.Environ(), helperEnv+"=sleep", readyEnv+"=")
	gc.Stdout = os.Stdout
	if escape {
		gc.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	}
	if err := gc.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "start grandchild:", err)
		os.Exit(2)
	}
	if err := os.WriteFile(os.Getenv(pidEnv), []byte(strconv.Itoa(gc.Process.Pid)), 0o600); err != nil {
		fmt.Fprintln(os.Stderr, "write pid file:", err)
		os.Exit(2)
	}
}

// failHelper reports a helper's failure and exits 1.
func failHelper(msg ...any) {
	w := os.Stderr
	if path := os.Getenv(diagEnv); path != "" {
		if f, err := os.Create(path); err == nil {
			w = f
		}
	}
	fmt.Fprintln(w, msg...)
	os.Exit(1)
}

func raise(sig syscall.Signal) {
	if err := syscall.Kill(os.Getpid(), sig); err != nil {
		failHelper("kill:", err)
	}
}

// waitFor prints done once ctx is cancelled, or exits if it takes too long.
func waitFor(ctx context.Context, done string) {
	select {
	case <-ctx.Done():
		fmt.Println(done)
	case <-time.After(5 * time.Second):
		failHelper("timed out before:", done)
	}
}

// quitTwice sends sig, then repeats it once the kill is requested (a closed
// terminal sends SIGHUP twice), and checks the repeats are absorbed and Ctrl+C
// then quits. Repeating checks that restore, which runs just after the kill,
// leaves the quit signals caught.
func quitTwice(sig syscall.Signal) {
	ctx := interruptContext()
	raise(sig)
	waitFor(killContext(ctx), "stopped and killed")
	for range 5 {
		raise(sig)
		time.Sleep(50 * time.Millisecond)
	}
	fmt.Println("absorbed")
	interruptUntilDead()
}

// interruptUntilDead sends Ctrl+C until one gets the default handling.
func interruptUntilDead() {
	for range 100 {
		raise(syscall.SIGINT)
		time.Sleep(50 * time.Millisecond)
	}
	fmt.Println("survived Ctrl+C")
}

// sayStopped says whether ctx is cancelled after a short wait.
func sayStopped(ctx context.Context) {
	select {
	case <-ctx.Done():
		fmt.Println("stopped")
	case <-time.After(500 * time.Millisecond):
		fmt.Println("kept running")
	}
}

// The signal sequences interruptContext handles, run in a child that signals
// itself: three Ctrl+Cs (the third quits), a quit (a second is absorbed, and
// Ctrl+C then quits), and signals the process started out ignoring.
func TestInterruptContext(t *testing.T) {
	cases := []struct {
		mode, want string
		diesBy     syscall.Signal // 0: exits normally
		needs      []syscall.Signal
	}{
		{"int3", "stopped\nkilled", syscall.SIGINT, []syscall.Signal{syscall.SIGINT}},
		{"hup", "stopped and killed\nabsorbed", syscall.SIGINT, []syscall.Signal{syscall.SIGHUP, syscall.SIGINT}},
		{"sigterm", "stopped and killed\nabsorbed", syscall.SIGINT, []syscall.Signal{syscall.SIGINT}},
		{"ignored-hup", "kept running", 0, nil},
		{"ignored-int", "kept running", 0, nil},
	}
	for _, tc := range cases {
		t.Run(tc.mode, func(t *testing.T) {
			for _, sig := range tc.needs {
				if signal.Ignored(sig) {
					t.Skipf("%v is ignored here (nohup, or a background job?), so the child inherits that", sig)
				}
			}
			cmd := exec.CommandContext(t.Context(), os.Args[0])
			cmd.Env = append(os.Environ(), helperEnv+"="+tc.mode)
			out, err := cmd.Output()
			if cmd.ProcessState == nil {
				t.Fatalf("start: %v", err)
			}
			var stderr []byte
			if ee, ok := errors.AsType[*exec.ExitError](err); ok {
				stderr = ee.Stderr
			}
			if got := strings.TrimSpace(string(out)); got != tc.want {
				t.Errorf("said %q, want %q (stderr %q)", got, tc.want, stderr)
			}
			ws, _ := cmd.ProcessState.Sys().(syscall.WaitStatus)
			if tc.diesBy == 0 && err != nil {
				t.Errorf("exited with %v, want success (stderr %q)", err, stderr)
			}
			if tc.diesBy != 0 && (!ws.Signaled() || ws.Signal() != tc.diesBy) {
				t.Errorf("ended with %v, want death by %v (stderr %q)", err, tc.diesBy, stderr)
			}
		})
	}
}

// Output to a broken pipe ends sw-update by SIGPIPE as usual (`sw-update | head`)
// until Ctrl+C. After it, which in `sw-update 2>&1 | tee log` ends tee too, the
// notice's and the summary's writes fail instead, so sw-update finishes stopping.
func TestInterruptContext_BrokenPipe(t *testing.T) {
	cases := []struct {
		mode   string
		diesBy syscall.Signal // 0: exits normally
		needs  []syscall.Signal
	}{
		{"broken-pipe-idle", syscall.SIGPIPE, nil},
		{"broken-pipe", 0, []syscall.Signal{syscall.SIGINT}},
	}
	for _, tc := range cases {
		t.Run(tc.mode, func(t *testing.T) {
			for _, sig := range tc.needs {
				if signal.Ignored(sig) {
					t.Skipf("%v is ignored here, so the child inherits that", sig)
				}
			}
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			r.Close()
			defer w.Close()
			dir := t.TempDir()
			diag, readyFile := filepath.Join(dir, "diag"), filepath.Join(dir, "ready")
			cmd := exec.CommandContext(t.Context(), os.Args[0])
			cmd.Env = append(os.Environ(), helperEnv+"="+tc.mode, diagEnv+"="+diag, readyEnv+"="+readyFile)
			cmd.Stdout, cmd.Stderr = w, w
			err = cmd.Run()
			if cmd.ProcessState == nil {
				t.Fatalf("start: %v", err)
			}
			said, _ := os.ReadFile(diag)
			if _, statErr := os.Stat(readyFile); tc.mode == "broken-pipe-idle" && statErr != nil {
				t.Errorf("helper never reached its write (ended with %v)", err)
			}
			ws, _ := cmd.ProcessState.Sys().(syscall.WaitStatus)
			if tc.diesBy == 0 && err != nil {
				t.Errorf("ended with %v, want success (helper said %q)", err, said)
			}
			if tc.diesBy != 0 && (!ws.Signaled() || ws.Signal() != tc.diesBy) {
				t.Errorf("ended with %v, want death by %v (helper said %q)", err, tc.diesBy, said)
			}
		})
	}
}

// command starts children in their own process group, so the terminal's
// SIGINT doesn't reach them.
func TestCommand_OwnProcessGroup(t *testing.T) {
	cmd := command(t.Context(), "tool")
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

// The kill is SIGTERM, which a child can catch to clean up.
func TestCommand_KillIsSIGTERM(t *testing.T) {
	ctx, stop, kill := newInterruptContext()
	out, result := startHelper(ctx, t, kill, "term")

	stop()
	kill()
	if line := readLine(t, out); line != "term" {
		t.Errorf("helper said %q, want term", line)
	}
	wantKilled(t, result)
}

// Cancel maps a child that has already exited to os.ErrProcessDone, which
// exec doesn't report as an error.
func TestCommand_CancelAfterExit(t *testing.T) {
	cmd := command(t.Context(), os.Args[0], "-test.run=^$")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Cancel(); !errors.Is(err, os.ErrProcessDone) {
		t.Errorf("Cancel = %v, want os.ErrProcessDone", err)
	}
}

// A detector that ignores the kill's SIGTERM is killed outright after
// killWaitDelay, so check doesn't hang on it.
func TestDetectViaExe_IgnoresSIGTERM(t *testing.T) {
	readyFile := filepath.Join(t.TempDir(), "ready")
	t.Setenv(helperEnv, "ignore-term")
	t.Setenv(readyEnv, readyFile)
	ctx, stop, kill := newInterruptContext()
	defer kill()
	result := make(chan error, 1)
	go func() {
		_, err := detectViaExe(ctx, LocalConfig{Path: os.Args[0], VersionRegex: `(ready)`})
		result <- err
	}()
	waitForFile(t, readyFile)

	stop()
	kill()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("detectViaExe = %v, want context.Canceled", err)
		}
	case <-time.After(killWaitDelay + 5*time.Second):
		t.Fatal("still waiting on a detector that ignores SIGTERM")
	}
}

// The kill reaches a launcher's child that holds the output after the
// launcher exited: it is in the launcher's process group.
func TestDetectViaExe_KillReachesLauncherChild(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	t.Setenv(helperEnv, "launcher-hang")
	t.Setenv(pidEnv, pidFile)
	ctx, stop, kill := newInterruptContext()
	defer kill()
	result := make(chan error, 1)
	go func() {
		_, err := detectViaExe(ctx, LocalConfig{Path: os.Args[0], VersionRegex: `(ready)`})
		result <- err
	}()
	waitForFile(t, pidFile)
	var pid int
	for deadline := time.Now().Add(5 * time.Second); pid == 0 && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		b, _ := os.ReadFile(pidFile)
		pid, _ = strconv.Atoi(string(b))
	}
	if pid == 0 {
		t.Fatal("no grandchild pid")
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })

	stop()
	kill()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("detectViaExe = %v, want context.Canceled", err)
		}
	case <-time.After(killWaitDelay + 5*time.Second):
		t.Fatal("detectViaExe still waiting after the kill")
	}
	for deadline := time.Now().Add(5 * time.Second); running(pid); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the launcher's child survived the kill")
		}
	}
}

// A grandchild that left the group holds the pipe past the kill, so output
// gives up killWaitDelay later.
func TestOutput_PipeOpenAfterKill(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	t.Setenv(helperEnv, "launcher-escape")
	t.Setenv(pidEnv, pidFile)
	ctx, stop, kill := newInterruptContext()
	defer kill()
	type result struct {
		out []byte
		err error
	}
	done := make(chan result, 1)
	go func() {
		out, err := output(ctx, command(ctx, os.Args[0]), false)
		done <- result{out, err}
	}()
	waitForFile(t, pidFile)
	var pid int
	for deadline := time.Now().Add(5 * time.Second); pid == 0 && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		b, _ := os.ReadFile(pidFile)
		pid, _ = strconv.Atoi(string(b))
	}
	if pid == 0 {
		t.Fatal("no grandchild pid")
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })

	stop()
	kill()
	select {
	case r := <-done:
		if r.out != nil || !errors.Is(r.err, errOutputOpen) {
			t.Errorf("output = %q, %v; want nil, errOutputOpen", r.out, r.err)
		}
	case <-time.After(killWaitDelay + 5*time.Second):
		t.Fatal("output still waiting after the kill")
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
