package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"runtime"
	"sync"
	"time"
)

type checkEntry struct {
	app         App
	state       *AppState
	result      *CheckResult
	err         error
	detectErr   error
	hasUpdate   bool
	interrupted bool // not checked: never started, or cut short by the interrupt
}

// cmdCheck checks apps and reports what has an update. After an interrupt it
// saves and reports the apps it finished and returns ctx's error.
func cmdCheck(ctx context.Context, args []string) error {
	verbose := false
	var filtered []string
	for _, a := range args {
		if a == "-v" || a == "--verbose" {
			verbose = true
		} else {
			filtered = append(filtered, a)
		}
	}
	args = filtered
	if err := atMostArgs(args, 1); err != nil {
		return err
	}

	cfg, err := LoadConfig()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	state, err := LoadState()
	if err != nil {
		return fmt.Errorf("load state: %w", err)
	}

	apps := cfg.Apps

	// Filter to a specific app if named.
	if len(args) > 0 {
		name := args[0]
		var found *App
		for i := range apps {
			if apps[i].Name == name {
				found = &apps[i]
				break
			}
		}
		if found == nil {
			return fmt.Errorf("app %q not found", name)
		}
		apps = []App{*found}
	} else {
		// Only check enabled apps when running all.
		var enabled []App
		for _, a := range apps {
			if a.Enabled {
				enabled = append(enabled, a)
			}
		}
		apps = enabled
	}

	if len(apps) == 0 {
		fmt.Println("No enabled apps to check.")
		return nil
	}

	client := &http.Client{Timeout: 30 * time.Second, Transport: checkTransport}

	// Pre-populate state entries so goroutines each have their own pointer.
	entries := make([]checkEntry, len(apps))
	for i, a := range apps {
		entries[i].app = a
		entries[i].state = state.Get(a.Name)
	}

	fmt.Printf("Checking %d app(s)...\n", len(apps))
	checkApps(ctx, entries, NewChecker(client), NewDetector())

	if err := SaveState(state); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: failed to save state: %v\n", err)
	}

	var updates, upToDate, failed, notChecked []checkEntry
	for _, e := range entries {
		switch {
		case e.interrupted:
			notChecked = append(notChecked, e)
		case e.err != nil:
			failed = append(failed, e)
		case e.hasUpdate:
			updates = append(updates, e)
		default:
			upToDate = append(upToDate, e)
		}
	}

	nameWidth := 0
	for _, e := range entries {
		if len(e.app.Name) > nameWidth {
			nameWidth = len(e.app.Name)
		}
	}

	if len(updates) > 0 {
		fmt.Printf("\n=== UPDATES AVAILABLE (%d) ===\n", len(updates))
		for _, e := range updates {
			known := e.state.KnownVersion()
			if known == "" {
				fmt.Printf("  [NEW]  %-*s  %s\n", nameWidth, e.app.Name, e.result.Version)
			} else {
				fmt.Printf("  [UPD]  %-*s  %s -> %s\n", nameWidth, e.app.Name, known, e.result.Version)
			}
			for _, a := range e.result.Assets {
				fmt.Printf("           %s\n", a.Name)
			}
		}
	}

	if verbose && len(upToDate) > 0 {
		fmt.Printf("\n=== UP TO DATE (%d) ===\n", len(upToDate))
		for _, e := range upToDate {
			fmt.Printf("  [OK]   %-*s  %s\n", nameWidth, e.app.Name, e.result.Version)
		}
	}

	if len(failed) > 0 {
		fmt.Printf("\n=== ERRORS (%d) ===\n", len(failed))
		for _, e := range failed {
			fmt.Printf("  [ERR]  %-*s  %v\n", nameWidth, e.app.Name, e.err)
		}
	}

	// Detector warnings are reported separately from checker errors: the remote
	// check may have succeeded while local-version detection failed (stale path,
	// changed --version output, etc.). Without this, a broken detector would
	// silently leave installed_version untouched and updates could go unnoticed.
	var detectWarnings []checkEntry
	for _, e := range entries {
		if e.detectErr != nil {
			detectWarnings = append(detectWarnings, e)
		}
	}
	if len(detectWarnings) > 0 {
		fmt.Printf("\n=== DETECTOR WARNINGS (%d) ===\n", len(detectWarnings))
		for _, e := range detectWarnings {
			fmt.Printf("  [WARN] %-*s  %v\n", nameWidth, e.app.Name, e.detectErr)
		}
	}

	if len(notChecked) > 0 {
		fmt.Printf("\n=== NOT CHECKED (%d, interrupted) ===\n", len(notChecked))
		for _, e := range notChecked {
			fmt.Printf("  [STOP] %s\n", e.app.Name)
		}
	}

	return ctx.Err()
}

// checkApps checks entries, NumCPU at a time. Once ctx is cancelled no more
// start. An entry whose check the interrupt ended, or whose detection the kill
// ended after a successful check, is marked interrupted with its state
// untouched, like those never started.
func checkApps(ctx context.Context, entries []checkEntry, checker Checker, detector LocalDetector) {
	sem := make(chan struct{}, runtime.NumCPU())
	var wg sync.WaitGroup
	for i := range entries {
		sem <- struct{}{}
		if ctx.Err() != nil {
			for j := i; j < len(entries); j++ {
				entries[j].interrupted = true
			}
			break
		}
		wg.Add(1)
		go func(e *checkEntry) {
			defer wg.Done()
			defer func() { <-sem }()
			checkApp(ctx, e, checker, detector)
		}(&entries[i])
	}
	wg.Wait()
}

// checkApp checks e's app and detects its installed version, recording both
// in e.state. Only the interrupt's own error marks e interrupted: a check that
// really failed as Ctrl+C came is still reported (even if the detection is
// then killed), and a detection under way when Ctrl+C came runs on, unless
// the second one kills it.
func checkApp(ctx context.Context, e *checkEntry, checker Checker, detector LocalDetector) {
	result, checkErr := checker.Check(ctx, e.app)
	if errors.Is(checkErr, context.Canceled) {
		e.interrupted = true
		return
	}
	installed, detectErr := detector.InstalledVersion(ctx, e.app)
	if errors.Is(detectErr, context.Canceled) {
		e.err = checkErr
		e.interrupted = checkErr == nil
		return
	}

	e.result = result
	e.err = checkErr
	e.detectErr = detectErr
	switch {
	case e.app.Local.Type == "" || e.app.Local.Type == "none":
		// No local detector: clear any stale installed_version so a
		// prior detection (or an earlier detector config) can't shadow
		// last_seen_version in KnownVersion.
		e.state.InstalledVersion = ""
	case installed != "":
		e.state.InstalledVersion = installed
	}
	if result != nil {
		e.state.LatestVersion = result.Version
		e.state.LastChecked = time.Now()
		known := e.state.KnownVersion()
		switch {
		case known == "":
			e.hasUpdate = true
		case e.app.Checker.VersionCompare == "hash":
			e.hasUpdate = !HashPrefixMatch(result.Version, known)
		default:
			e.hasUpdate = CompareVersions(result.Version, known) > 0
		}
	}
}
