package main

import (
	"context"
	"os/exec"
)

// killKey keys the context that kills command's processes.
type killKey struct{}

// withKill returns ctx carrying kill: cancelling ctx alone lets command's
// processes finish, and cancelling kill kills them.
func withKill(ctx, kill context.Context) context.Context {
	return context.WithValue(ctx, killKey{}, kill)
}

// killContext is the context withKill stored in ctx, or one never cancelled.
func killContext(ctx context.Context) context.Context {
	if kill, ok := ctx.Value(killKey{}).(context.Context); ok {
		return kill
	}
	return context.WithoutCancel(ctx)
}

// command returns a Cmd for name that the console's Ctrl+C doesn't reach
// (isolate) and that only ctx's kill context kills.
func command(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(killContext(ctx), name, args...)
	isolate(cmd)
	return cmd
}

// commandErr is err from running a command, or the kill context's error once
// that is cancelled, since the command's exit status is then the kill's.
func commandErr(ctx context.Context, err error) error {
	if killErr := killContext(ctx).Err(); err != nil && killErr != nil {
		return killErr
	}
	return err
}
