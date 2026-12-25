package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

func cmdInstall(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: sw-update install <name>")
	}
	if err := atMostArgs(args, 1); err != nil {
		return err
	}
	return install(ctx, args[0], newPrompter(ctx, os.Stdin, os.Stdout))
}

// launch runs or opens a downloaded file; tests replace it.
var launch = runOrOpen

// install downloads app name's latest release and offers to run it, asking p
// before each step. After an interrupt it returns ctx's error.
func install(ctx context.Context, name string, p Prompter) error {
	cfg, err := LoadConfig()
	if err != nil {
		return err
	}
	app := cfg.FindApp(name)
	if app == nil {
		return fmt.Errorf("app %q not found", name)
	}

	// Apps with a custom update command self-update in place rather than
	// downloading a release asset.
	if app.Update != nil && app.Update.Command != "" {
		return runUpdate(ctx, name, app, p)
	}

	client := &http.Client{Timeout: 30 * time.Second, Transport: checkTransport}
	checker := NewChecker(client)

	fmt.Printf("Checking latest version of %s...\n", name)
	result, err := checker.Check(ctx, *app)
	if ctxErr := ctx.Err(); ctxErr != nil {
		// main reports only the interrupt, so report a real failure here.
		if err != nil && !errors.Is(err, context.Canceled) {
			fmt.Fprintf(os.Stderr, "Error: check %s: %v\n", name, err)
		}
		return ctxErr
	}
	if err != nil {
		return fmt.Errorf("check %s: %w", name, err)
	}
	fmt.Printf("Latest version: %s\n", result.Version)

	if len(result.Assets) == 0 {
		if app.Checker.URL != "" {
			fmt.Printf("No downloadable assets found. Visit: %s\n", app.Checker.URL)
		} else {
			fmt.Printf("No downloadable assets found.\n")
		}
		return nil
	}

	downloadDir, err := cfg.DefaultDownloadDir()
	if err != nil {
		return err
	}
	destDir := filepath.Join(downloadDir, name)

	fmt.Printf("\nAssets to download into %s:\n", destDir)
	for i, a := range result.Assets {
		fmt.Printf("  %d. %s\n", i+1, a.Name)
	}

	if len(result.Assets) > 3 {
		fmt.Printf("\nNote: %d assets matched. Edit asset_patterns in config to narrow this down.\n",
			len(result.Assets))
	}

	proceed, err := confirm(ctx, p, "Proceed with download?", false)
	if err != nil {
		return err
	}
	if !proceed {
		fmt.Println("Cancelled.")
		return nil
	}

	referer := app.URL
	if referer == "" {
		referer = app.Checker.URL
	}

	var downloaded, failed, stopped []string
	for _, asset := range result.Assets {
		if ctx.Err() != nil {
			stopped = append(stopped, asset.Name)
			continue
		}
		path, err := downloadAsset(ctx, asset, destDir, referer)
		switch {
		case errors.Is(err, context.Canceled):
			stopped = append(stopped, asset.Name)
			if pe := (*partRemoveError)(nil); errors.As(err, &pe) {
				fmt.Fprintf(os.Stderr, "  Could not delete the partial download %s: %v\n", pe.Path, pe.Err)
			}
		case err != nil:
			fmt.Fprintf(os.Stderr, "  Error downloading %s: %v\n", asset.Name, err)
			failed = append(failed, asset.Name)
		default:
			downloaded = append(downloaded, path)
		}
	}
	if err := ctx.Err(); err != nil {
		if missing := slices.Concat(failed, stopped); len(missing) > 0 {
			fmt.Printf("\nNot downloaded: %s\n", strings.Join(missing, ", "))
		}
		return err
	}

	if len(downloaded) == 0 {
		return fmt.Errorf("all downloads failed")
	}

	if len(failed) > 0 {
		fmt.Printf("\nNot downloaded: %s\n", strings.Join(failed, ", "))
	}
	// From here an interrupt skips the remaining steps but still reaches the
	// failure report at the end: confirm answers no once ctx is cancelled, and
	// the mark prompt isn't asked.
	run, _ := confirm(ctx, p, "Run/open downloaded file(s)?", true)
	var openFailed, notOpened []string
	if run {
		for i, path := range downloaded {
			if ctx.Err() != nil {
				for _, rest := range downloaded[i:] {
					notOpened = append(notOpened, filepath.Base(rest))
				}
				break
			}
			if err := launch(path, app.ArchivePassword); err != nil {
				fmt.Fprintf(os.Stderr, "  Error opening %s: %v\n", filepath.Base(path), err)
				openFailed = append(openFailed, filepath.Base(path))
			}
		}
	}

	var markErr error
	if (app.Local.Type == "" || app.Local.Type == "none") && ctx.Err() == nil {
		// After a failed download or run/extract, default to not marking it installed.
		ok := len(failed) == 0 && len(openFailed) == 0
		if mark, _ := confirm(ctx, p, "Mark version as installed/seen?", ok); mark {
			if err := markInstalled(name, result.Version); err != nil {
				markErr = fmt.Errorf("could not mark %q as version %s: %w", name, result.Version, err)
			} else {
				fmt.Printf("Marked %q as version %s\n", name, result.Version)
			}
		}
	}

	var downloadErr error
	if len(failed) > 0 {
		downloadErr = fmt.Errorf("%d of %d assets failed to download: %s",
			len(failed), len(result.Assets), strings.Join(failed, ", "))
	}
	var openErr error
	if len(openFailed) > 0 {
		openErr = fmt.Errorf("%d of %d files failed to run or extract: %s",
			len(openFailed), len(downloaded), strings.Join(openFailed, ", "))
	}
	err = errors.Join(downloadErr, openErr, markErr)
	if ctxErr := ctx.Err(); ctxErr != nil {
		// main reports only the interrupt, so report the rest here.
		if len(notOpened) > 0 {
			fmt.Printf("\nNot run or opened: %s\n", strings.Join(notOpened, ", "))
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		}
		return ctxErr
	}
	return err
}

// confirm asks p a yes/no question. It accepts y/yes and n/no in any case,
// and an empty line gives def. Anything else, or input that ended or failed
// with no answer, is no: a closed stdin must not launch files. After an
// interrupt it returns ctx's error, even with an answer: Ctrl+C can land just
// after a "y".
func confirm(ctx context.Context, p Prompter, question string, def bool) (bool, error) {
	hint := "[y/N]"
	if def {
		hint = "[Y/n]"
	}
	line, err := p.Ask(fmt.Sprintf("\n%s %s: ", question, hint))
	if ctxErr := ctx.Err(); ctxErr != nil {
		return false, ctxErr
	}
	answer := strings.ToLower(strings.TrimSpace(line))
	switch {
	case confirmed(answer):
		return true, nil
	case answer == "" && err == nil:
		return def, nil
	default:
		return false, nil
	}
}

// markInstalled records version as both the latest and the last seen version
// of app name in the state file.
func markInstalled(name, version string) error {
	state, err := LoadState()
	if err != nil {
		return fmt.Errorf("load state: %w", err)
	}
	st := state.Get(name)
	st.LastSeenVersion = version
	st.LatestVersion = version
	if err := SaveState(state); err != nil {
		return fmt.Errorf("save state: %w", err)
	}
	return nil
}

// runUpdate runs an app's configured custom update command once p confirms.
func runUpdate(ctx context.Context, name string, app *App, p Prompter) error {
	command, args := buildUpdateInvocation(app.Update)
	display := command
	if len(args) > 0 {
		display += " " + strings.Join(args, " ")
	}
	fmt.Printf("Update command for %s:\n  %s\n", name, display)
	if app.Update.Elevated {
		fmt.Println("  (will prompt for administrator elevation)")
	}

	run, err := confirm(ctx, p, "Run update command?", false)
	if err != nil {
		return err
	}
	if !run {
		fmt.Println("Cancelled.")
		return nil
	}

	if app.Update.Elevated {
		if err := runElevated(command, joinArgsForShell(args)); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				fmt.Fprintf(os.Stderr, "\nUpdate command failed: %v\n", err)
				return ctxErr
			}
			return fmt.Errorf("update command failed: %w", err)
		}
		fmt.Println("\nUpdate started in an elevated window.")
		return ctx.Err()
	}

	// The update command owns the terminal, so it gets Ctrl+C itself: it is
	// neither isolated nor killed, and sw-update waits for it to end.
	cmd := exec.CommandContext(context.WithoutCancel(ctx), command, args...)
	cmd.Stdout, cmd.Stderr, cmd.Stdin = os.Stdout, os.Stderr, os.Stdin
	err = cmd.Run()
	// The same Ctrl+C can end the command, even with success, before it
	// reaches sw-update.
	select {
	case <-ctx.Done():
	case <-time.After(eofGrace):
	}
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			fmt.Fprintf(os.Stderr, "\nUpdate command failed: %v\n", err)
			return ctxErr
		}
		return fmt.Errorf("update command failed: %w", err)
	}
	fmt.Println("\nUpdate command finished.")
	return ctx.Err()
}

// buildUpdateInvocation resolves the command and args to execute, routing
// .bat/.cmd scripts through cmd.exe on Windows (they cannot be exec'd directly).
func buildUpdateInvocation(u *UpdateConfig) (string, []string) {
	if runtime.GOOS == "windows" {
		lower := strings.ToLower(u.Command)
		if strings.HasSuffix(lower, ".bat") || strings.HasSuffix(lower, ".cmd") {
			return "cmd", append([]string{"/c", u.Command}, u.Args...)
		}
	}
	return u.Command, u.Args
}

// joinArgsForShell joins args into a single command-line string, quoting any
// argument that contains whitespace (used when passing params to ShellExecuteW).
func joinArgsForShell(args []string) string {
	parts := make([]string, len(args))
	for i, a := range args {
		if strings.ContainsAny(a, " \t") {
			parts[i] = `"` + a + `"`
		} else {
			parts[i] = a
		}
	}
	return strings.Join(parts, " ")
}
