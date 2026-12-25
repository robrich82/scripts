package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	// helperEnv names the helperModes entry a child started by these tests runs.
	helperEnv = "SWUPDATE_TEST_HELPER"
	// readyEnv names a file the helper creates once ready, for a child whose
	// stdout the test can't read.
	readyEnv = "SWUPDATE_TEST_READY"
)

// helperModes are the children the command tests start: the test binary run
// with helperEnv set, which TestMain hands to the mode instead of the tests.
// Those startHelper runs say "ready" first.
var helperModes = map[string]func(){
	// main runs the tool itself, on the child's own arguments.
	"main": main,
	// sleep sleeps for a minute or until killed.
	"sleep": func() { ready(); time.Sleep(time.Minute) },
	// ready says it is ready and ends.
	"ready": ready,
	// version prints a version line, as an exe detector's target does.
	"version": func() { fmt.Println("tool v1.2.3") },
	// fail says it is ready and fails.
	"fail": func() {
		ready()
		os.Exit(1)
	},
	// slow-update is an update command: it says ready, takes two seconds,
	// then creates the file doneEnv names.
	"slow-update": slowUpdate,
	// slow-fail does the same, then fails.
	"slow-fail": func() {
		slowUpdate()
		os.Exit(1)
	},
	// big prints more than a pipe buffer holds, then a version line.
	"big": func() {
		fmt.Print(strings.Repeat("x", 1<<20))
		fmt.Println("\ntool v1.2.3")
	},
	// streams prints "out" on stdout and "err" on stderr.
	"streams": func() {
		fmt.Println("out")
		fmt.Fprintln(os.Stderr, "err")
	},
	// fail-version prints a version line and fails.
	"fail-version": func() {
		fmt.Println("tool v1.2.3")
		os.Exit(1)
	},
	// late-version prints a version line once killWaitDelay has passed.
	"late-version": func() {
		time.Sleep(killWaitDelay + 500*time.Millisecond)
		fmt.Println("tool v1.2.3")
	},
	// launcher starts a late-version grandchild that shares its stdout and
	// exits at once, as a launcher stub does.
	"launcher": func() {
		gc := exec.CommandContext(context.Background(), os.Args[0])
		gc.Env = append(os.Environ(), helperEnv+"=late-version")
		gc.Stdout = os.Stdout
		if err := gc.Start(); err != nil {
			fmt.Fprintln(os.Stderr, "start grandchild:", err)
			os.Exit(2)
		}
	},
	// wrapper starts a sleeping grandchild that shares its stdout, writes the
	// grandchild's pid to the file pidEnv names, says ready and sleeps.
	"wrapper": func() {
		gc := exec.CommandContext(context.Background(), os.Args[0])
		gc.Env = append(os.Environ(), helperEnv+"=sleep", readyEnv+"=")
		gc.Stdout = os.Stdout
		if err := gc.Start(); err != nil {
			fmt.Fprintln(os.Stderr, "start grandchild:", err)
			os.Exit(2)
		}
		if err := os.WriteFile(os.Getenv(pidEnv), []byte(strconv.Itoa(gc.Process.Pid)), 0o600); err != nil {
			fmt.Fprintln(os.Stderr, "write pid file:", err)
			os.Exit(2)
		}
		ready()
		time.Sleep(time.Minute)
	},
}

// pidEnv names the file wrapper writes its grandchild's pid to.
const pidEnv = "SWUPDATE_TEST_PID"

func slowUpdate() {
	ready()
	time.Sleep(2 * time.Second)
	if err := os.WriteFile(os.Getenv(doneEnv), nil, 0o600); err != nil {
		fmt.Fprintln(os.Stderr, "write done file:", err)
		os.Exit(2)
	}
}

// doneEnv names the file slow-update creates once it has finished.
const doneEnv = "SWUPDATE_TEST_DONE"

// ready prints "ready", and creates the file readyEnv names, if any.
func ready() {
	fmt.Println("ready")
	if path := os.Getenv(readyEnv); path != "" {
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			fmt.Fprintln(os.Stderr, "write ready file:", err)
			os.Exit(1)
		}
	}
}

func TestMain(m *testing.M) {
	if mode := os.Getenv(helperEnv); mode != "" {
		helper, ok := helperModes[mode]
		if !ok {
			fmt.Fprintln(os.Stderr, "unknown helper mode", mode)
			os.Exit(2)
		}
		helper()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// startHelper runs the helper mode through command and waits for it to say
// "ready", returning its stdout and a channel that gets commandErr's verdict
// once it ends. Cleanup kills it, so a failed test leaves nothing running, and
// logs its stderr if the test failed.
func startHelper(ctx context.Context, t *testing.T, kill func(), mode string) (*bufio.Reader, <-chan error) {
	t.Helper()
	cmd := command(ctx, os.Args[0])
	cmd.Env = append(os.Environ(), helperEnv+"="+mode)
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = w, &stderr
	result := make(chan error, 1)
	finished := make(chan struct{})
	go func() {
		result <- commandErr(ctx, cmd.Run())
		w.Close() // EOF for a reader still waiting on a helper that never spoke
		close(finished)
	}()
	t.Cleanup(func() {
		kill()
		<-finished
		r.Close()
		if t.Failed() && stderr.Len() > 0 {
			t.Logf("helper stderr:\n%s", stderr.String())
		}
	})
	out := bufio.NewReader(r)
	if line := readLine(t, out); line != "ready" {
		t.Fatalf("helper said %q, want ready", line)
	}
	return out, result
}

// readLine reads one line from the helper, failing the test on EOF.
func readLine(t *testing.T, r *bufio.Reader) string {
	t.Helper()
	line, err := r.ReadString('\n')
	if err != nil {
		t.Fatalf("helper said %q, then %v", line, err)
	}
	return strings.TrimSpace(line)
}

// wantKilled waits for startHelper's verdict, which must be the kill.
func wantKilled(t *testing.T, result <-chan error) {
	t.Helper()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("commandErr = %v, want context.Canceled", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("child still running after the kill")
	}
}

// wantRunning fails the test if the helper ends within a short wait.
func wantRunning(t *testing.T, result <-chan error) {
	t.Helper()
	select {
	case err := <-result:
		t.Fatalf("child ended after the first interrupt: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
}

// Without an interrupt context, command's processes are never killed.
func TestKillContext_DefaultNeverCancels(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := killContext(ctx).Err(); err != nil {
		t.Errorf("killContext of a cancelled plain context: %v", err)
	}
}

// commandErr reports a failure as the kill only once the kill context, not
// ctx, is cancelled, and never turns a success into an error.
func TestCommandErr(t *testing.T) {
	failed := errors.New("exit status 1")
	cases := []struct {
		name       string
		stop, kill bool
		in, want   error
	}{
		{"running", false, false, failed, failed},
		{"stopped", true, false, failed, failed},
		{"killed", true, true, failed, context.Canceled},
		{"killed but succeeded", true, true, nil, nil},
	}
	for _, tc := range cases {
		ctx, stop, kill := newInterruptContext()
		if tc.stop {
			stop()
		}
		if tc.kill {
			kill()
		}
		if got := commandErr(ctx, tc.in); !errors.Is(got, tc.want) || (tc.want == nil) != (got == nil) {
			t.Errorf("%s: commandErr = %v, want %v", tc.name, got, tc.want)
		}
		stop()
		kill()
	}
}

// output returns stdout, and stderr only if combined, however much there is,
// with the exit error beside what was printed. A missing program is an error.
func TestOutput(t *testing.T) {
	cases := []struct {
		mode     string
		combined bool
		want     []string // substrings of the output
		notWant  string
		wantErr  bool // an *exec.ExitError
	}{
		{"big", true, []string{"tool v1.2.3"}, "", false},
		{"streams", false, []string{"out"}, "err", false},
		{"streams", true, []string{"out", "err"}, "", false},
		{"fail-version", true, []string{"tool v1.2.3"}, "", true},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("%s-%v", tc.mode, tc.combined), func(t *testing.T) {
			t.Setenv(helperEnv, tc.mode)
			out, err := output(t.Context(), command(t.Context(), os.Args[0]), tc.combined)
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) != tc.wantErr || (err != nil && !tc.wantErr) {
				t.Errorf("output error = %v, want an exit error: %v", err, tc.wantErr)
			}
			got := string(out)
			for _, w := range tc.want {
				if !strings.Contains(got, w) {
					t.Errorf("output = %.80q…, want %q", got, w)
				}
			}
			if tc.notWant != "" && strings.Contains(got, tc.notWant) {
				t.Errorf("output = %.80q…, want no %q", got, tc.notWant)
			}
		})
	}
	t.Run("missing", func(t *testing.T) {
		if _, err := output(t.Context(), command(t.Context(), "sw-update-no-such-program"), true); err == nil {
			t.Error("output of a missing program succeeded")
		}
	})
}

// A child outlives the first interrupt and is killed by the second, which
// commandErr reports as the interrupt.
func TestCommand_SecondInterruptKillsChild(t *testing.T) {
	ctx, stop, kill := newInterruptContext()
	_, result := startHelper(ctx, t, kill, "sleep")

	stop()
	wantRunning(t, result)
	kill()
	wantKilled(t, result)
}
