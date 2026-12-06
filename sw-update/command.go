package main

import (
	"context"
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
// deadline never do. Once the command exits or is killed, Wait waits at most
// killWaitDelay for its output: a detector can be any program, and on Windows
// the kill doesn't reach a grandchild that holds that output open.
func command(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(killContext(ctx), name, args...)
	cmd.WaitDelay = killWaitDelay
	isolate(cmd)
	return cmd
}

// killWaitDelay is how long Wait waits for an ended command's output.
const killWaitDelay = 2 * time.Second

// commandErr is err from running a command, or the kill context's error once
// that is cancelled: any failure is then reported as the kill, its likely cause.
func commandErr(ctx context.Context, err error) error {
	if killErr := killContext(ctx).Err(); err != nil && killErr != nil {
		return killErr
	}
	return err
}
