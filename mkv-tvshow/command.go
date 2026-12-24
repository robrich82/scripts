package main

import (
	"context"
	"errors"
	"os/exec"
)

// killKey keys the kill context a ctx carries for command and for every web
// request: cancelling ctx lets command's processes and the requests finish,
// and cancelling the kill context ends them.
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

// killed reports whether err is the kill's, from a command or a web request
// that it ended: the step didn't fail, it was stopped.
func killed(ctx context.Context, err error) bool {
	return killContext(ctx).Err() != nil && errors.Is(err, context.Canceled)
}

// commandErr is err from running a command, or the kill context's error once
// that is cancelled: any failure is then reported as the kill, its likely cause.
func commandErr(ctx context.Context, err error) error {
	if killErr := killContext(ctx).Err(); err != nil && killErr != nil {
		return killErr
	}
	return err
}
