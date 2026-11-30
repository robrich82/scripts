package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"
)

// options are the command-line switches run acts on.
type options struct {
	check, dryRun, verbose, noBlank, backup, force, updateCover bool
}

// tally counts run's outcomes for the closing summary.
type tally struct {
	needsFix, renamed, errCount int
}

func main() {
	var o options
	flag.BoolVar(&o.check, "check", false, "list files that need processing and exit 1 if any found")
	flag.BoolVar(&o.dryRun, "dry-run", false, "preview changes without modifying files")
	flag.BoolVar(&o.verbose, "verbose", false, "print each file rename")
	flag.BoolVar(&o.noBlank, "no-blank", false, "skip blank page insertion")
	flag.BoolVar(&o.backup, "backup", false, "create a .bak file before overwriting")
	flag.BoolVar(&o.force, "force", false, "reprocess files that already look processed (adds the blank page only if one is missing)")
	flag.BoolVar(&o.updateCover, "update-cover", false, "replace cover.* in each CBZ with a larger cover.jpg from the same directory")
	flag.Parse()

	dir := "."
	if flag.NArg() > 0 {
		dir = flag.Arg(0)
	}

	ctx := interruptContext()
	t, err := run(ctx, dir, o, newPrompt(ctx, os.Stdin, os.Stdout))
	os.Exit(finish(os.Stdout, os.Stderr, o, t, err))
}

// finish prints run's closing summary and returns the exit code.
func finish(stdout, stderr io.Writer, o options, t tally, err error) int {
	switch {
	case errors.Is(err, context.Canceled):
		printSummary(stdout, "Interrupted", o, t)
		return 130
	case err != nil:
		fmt.Fprintf(stderr, "walk error: %v\n", err)
		printSummary(stdout, "Stopped", o, t)
		return 1
	}
	printSummary(stdout, "Done", o, t)
	if o.check && (t.needsFix > 0 || t.renamed > 0 || t.errCount > 0) {
		return 1
	}
	return 0
}

// eofGrace is how long a prompt that read EOF waits for the interrupt that
// may have caused it.
const eofGrace = 250 * time.Millisecond

// newPrompt returns --update-cover's y/n prompt, writing questions to w and
// reading answers from r. Once ctx is cancelled it returns ctx's error without
// waiting for an answer.
func newPrompt(ctx context.Context, r io.Reader, w io.Writer) func(q string) (bool, error) {
	br := bufio.NewReader(r)
	type answer struct {
		line string
		err  error
	}
	return func(q string) (bool, error) {
		fmt.Fprint(w, q)
		// The read can't be cancelled, so it runs on its own; after an
		// interrupt it is left blocked, and nothing reads stdin again.
		c := make(chan answer, 1)
		go func() {
			line, err := br.ReadString('\n')
			c <- answer{line, err}
		}()
		var a answer
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case a = <-c:
		}
		// On Windows a Ctrl+C at the prompt ends the read with EOF, which can
		// arrive before the signal does. Waiting for it is best-effort.
		if errors.Is(a.err, io.EOF) {
			select {
			case <-ctx.Done():
			case <-time.After(eofGrace):
			}
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if a.err != nil {
			return false, fmt.Errorf("read answer from stdin: %w", a.err)
		}
		s := strings.ToLower(strings.TrimSpace(a.line))
		return s == "y" || s == "yes", nil
	}
}

// printSummary writes the closing counts, headed by label.
func printSummary(w io.Writer, label string, o options, t tally) {
	switch {
	case o.check:
		fmt.Fprintf(w, "\n%s — needs fixing: %d  renamed: %d  errors: %d\n", label, t.needsFix, t.renamed, t.errCount)
	case o.dryRun:
		fmt.Fprintf(w, "\n%s — would process: %d  would rename: %d  errors: %d\n", label, t.needsFix, t.renamed, t.errCount)
	default:
		fmt.Fprintf(w, "\n%s — processed: %d  renamed: %d  errors: %d\n", label, t.needsFix, t.renamed, t.errCount)
	}
}

// interruptContext returns a context the first Ctrl+C cancels, so run stops
// at the next page or file. The second also kills any conversion in progress
// (see command), and the third quits at once. A quit signal does the first
// two at once.
func interruptContext() context.Context {
	ctx, stop, kill := newInterruptContext()
	interrupts := make(chan os.Signal, 2)
	signal.Notify(interrupts, os.Interrupt)
	quits := make(chan os.Signal, 1)
	if len(quitSignals) > 0 { // Notify with no signals relays them all
		signal.Notify(quits, quitSignals...)
	}
	go watchSignals(os.Stderr, interrupts, quits, stop, kill, func() { signal.Stop(interrupts) })
	return ctx
}

// newInterruptContext returns ctx, stop, which cancels it, and kill, which
// cancels its kill context.
func newInterruptContext() (ctx context.Context, stop, kill context.CancelFunc) {
	killCtx, kill := context.WithCancel(context.Background())
	ctx, stop = context.WithCancel(withKill(context.Background(), killCtx))
	return ctx, stop, kill
}

// watchSignals calls stop on the first interrupt, and kill then restore on the
// second, so a third gets the default handling. A quit calls stop and kill.
func watchSignals(w io.Writer, interrupts, quits <-chan os.Signal, stop, kill, restore func()) {
	select {
	case <-interrupts:
		stop()
		fmt.Fprintln(w, "\ninterrupted: stopping before the next page or file (Ctrl+C again to stop sooner)")
	case <-quits:
		stop()
		kill()
		return
	}
	select {
	case <-interrupts:
	case <-quits:
	}
	kill()
	restore()
	fmt.Fprintln(w, "\ninterrupted: stopping any conversion in progress (Ctrl+C again to quit at once)")
}

// run processes every .cbz under dir. Once ctx is cancelled it stops at the
// next page or walk entry and returns ctx's error.
func run(ctx context.Context, dir string, o options, prompt func(q string) (bool, error)) (tally, error) {
	// --check implies dry-run
	impliedDryRun := o.dryRun || o.check

	var t tally
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if d.IsDir() {
			if isHiddenDir(d.Name(), path) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.EqualFold(filepath.Ext(path), ".cbz") {
			return nil
		}

		// A .cbz that is really a RAR/7z/ACE/tar archive can't be processed as
		// a zip. Rename it to the correct comic extension and move on.
		mis, sniffErr := sniffArchive(path)
		if sniffErr != nil {
			fmt.Printf("%s\n", path)
			fmt.Fprintf(os.Stderr, "  ERROR: %v\n", sniffErr)
			t.errCount++
			return nil
		}
		if mis != nil {
			fmt.Printf("%s\n", path)
			newPath := strings.TrimSuffix(path, filepath.Ext(path)) + mis.correctExt
			if impliedDryRun {
				fmt.Printf("  is a %s archive, not a zip; would rename to %s (not processed)\n", mis.format, filepath.Base(newPath))
				t.renamed++
				return nil
			}
			if _, statErr := os.Stat(newPath); statErr == nil {
				fmt.Fprintf(os.Stderr, "  ERROR: is a %s archive but %s already exists; leaving as-is\n", mis.format, filepath.Base(newPath))
				t.errCount++
				return nil
			}
			if renErr := os.Rename(path, newPath); renErr != nil {
				fmt.Fprintf(os.Stderr, "  ERROR: rename to %s: %v\n", filepath.Base(newPath), renErr)
				t.errCount++
				return nil
			}
			fmt.Printf("  is a %s archive, not a zip; renamed to %s (not processed)\n", mis.format, filepath.Base(newPath))
			t.renamed++
			return nil
		}

		if !o.check {
			fmt.Printf("%s\n", path)
		}

		var skipped bool
		var processErr error
		if o.updateCover {
			skipped, processErr = updateCoverCBZ(path, impliedDryRun, o.verbose, !o.backup, prompt)
		} else {
			skipped, processErr = processCBZ(ctx, path, impliedDryRun, o.verbose, o.noBlank, !o.backup, o.force)
		}
		if processErr != nil {
			// A file the interrupt stopped part-way has not failed: it is left as it was.
			if errors.Is(processErr, context.Canceled) {
				if !o.check {
					fmt.Println("  interrupted; left unchanged")
				}
				return processErr
			}
			if o.check {
				fmt.Printf("%s\n", path)
			}
			fmt.Fprintf(os.Stderr, "  ERROR: %v\n", processErr)
			t.errCount++
		} else if !skipped {
			t.needsFix++
			if o.check {
				fmt.Printf("%s\n", path)
			}
		}
		return nil
	})
	if err == nil { // a cancel during the last file
		err = ctx.Err()
	}
	return t, err
}
