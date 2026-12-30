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
	cutoffDateStr := flag.String("cutoff-date", "", "Only process files modified on or after this date (YYYY-MM-DD). Defaults to today. Lyrics (.lrc) are always checked.")
	allFlag := flag.Bool("all", false, "Process all files regardless of modification date.")
	cleanFlag := flag.Bool("clean", false, "Remove stale file-pattern entries for video files that no longer exist, then exit.")
	flag.Parse()

	// flag stops at the first stray argument, which would drop every later flag.
	if flag.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "Error: unexpected argument %q: mkv-music takes only flags; quote a flag value that has spaces.\n", flag.Arg(0))
		os.Exit(1)
	}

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

	exiftoolPath, exiftoolErr := exec.LookPath("exiftool")
	syncAudio(ctx, root, cutoff, &win32FileTimer{}, exiftoolPath, exiftoolErr)
	syncLyrics(ctx, root, &win32FileTimer{})

	os.Exit(finish(ctx, stats, skippedVideos, unmatchedVideos, processor.Tags(), processor.Lyrics()))
}

// syncAudio runs the audio timestamp pass, which sets OS file timestamps from
// embedded date tags. It skips the pass, saying why, when the run was
// interrupted first or exiftool is unavailable.
func syncAudio(ctx context.Context, root string, cutoff time.Time, timer FileTimer, exiftoolPath string, exiftoolErr error) {
	switch {
	case ctx.Err() != nil:
		fmt.Println("\nAudio timestamp sync skipped (interrupted)")
	case exiftoolErr != nil:
		fmt.Fprintf(os.Stderr, "Warning: audio timestamp sync disabled: %v\n", exiftoolErr)
	default:
		fmt.Printf("\n--- Syncing audio file timestamps in: %s ---\n\n", root)
		aStats, err := SetAudioTimestamps(ctx, root, cutoff, timer, exiftoolPath)
		interrupted := ""
		if err != nil {
			interrupted = " (interrupted)"
		}
		fmt.Printf("\nAudio timestamps%s: %d updated, %d no date, %d failed, %d skipped (old)\n",
			interrupted, aStats.Updated, aStats.NoDate, aStats.Failed, aStats.SkippedOld)
	}
}

// finish prints the run summary and returns the exit code: 130 once ctx is
// cancelled.
func finish(ctx context.Context, stats Stats, skippedVideos, unmatchedVideos []string, tags TagOutcome, lyrics LyricsOutcome) int {
	interrupted := ctx.Err() != nil
	printRunSummary(interrupted, stats, skippedVideos, unmatchedVideos, tags, lyrics)
	if interrupted {
		return 130
	}
	return 0
}

// printRunSummary prints the end-of-run report: unmatched and skipped videos,
// old files skipped, and the tagging and lyrics outcomes. An interrupted run is headed
// INTERRUPTED, and never claims that nothing was skipped.
func printRunSummary(interrupted bool, stats Stats, skippedVideos, unmatchedVideos []string, tags TagOutcome, lyrics LyricsOutcome) {
	if interrupted {
		fmt.Println("\n--- INTERRUPTED ---")
	} else {
		fmt.Println("\n--- Scan Complete ---")
	}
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
	if len(unmatchedVideos) == 0 && len(skippedVideos) == 0 && !interrupted {
		fmt.Println("\nNo music videos were skipped or unmatched.")
	}
	if stats.SkippedOld > 0 {
		fmt.Printf("\nSkipped (old): %d\n", stats.SkippedOld)
	}
	printTagSummary(tags)
	printLyricsSummary(lyrics)
}
