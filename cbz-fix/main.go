package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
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

	// Build a prompt function once; used only in --update-cover mode.
	stdinReader := bufio.NewReader(os.Stdin)
	prompt := func(q string) (bool, error) {
		fmt.Print(q)
		line, err := stdinReader.ReadString('\n')
		if err != nil {
			return false, err
		}
		s := strings.ToLower(strings.TrimSpace(line))
		return s == "y" || s == "yes", nil
	}

	t, err := run(ctx, dir, o, prompt)
	if errors.Is(err, context.Canceled) {
		fmt.Fprintln(os.Stderr, "interrupted")
		os.Exit(130)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "walk error: %v\n", err)
		os.Exit(1)
	}

	switch {
	case o.check:
		fmt.Printf("\nDone — needs fixing: %d  renamed: %d  errors: %d\n", t.needsFix, t.renamed, t.errCount)
		if t.needsFix > 0 || t.renamed > 0 || t.errCount > 0 {
			os.Exit(1)
		}
	case o.dryRun:
		fmt.Printf("\nDone — would process: %d  would rename: %d  errors: %d\n", t.needsFix, t.renamed, t.errCount)
	default:
		fmt.Printf("\nDone — processed: %d  renamed: %d  errors: %d\n", t.needsFix, t.renamed, t.errCount)
	}
}

// interruptContext lasts the life of the process. The first Ctrl+C cancels it,
// so run stops after the file it is on; a second kills the process as usual.
func interruptContext() context.Context {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	context.AfterFunc(ctx, func() {
		stop()
		fmt.Fprintln(os.Stderr, "\ninterrupted: stopping after the current file (Ctrl+C again to quit now)")
	})
	return ctx
}

// run processes every .cbz under dir. Once ctx is cancelled it processes no
// further files and returns ctx's error.
func run(ctx context.Context, dir string, o options, prompt func(q string) (bool, error)) (tally, error) {
	// --check implies dry-run
	impliedDryRun := o.dryRun || o.check

	var t tally
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err != nil {
			return err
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
			// A conversion the interrupt cut short is not a failure of this file.
			if errors.Is(processErr, context.Canceled) {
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
	return t, err
}
