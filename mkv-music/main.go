package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

func configDir() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "mkv-music"), nil
}

func main() {
	cutoffDateStr := flag.String("cutoff-date", "", "Only process files modified on or after this date (YYYY-MM-DD). Defaults to today.")
	allFlag := flag.Bool("all", false, "Process all files regardless of modification date.")
	cleanFlag := flag.Bool("clean", false, "Remove stale file-pattern entries for video files that no longer exist, then exit.")
	flag.Parse()

	var cutoff time.Time
	if !*allFlag {
		if *cutoffDateStr != "" {
			var err error
			cutoff, err = time.Parse("2006-01-02", *cutoffDateStr)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Error: invalid --cutoff-date %q, expected YYYY-MM-DD\n", *cutoffDateStr)
				os.Exit(1)
			}
		} else {
			now := time.Now()
			cutoff = time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.Local)
		}
	}

	root, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error getting working directory: %v\n", err)
		os.Exit(1)
	}

	if *cleanFlag {
		runClean(root)
		return
	}

	cfgDir, err := configDir()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error resolving config dir: %v\n", err)
		os.Exit(1)
	}
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "Error creating config dir: %v\n", err)
		os.Exit(1)
	}
	ignoreFile := filepath.Join(cfgDir, "ignore_patterns.json")

	plexURL := os.Getenv("PLEX_URL")
	plexToken := os.Getenv("PLEX_TOKEN")

	ctx := interruptContext()
	prompter := newPrompter(ctx, os.Stdin, os.Stdout)
	processor := NewProcessor(root, ignoreFile, prompter)
	processor.timer = &win32FileTimer{}
	if plexURL != "" && plexToken != "" {
		processor.plex = newHTTPPlexClient(plexURL, plexToken)
	}

	if err := processor.LoadIgnorePatterns(); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: could not load ignore patterns: %v\n", err)
	}

	tagger, err := newRealMusicVideoTagger()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: %v — tag copying disabled\n", err)
	} else {
		processor.tagger = tagger
	}

	processor.cutoffDate = cutoff

	if cutoff.IsZero() {
		fmt.Println("--- Cutoff date: none (all files) ---")
	} else {
		fmt.Printf("--- Cutoff date: %s ---\n", cutoff.Format("2006-01-02"))
	}
	fmt.Printf("--- Scanning and Matching in: %s ---\n\n", root)

	stats, skippedVideos, unmatchedVideos := processor.Run(ctx)

	// Audio timestamp pass: set OS file timestamps from embedded date tags.
	exiftoolPath, exiftoolErr := exec.LookPath("exiftool")
	switch {
	case ctx.Err() != nil: // interrupted: no next step
	case exiftoolErr != nil:
		fmt.Fprintln(os.Stderr, "Warning: exiftool not found in PATH — audio timestamp sync disabled")
	default:
		fmt.Printf("\n--- Syncing audio file timestamps in: %s ---\n\n", root)
		aStats, _ := SetAudioTimestamps(ctx, root, cutoff, &win32FileTimer{}, exiftoolPath)
		fmt.Printf("\nAudio timestamps: %d updated, %d no date, %d failed, %d skipped (old)\n",
			aStats.Updated, aStats.NoDate, aStats.Failed, aStats.SkippedOld)
	}

	os.Exit(finish(ctx, stats, skippedVideos, unmatchedVideos, processor.Tags()))
}

// finish prints the run summary and returns the exit code: 130, under an
// INTERRUPTED heading, once ctx is cancelled.
func finish(ctx context.Context, stats Stats, skippedVideos, unmatchedVideos []string, tags TagOutcome) int {
	if ctx.Err() != nil {
		printRunSummary("INTERRUPTED", stats, skippedVideos, unmatchedVideos, tags)
		return 130
	}
	printRunSummary("Scan Complete", stats, skippedVideos, unmatchedVideos, tags)
	return 0
}

// printRunSummary prints the end-of-run report under heading: unmatched and
// skipped videos, old files skipped, and the tagging outcome.
func printRunSummary(heading string, stats Stats, skippedVideos, unmatchedVideos []string, tags TagOutcome) {
	fmt.Printf("\n--- %s ---\n", heading)
	if len(unmatchedVideos) > 0 {
		fmt.Printf("\n--- UNMATCHED MUSIC VIDEOS (%d) ---\n", len(unmatchedVideos))
		for _, path := range unmatchedVideos {
			fmt.Println(path)
		}
	}
	if len(skippedVideos) > 0 {
		fmt.Printf("\n--- SKIPPED MUSIC VIDEOS (%d) ---\n", len(skippedVideos))
		for _, path := range skippedVideos {
			fmt.Println(path)
		}
	}
	if len(unmatchedVideos) == 0 && len(skippedVideos) == 0 {
		fmt.Println("\nNo music videos were skipped or unmatched.")
	}
	if stats.SkippedOld > 0 {
		fmt.Printf("\nSkipped (old): %d\n", stats.SkippedOld)
	}
	printTagSummary(tags)
}
