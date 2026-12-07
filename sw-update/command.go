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
// deadline never do.
func command(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(killContext(ctx), name, args...)
	isolate(cmd)
	return cmd
}

// killWaitDelay is how long output waits for a killed command's output.
const killWaitDelay = 2 * time.Second

// errOutputOpen is output's error when a killed command's output stays open.
var errOutputOpen = errors.New("output still open after the kill")

// output runs cmd, from command with ctx, and returns its stdout, and its
// stderr too if combined. It waits for all of the output, which a launcher's
// child may print after the launcher exits, until the kill: then it waits at
// most killWaitDelay, as on Windows the kill doesn't reach a grandchild that
// holds the output open.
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
	_ = w.Close() // the child has its own copy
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
	select {
	case <-read:
		return buf.Bytes(), err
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
