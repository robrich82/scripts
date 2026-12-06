package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeChecker answers Check with check, counting calls.
type fakeChecker struct {
	check func(ctx context.Context, app App) (*CheckResult, error)
	calls atomic.Int32
}

func (f *fakeChecker) Check(ctx context.Context, app App) (*CheckResult, error) {
	f.calls.Add(1)
	return f.check(ctx, app)
}

// fakeDetector answers InstalledVersion with detect, counting calls.
type fakeDetector struct {
	detect func(ctx context.Context, app App) (string, error)
	calls  atomic.Int32
}

func (f *fakeDetector) InstalledVersion(ctx context.Context, app App) (string, error) {
	f.calls.Add(1)
	return f.detect(ctx, app)
}

// stopAtPrompter answers from answers, then io.EOF, and calls stop as it
// answers question number at (from 0): the Ctrl+C lands with the answer.
type stopAtPrompter struct {
	answers []string
	at      int
	stop    func()
	asked   []string
}

func (p *stopAtPrompter) Ask(q string) (string, error) {
	i := len(p.asked)
	p.asked = append(p.asked, q)
	if i == p.at {
		p.stop()
	}
	if i < len(p.answers) {
		return p.answers[i], nil
	}
	return "", io.EOF
}

// staleEntry is an entry for app name, which has no detector, whose state
// holds an installed version that a finished check would clear.
func staleEntry(name string) checkEntry {
	return checkEntry{
		app:   App{Name: name, Local: LocalConfig{Type: "none"}},
		state: &AppState{InstalledVersion: "0.9"},
	}
}

// wantUntouched fails the test unless e is interrupted with its state as
// staleEntry left it.
func wantUntouched(t *testing.T, e checkEntry) {
	t.Helper()
	if !e.interrupted || e.err != nil || e.result != nil {
		t.Errorf("%s: interrupted %v, err %v, result %v; want interrupted only", e.app.Name, e.interrupted, e.err, e.result)
	}
	if *e.state != (AppState{InstalledVersion: "0.9"}) {
		t.Errorf("%s: state %+v, want it untouched", e.app.Name, *e.state)
	}
}

// After Ctrl+C no more checks start: those under way end with the interrupt
// and those never started are marked too, all with their state untouched.
func TestCheckApps_InterruptStopsStarting(t *testing.T) {
	ctx, stop, kill := newInterruptContext()
	defer kill()
	n := runtime.NumCPU()
	entries := make([]checkEntry, n+2)
	for i := range entries {
		entries[i] = staleEntry(fmt.Sprint("app", i))
	}
	started := make(chan struct{}, len(entries))
	checker := &fakeChecker{check: func(ctx context.Context, _ App) (*CheckResult, error) {
		started <- struct{}{}
		<-ctx.Done()
		return nil, fmt.Errorf("Get: %w", ctx.Err()) // as the HTTP client wraps it
	}}
	detector := &fakeDetector{detect: func(context.Context, App) (string, error) { return "", nil }}
	go func() {
		for range n {
			<-started
		}
		stop()
	}()

	checkApps(ctx, entries, checker, detector)

	if got := int(checker.calls.Load()); got != n {
		t.Errorf("%d checks started, want %d (one per CPU, none after the interrupt)", got, n)
	}
	if got := detector.calls.Load(); got != 0 {
		t.Errorf("%d detections after an interrupted check, want 0", got)
	}
	for _, e := range entries {
		wantUntouched(t, e)
	}
}

// Only the interrupt's own error marks an app interrupted.
func TestCheckApps_InterruptOutcomes(t *testing.T) {
	cases := []struct {
		name string
		// check and detect get stop, which they call as the Ctrl+C lands.
		check           func(stop func()) (*CheckResult, error)
		detect          func(stop func()) (string, error)
		wantInterrupted bool
		wantErr         bool
		wantState       AppState
	}{
		{
			name: "check failed as Ctrl+C came",
			check: func(stop func()) (*CheckResult, error) {
				stop()
				return nil, errors.New("HTTP 500")
			},
			detect:    func(func()) (string, error) { return "1.0", nil },
			wantErr:   true,
			wantState: AppState{InstalledVersion: "1.0"},
		},
		{
			name: "check finished as Ctrl+C came",
			check: func(stop func()) (*CheckResult, error) {
				stop()
				return &CheckResult{Version: "2.0"}, nil
			},
			detect:    func(func()) (string, error) { return "1.0", nil },
			wantState: AppState{InstalledVersion: "1.0", LatestVersion: "2.0"},
		},
		{
			name:  "detector killed",
			check: func(func()) (*CheckResult, error) { return &CheckResult{Version: "2.0"}, nil },
			detect: func(stop func()) (string, error) {
				stop()
				return "", fmt.Errorf("exec tool: %w", context.Canceled)
			},
			wantInterrupted: true,
			wantState:       AppState{InstalledVersion: "0.9"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, stop, kill := newInterruptContext()
			defer kill()
			entries := []checkEntry{{
				app:   App{Name: "app", Local: LocalConfig{Type: "exe"}},
				state: &AppState{InstalledVersion: "0.9"},
			}}
			checker := &fakeChecker{check: func(context.Context, App) (*CheckResult, error) { return tc.check(stop) }}
			detector := &fakeDetector{detect: func(context.Context, App) (string, error) { return tc.detect(stop) }}

			checkApps(ctx, entries, checker, detector)

			e := entries[0]
			if e.interrupted != tc.wantInterrupted || (e.err != nil) != tc.wantErr {
				t.Errorf("interrupted %v, err %v; want interrupted %v, error %v", e.interrupted, e.err, tc.wantInterrupted, tc.wantErr)
			}
			got := *e.state
			got.LastChecked = time.Time{}
			if got != tc.wantState {
				t.Errorf("state %+v, want %+v", got, tc.wantState)
			}
		})
	}
}

// waitForFile waits for a helper to create path.
func waitForFile(t *testing.T, path string) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("helper never created %s", path)
		}
	}
}

// An exe detector outlives the first Ctrl+C, and the second kills it. Its
// output so far ("ready") matches version_regex, but a killed detector's output
// is never used.
func TestDetectViaExe_Interrupt(t *testing.T) {
	readyFile := filepath.Join(t.TempDir(), "ready")
	t.Setenv(helperEnv, "sleep")
	t.Setenv(readyEnv, readyFile)
	ctx, stop, kill := newInterruptContext()
	defer kill()
	result := make(chan error, 1)
	go func() {
		ver, err := detectViaExe(ctx, LocalConfig{Path: os.Args[0], VersionRegex: `(ready)`})
		if err == nil {
			err = fmt.Errorf("detected %q", ver)
		}
		result <- err
	}()
	waitForFile(t, readyFile)

	stop()
	wantRunning(t, result)
	kill()
	wantKilled(t, result)
}

// An exe detector run through command still reads the version.
func TestDetectViaExe_Version(t *testing.T) {
	t.Setenv(helperEnv, "version")
	ver, err := detectViaExe(t.Context(), LocalConfig{Path: os.Args[0], VersionRegex: `v([\d.]+)`})
	if err != nil || ver != "1.2.3" {
		t.Errorf("detectViaExe = %q, %v; want 1.2.3", ver, err)
	}
}

// configEnv gives the commands a temp config dir holding apps.
func configEnv(t *testing.T, apps ...App) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("APPDATA", root)         // os.UserConfigDir on Windows
	t.Setenv("XDG_CONFIG_HOME", root) // on Linux
	t.Setenv("HOME", root)            // and on macOS
	if err := SaveConfig(&Config{DownloadDir: filepath.Join(root, "downloads"), Apps: apps}); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
}

// captureOutput runs fn with os.Stdout and os.Stderr on one pipe and returns
// what it printed.
func captureOutput(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	prevOut, prevErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = w, w
	defer func() { os.Stdout, os.Stderr = prevOut, prevErr }()
	out := make(chan string)
	go func() {
		b, _ := io.ReadAll(r)
		out <- string(b)
	}()
	fnErr := fn()
	w.Close()
	return <-out, fnErr
}

// A check the interrupt ends over real HTTP is listed as not checked, its
// state stays as it was, and cmdCheck returns the interrupt.
func TestCmdCheck_Interrupt(t *testing.T) {
	ctx, stop, kill := newInterruptContext()
	defer kill()
	srv := newDownloadServer(t, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		stop()
		<-r.Context().Done()
	}))
	prev := checkTransport
	checkTransport = srv.Client().Transport
	t.Cleanup(func() { checkTransport = prev })
	configEnv(t, App{
		Name:    "app",
		Enabled: true,
		Checker: CheckerConfig{Type: "html", URL: srv.URL + "/", VersionRegex: `version (\d+)`},
		Local:   LocalConfig{Type: "none"},
	})
	state := State{"app": {InstalledVersion: "0.9"}}
	if err := SaveState(state); err != nil {
		t.Fatal(err)
	}

	out, err := captureOutput(t, func() error { return cmdCheck(ctx, nil) })

	if !errors.Is(err, context.Canceled) {
		t.Errorf("cmdCheck = %v, want context.Canceled", err)
	}
	if !strings.Contains(out, "NOT CHECKED (1, interrupted)") || !strings.Contains(out, "[STOP] app") {
		t.Errorf("output doesn't list app as not checked:\n%s", out)
	}
	if strings.Contains(out, "ERRORS") {
		t.Errorf("the interrupt was reported as an error:\n%s", out)
	}
	got, err := LoadState()
	if err != nil {
		t.Fatal(err)
	}
	if st := got["app"]; st == nil || *st != (AppState{InstalledVersion: "0.9"}) {
		t.Errorf("state = %+v, want it untouched", st)
	}
}

// installApp runs install for "app" with p, returning what it printed.
func installApp(t *testing.T, ctx context.Context, p Prompter) (string, error) {
	t.Helper()
	return captureOutput(t, func() error { return install(ctx, "app", p) })
}

// downloads lists the files in the app's download dir.
func downloads(t *testing.T) []string {
	t.Helper()
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	dir, err := cfg.DefaultDownloadDir()
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(filepath.Join(dir, "app"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// Ctrl+C at a prompt stops install there, even when it lands with a yes:
// nothing after that prompt happens.
func TestInstall_InterruptAtPrompt(t *testing.T) {
	cases := []struct {
		name      string
		answers   []string
		at        int
		wantFiles string // the download dir, sorted
	}{
		{"proceed", []string{"y"}, 0, ""},
		// A yes to run with Ctrl+C extracts nothing.
		{"run", []string{"y", "y"}, 1, "a.zip b.zip"},
		{"mark", []string{"y", "n", "y"}, 2, "a.zip b.zip"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			newInstallEnv(t, "none", serveAssets(false))
			ctx, stop, kill := newInterruptContext()
			defer kill()
			p := &stopAtPrompter{answers: tc.answers, at: tc.at, stop: stop}

			_, err := installApp(t, ctx, p)

			if !errors.Is(err, context.Canceled) {
				t.Errorf("install = %v, want context.Canceled", err)
			}
			if len(p.asked) != tc.at+1 {
				t.Errorf("asked %q, want %d questions", p.asked, tc.at+1)
			}
			if got := strings.Join(downloads(t), " "); got != tc.wantFiles {
				t.Errorf("download dir holds %q, want %q", got, tc.wantFiles)
			}
			if got := markedVersion(t); got != "" {
				t.Errorf("marked %q after an interrupt", got)
			}
		})
	}
}

// Ctrl+C during a download ends it, deletes its partial file and skips the
// remaining downloads and steps, listing what wasn't downloaded. The
// interrupted download isn't reported as failing.
func TestInstall_InterruptDuringDownload(t *testing.T) {
	ctx, stop, kill := newInterruptContext()
	defer kill()
	var bRequested atomic.Bool
	newInstallEnv(t, "none", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/b.zip" {
			bRequested.Store(true)
		}
		_, _ = w.Write([]byte("PK partial"))
		w.(http.Flusher).Flush()
		stop()
		<-r.Context().Done()
	})
	p := &stopAtPrompter{answers: []string{"y"}, at: -1}

	out, err := installApp(t, ctx, p)

	if !errors.Is(err, context.Canceled) {
		t.Errorf("install = %v, want context.Canceled", err)
	}
	if got := downloads(t); len(got) != 0 {
		t.Errorf("download dir holds %q, want nothing (no a.zip.part)", got)
	}
	if bRequested.Load() || strings.Contains(out, "Downloading b.zip") {
		t.Errorf("b.zip was started after the interrupt:\n%s", out)
	}
	if !strings.Contains(out, "Not downloaded: a.zip, b.zip") {
		t.Errorf("output doesn't list a.zip and b.zip as not downloaded:\n%s", out)
	}
	if strings.Contains(out, "Error downloading") {
		t.Errorf("the interrupt was reported as a failed download:\n%s", out)
	}
	if len(p.asked) != 1 {
		t.Errorf("asked %q after the interrupt", p.asked[1:])
	}
}

// Ctrl+C while a file is launched launches no more, and install returns the
// interrupt even with no mark prompt to come (the app has a detector).
func TestInstall_InterruptWhileLaunching(t *testing.T) {
	newInstallEnv(t, "exe", serveAssets(false))
	ctx, stop, kill := newInterruptContext()
	defer kill()
	var launched []string
	prev := launch
	launch = func(path, _ string) error {
		launched = append(launched, filepath.Base(path))
		stop()
		return nil
	}
	t.Cleanup(func() { launch = prev })
	p := &stopAtPrompter{answers: []string{"y", "y"}, at: -1}

	_, err := installApp(t, ctx, p)

	if !errors.Is(err, context.Canceled) {
		t.Errorf("install = %v, want context.Canceled", err)
	}
	if strings.Join(launched, " ") != "a.zip" {
		t.Errorf("launched %q, want a.zip alone", launched)
	}
}

// Every checker's requests carry ctx, so Ctrl+C ends them.
func TestCheckers_HonourCtx(t *testing.T) {
	srv := newPageServer(t, func(http.ResponseWriter, *http.Request) {})
	checker := NewChecker(&http.Client{Transport: hostTransport{srv}})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, c := range []CheckerConfig{
		{Type: "github", Repo: "o/r"},
		{Type: "html", URL: srv.URL + "/", VersionRegex: `(x)`},
		{Type: "http-header", URL: srv.URL + "/"},
		{Type: "sourceforge", Project: "p", VersionRegex: `(x)`},
	} {
		if _, err := checker.Check(ctx, App{Name: "app", Checker: c}); !errors.Is(err, context.Canceled) {
			t.Errorf("%s: Check = %v, want context.Canceled", c.Type, err)
		}
	}
}

// An interrupt exits 130 with its own message; other errors exit 1.
func TestExitCode(t *testing.T) {
	cases := []struct {
		err  error
		code int
		said string
	}{
		{nil, 0, ""},
		{fmt.Errorf("check app: %w", context.Canceled), 130, "\nInterrupted.\n"},
		{errors.New("boom"), 1, "Error: boom\n"},
	}
	for _, tc := range cases {
		var w strings.Builder
		if code := exitCode(&w, tc.err); code != tc.code || w.String() != tc.said {
			t.Errorf("exitCode(%v) = %d, said %q; want %d, %q", tc.err, code, w.String(), tc.code, tc.said)
		}
	}
}

// Ctrl+C during the wait before a retry ends the download at once, without
// retrying.
func TestDownloadAsset_InterruptDuringBackoff(t *testing.T) {
	ctx, stop, kill := newInterruptContext()
	defer kill()
	var calls atomic.Int32
	srv := newDownloadServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	start := time.Now()
	// Well after the 503 arrives, well before the retry.
	time.AfterFunc(retryBackoff/10, stop)

	_, err := downloadAsset(ctx, Asset{Name: "a.zip", URL: srv.URL + "/a.zip"}, t.TempDir(), "")

	if !errors.Is(err, context.Canceled) {
		t.Errorf("downloadAsset = %v, want context.Canceled", err)
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("%d requests, want 1", got)
	}
	if elapsed := time.Since(start); elapsed >= retryBackoff {
		t.Errorf("took %v, at least the %v backoff", elapsed, retryBackoff)
	}
}

// An update command owns the terminal: neither Ctrl+C kills it, install waits
// for it to end, then reports the interrupt, whether it succeeded or failed.
func TestInstall_UpdateCommandOutlivesInterrupt(t *testing.T) {
	for _, mode := range []string{"slow-update", "slow-fail"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			readyFile, doneFile := filepath.Join(dir, "ready"), filepath.Join(dir, "done")
			t.Setenv(helperEnv, mode)
			t.Setenv(readyEnv, readyFile)
			t.Setenv(doneEnv, doneFile)
			configEnv(t, App{Name: "app", Update: &UpdateConfig{Command: os.Args[0]}})
			ctx, stop, kill := newInterruptContext()
			defer kill()
			result := make(chan error, 1)
			go func() {
				_, err := installApp(t, ctx, &stopAtPrompter{answers: []string{"y"}, at: -1})
				result <- err
			}()
			waitForFile(t, readyFile)

			stop()
			kill()
			select {
			case err := <-result:
				if !errors.Is(err, context.Canceled) {
					t.Errorf("install = %v, want context.Canceled", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("install still running")
			}
			if _, err := os.Stat(doneFile); err != nil {
				t.Errorf("the update command didn't finish: %v", err)
			}
		})
	}
}
