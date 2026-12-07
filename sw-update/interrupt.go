package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
)

// interruptContext returns a context the first Ctrl+C cancels, which ends any
// check or download in progress and stops before the next app or step. The
// second also kills any version detector in progress (see command), though
// never an installer or update command, and a third Ctrl+C quits at once. A
// quit signal does the first two at once, after which Ctrl+C quits at once.
//
// Only the interrupts get their default handling back, so once the children
// are killed further quit signals are absorbed: a closed terminal sends a
// second SIGHUP, which would otherwise end sw-update before its children were
// killed. From the first stop or quit, sw-update also catches pipeSignals, so a
// pipe reader that the same Ctrl+C ended can't end it.
func interruptContext() context.Context {
	ctx, cancel, kill := newInterruptContext()
	interrupts := make(chan os.Signal, 2)
	quits := make(chan os.Signal, 1)
	notify(interrupts, os.Interrupt)
	notify(quits, quitSignals...)
	stop := func() {
		notify(make(chan os.Signal, 1), pipeSignals...)
		cancel()
	}
	go watchSignals(os.Stderr, interrupts, quits, stop, kill, func() { signal.Stop(interrupts) })
	return ctx
}

// notify relays sigs to c, except those the process started out ignoring,
// such as SIGHUP under nohup: Notify would stop them being ignored. Go reports
// that only for SIGHUP and SIGINT.
func notify(c chan<- os.Signal, sigs ...os.Signal) {
	sigs = slices.DeleteFunc(slices.Clone(sigs), signal.Ignored)
	if len(sigs) > 0 { // Notify with no signals relays them all
		signal.Notify(c, sigs...)
	}
}

// newInterruptContext returns ctx, stop, which cancels it, and kill, which
// cancels the kill context ctx carries for command.
func newInterruptContext() (ctx context.Context, stop, kill context.CancelFunc) {
	killCtx, kill := context.WithCancel(context.Background())
	ctx, stop = context.WithCancel(context.WithValue(context.Background(), killKey{}, killCtx))
	return ctx, stop, kill
}

// watchSignals calls stop on the first interrupt, and kill then restore on the
// second, so a third Ctrl+C gets the default handling. A quit calls all three.
// restore releases only the interrupts; quits stay caught.
func watchSignals(w io.Writer, interrupts, quits <-chan os.Signal, stop, kill, restore func()) {
	select {
	case <-interrupts:
		stop()
		fmt.Fprintln(w, "\ninterrupted: stopping before the next app or step (Ctrl+C again to stop sooner)")
	case <-quits:
		stop()
		kill()
		restore()
		return
	}
	select {
	case <-interrupts:
	case <-quits:
	}
	kill()
	restore()
	fmt.Fprintln(w, "\ninterrupted: stopping any version detector in progress (Ctrl+C again to quit at once)")
}
