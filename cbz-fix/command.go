package main

import (
	"context"
	"os/exec"
	"time"
)

// childKey keys the context that command's children run under.
type childKey struct{}

// withChildContext returns ctx carrying child, the context command's children
// run under: cancelling ctx alone lets them finish, cancelling child kills them.
func withChildContext(ctx, child context.Context) context.Context {
	return context.WithValue(ctx, childKey{}, child)
}

// childContext is the context withChildContext stored in ctx, or one that is
// never cancelled.
func childContext(ctx context.Context) context.Context {
	if c, ok := ctx.Value(childKey{}).(context.Context); ok {
		return c
	}
	return context.WithoutCancel(ctx)
}

// childWaitDelay bounds Wait on a killed child whose pipes a grandchild holds.
const childWaitDelay = 5 * time.Second

// command returns a Cmd for name that the console's Ctrl+C doesn't reach
// (isolate). It runs to completion unless ctx's child context is cancelled,
// which a second Ctrl+C does (interruptContext): a killed magick can leave its
// spooled input in the temp dir, so the first Ctrl+C lets it finish.
func command(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(childContext(ctx), name, args...)
	cmd.WaitDelay = childWaitDelay
	isolate(cmd)
	return cmd
}

// runCommand runs cmd. A failure once ctx's child context is cancelled reports
// that context's error, since the child's exit status is then the kill's.
func runCommand(ctx context.Context, cmd *exec.Cmd) error {
	err := cmd.Run()
	if err != nil {
		if ctxErr := childContext(ctx).Err(); ctxErr != nil {
			return ctxErr
		}
	}
	return err
}
