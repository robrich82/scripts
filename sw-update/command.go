package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"time"
)

// killKey keys the kill context a ctx carries for command: cancelling ctx lets
// command's processes finish, and cancelling the kill context kills them.
type killKey struct{}

// killContext is the kill context ctx carries, or one never cancelled.
func killContext(ctx context.Context) context.Context {
	if kill, ok := ctx.Value(killKey{}).(context.Context); ok {
		return kill
	}
	return context.WithoutCancel(ctx)
}

// command returns a Cmd for name that the terminal's Ctrl+C doesn't reach
// (isolate). Only ctx's kill context kills it: ctx's own cancellation and
// deadline never do. A command that outlives the kill by killWaitDelay is
// killed outright (on Unix the kill is a SIGTERM it may ignore). Read its
// output through output, not Output or CombinedOutput: with WaitDelay set,
// those cut off what a launcher's child prints after the launcher exits.
func command(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(killContext(ctx), name, args...)
	cmd.WaitDelay = killWaitDelay
	isolate(cmd)
	return cmd
}

// killWaitDelay is how long a killed command, and then its output, may take
// to end.
const killWaitDelay = 2 * time.Second

// errOutputOpen is output's error when a killed command's output stays open.
var errOutputOpen = errors.New("output still open after the kill")

// output runs cmd, which must come from command with the same ctx, with its
// stdout (and stderr if combined; otherwise stderr is discarded) on a pipe,
// and returns what it printed. It waits for the pipe's EOF, so a launcher's
// child can print after the launcher exits, until the kill: then it signals
// the command again, which on Unix reaches a launcher's child in its group,
// and waits at most killWaitDelay more, since on Windows nothing reaches a
// grandchild. Output read after the kill comes with the kill's error, as the
// kill may have cut it short; if the pipe is still open then, it returns
// errOutputOpen.
func output(ctx context.Context, cmd *exec.Cmd, combined bool) ([]byte, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer r.Close()
	cmd.Stdout = w
	if combined {
		cmd.Stderr = w
	}
	err = cmd.Start()
	_ = w.Close() // so the read sees EOF once the child, and any grandchild, closes its copy
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	read := make(chan struct{})
	go func() {
		_, _ = io.Copy(&buf, r)
		close(read)
	}()
	err = cmd.Wait()
	select {
	case <-read:
		return buf.Bytes(), err
	case <-killContext(ctx).Done():
	}
	// Wait may have returned before the kill, which then reached nothing. The
	// open pipe means a child is likely still alive in the command's group
	// (Unix), so signal the group; on Windows this is a no-op.
	_ = cmd.Cancel()
	select {
	case <-read:
		// The kill may have cut the output short.
		return buf.Bytes(), errors.Join(err, killContext(ctx).Err())
	case <-time.After(killWaitDelay):
		return nil, errors.Join(err, errOutputOpen)
	}
}

// commandErr is err from running a command, or the kill context's error once
// that is cancelled: any failure is then reported as the kill, its likely cause.
func commandErr(ctx context.Context, err error) error {
	if killErr := killContext(ctx).Err(); err != nil && killErr != nil {
		return killErr
	}
	return err
}
