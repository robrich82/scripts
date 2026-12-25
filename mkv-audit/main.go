package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func main() {
	libraryFlag := flag.String("library", "", "library name to use (overrides auto-detection)")
	verboseFlag := flag.Bool("verbose", false, "print planned mkvpropedit edits and MKV conversions before applying")
	cutoffDateStr := flag.String("cutoff-date", "", "only process files modified on or after this date (YYYY-MM-DD); defaults to today")
	allFlag := flag.Bool("all", false, "process all files regardless of modification date")
	cleanFlag := flag.Bool("clean", false, "remove stale directory-override entries from config for paths that no longer exist, then exit")
	flag.Parse()

	// flag stops at the first stray argument, which would drop every later flag.
	if flag.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "Error: unexpected argument %q: mkv-audit takes only flags; quote a flag value that has spaces.\n", flag.Arg(0))
		os.Exit(1)
	}

	if *cleanFlag {
		runClean()
		return
	}

	var cutoffDate time.Time
	if !*allFlag {
		if *cutoffDateStr != "" {
			var err error
			cutoffDate, err = time.Parse("2006-01-02", *cutoffDateStr)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Error: invalid --cutoff-date %q, expected YYYY-MM-DD\n", *cutoffDateStr)
				os.Exit(1)
			}
		} else {
			now := time.Now()
			cutoffDate = time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.Local)
		}
	}

	runner, err := newRealMKVRunner()
	if err != nil {
		fmt.Fprintln(os.Stderr, "Error:", err)
		os.Exit(1)
	}

	dir, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error getting working directory: %v\n", err)
		os.Exit(1)
	}

	cfg, err := loadGlobalConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error loading config: %v\n", err)
		os.Exit(1)
	}

	cfgDir, err := configDir()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error resolving config dir: %v\n", err)
		os.Exit(1)
	}

	var lib *Library
	if *libraryFlag != "" {
		for i := range cfg.Libraries {
			if cfg.Libraries[i].Name == *libraryFlag {
				l := cfg.Libraries[i]
				lib = &l
				break
			}
		}
		if lib == nil {
			fmt.Fprintf(os.Stderr, "Library %q not found in config\n", *libraryFlag)
			os.Exit(1)
		}
	} else {
		lib = detectLibrary(dir, cfg)
	}

	var stateDir string
	if lib != nil {
		fmt.Printf("--- Library: %s ---\n", lib.Name)
		stateDir = filepath.Join(cfgDir, lib.Name)
	} else {
		if len(cfg.Libraries) > 0 {
			fmt.Fprintf(os.Stderr, "Warning: no library matched current directory; running without overrides\n")
		}
		stateDir = cfgDir
	}

	// Wire up TMDB client when an API key is available. The library type
	// ("tv" or "movie") controls which TMDB search endpoint is used.
	var tmdb TMDBOriginClient
	if apiKey := strings.TrimSpace(os.Getenv("TMDB_API_KEY")); apiKey != "" {
		if lib != nil && (lib.Type == "tv" || lib.Type == "movie") {
			tmdb = newHTTPTMDBOriginClient(apiKey)
			fmt.Printf("--- TMDB origin lookup: enabled (%s) ---\n", lib.Type)
		}
	}

	if cutoffDate.IsZero() {
		fmt.Println("--- Cutoff date: none (all files) ---")
	} else {
		fmt.Printf("--- Cutoff date: %s ---\n", cutoffDate.Format("2006-01-02"))
	}
	fmt.Println("--- Running Library Architect ---")

	var ed MKVEditor = runner
	var conv MKVConverter = runner
	if *verboseFlag {
		ed = &loggingEditor{inner: runner}
		conv = &loggingConverter{inner: runner}
	}
	ctx := interruptContext()
	stats, err := RunAll(ctx, dir, stateDir, lib, runner, ed, newPrompter(ctx, os.Stdin, os.Stdout), tmdb, runner, conv, cutoffDate)
	os.Exit(finish(os.Stdout, stats, err))
}

// finish prints RunAll's summary and returns the exit code: 130 after an
// interrupt, else 0.
func finish(w io.Writer, stats Stats, err error) int {
	if errors.Is(err, context.Canceled) {
		printSummary(w, "INTERRUPTED", stats)
		return 130
	}
	printSummary(w, "FINAL SUMMARY", stats)
	return 0
}

// printSummary writes the closing counts, headed by label.
func printSummary(w io.Writer, label string, stats Stats) {
	fmt.Fprintln(w)
	fmt.Fprintln(w, "========================================")
	fmt.Fprintln(w, label)
	fmt.Fprintln(w, "========================================")
	fmt.Fprintf(w, "Total Converted to MKV: %d\n", stats.Converted)
	fmt.Fprintf(w, "Total Scanned:          %d\n", stats.Scanned)
	fmt.Fprintf(w, "Total Skipped (old):    %d\n", stats.SkippedOld)
	fmt.Fprintf(w, "Total Fixed:            %d\n", stats.Fixed)
	fmt.Fprintf(w, "Total Trimmed:          %d\n", stats.Trimmed)
	fmt.Fprintf(w, "Total Failed/Skipped:   %d\n", stats.Failed)
	fmt.Fprintln(w, "----------------------------------------")
	fmt.Fprintf(w, "Langs Normalized:       %d\n", stats.LangFixes)
	fmt.Fprintf(w, "IETF Tags Fixed:        %d\n", stats.IETFFixes)
	fmt.Fprintf(w, "Video Lang Inherited:   %d\n", stats.VideoInherit)
	fmt.Fprintf(w, "Flag Rules Applied:     %d\n", stats.FlagFixes)
	fmt.Fprintf(w, "Names Added:            %d\n", stats.NamesAdded)
	fmt.Fprintf(w, "Date Header Fixes:      %d\n", stats.DateFixes)
	fmt.Fprintln(w, "========================================")
}
