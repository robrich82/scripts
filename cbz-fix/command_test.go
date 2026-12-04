package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"testing"
	"time"
)

// helperEnv names the helperModes entry a child started by these tests runs.
const helperEnv = "CBZFIX_TEST_HELPER"

// helperModes are the children the command tests start: the test binary run
// with helperEnv set, which TestMain hands to the mode instead of the tests.
var helperModes = map[string]func(){
	// sleep says it is ready, then sleeps for a minute or until killed.
	"sleep": func() { ready(); time.Sleep(time.Minute) },
	// group starts a sleeping grandchild in its process group and prints the
	// grandchild's pid, then sleeps.
	"group": func() {
		gc := exec.CommandContext(context.Background(), os.Args[0])
		gc.Env = append(os.Environ(), helperEnv+"=sleep")
		if err := gc.Start(); err != nil {
			fmt.Println("start grandchild:", err)
			os.Exit(1)
		}
		fmt.Println(gc.Process.Pid)
		ready()
		time.Sleep(time.Minute)
	},
	// term says "term" when it gets SIGTERM, then exits.
	"term": func() {
		terms := make(chan os.Signal, 1)
		signal.Notify(terms, syscall.SIGTERM)
		ready()
		select {
		case <-terms:
			fmt.Println("term")
		case <-time.After(time.Minute):
		}
	},
}

// ready prints "ready", and creates the file CBZFIX_TEST_READY names for a
// child whose stdout the test can't read.
func ready() {
	fmt.Println("ready")
	if path := os.Getenv("CBZFIX_TEST_READY"); path != "" {
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			fmt.Println("write ready file:", err)
			os.Exit(1)
		}
	}
}

func TestMain(m *testing.M) {
	if mode := os.Getenv(helperEnv); mode != "" {
		run, ok := helperModes[mode]
		if !ok {
			fmt.Println("unknown helper mode", mode)
			os.Exit(2)
		}
		run()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// startHelper runs the helper mode through command, returning its stdout and
// a channel that gets commandErr's verdict once it ends. Cleanup kills it, so
// a failed test leaves nothing running.
func startHelper(ctx context.Context, t *testing.T, kill func(), mode string) (*bufio.Reader, <-chan error) {
	t.Helper()
	cmd := command(ctx, os.Args[0])
	cmd.Env = append(os.Environ(), helperEnv+"="+mode)
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout = w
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
	})
	return bufio.NewReader(r), result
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

// Without an interrupt context, command's processes are never killed.
func TestKillContext_DefaultNeverCancels(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := killContext(ctx).Err(); err != nil {
		t.Errorf("killContext of a cancelled plain context: %v", err)
	}
}

// A child outlives the first interrupt and is killed by the second, which
// commandErr reports as the interrupt.
func TestCommand_SecondInterruptKillsChild(t *testing.T) {
	ctx, stop, kill := newInterruptContext()
	out, result := startHelper(ctx, t, kill, "sleep")
	if line := readLine(t, out); line != "ready" {
		t.Fatalf("helper said %q", line)
	}

	stop()
	select {
	case err := <-result:
		t.Fatalf("child ended after the first interrupt: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	kill()
	wantKilled(t, result)
}
