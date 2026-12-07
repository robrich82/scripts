package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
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
		{
			name:  "check failed, then detector killed",
			check: func(func()) (*CheckResult, error) { return nil, errors.New("HTTP 404") },
			detect: func(stop func()) (string, error) {
				stop()
				return "", fmt.Errorf("exec tool: %w", context.Canceled)
			},
			wantErr:   true,
			wantState: AppState{InstalledVersion: "0.9"},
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

// closeSignalTransport closes closed[path] once the client closes the body of
// the response for path: the check is then done with it.
type closeSignalTransport struct {
	rt     http.RoundTripper
	closed map[string]chan struct{}
}

func (c closeSignalTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := c.rt.RoundTrip(req)
	if ch := c.closed[req.URL.Path]; ch != nil && err == nil {
		resp.Body = &signalBody{ReadCloser: resp.Body, ch: ch}
	}
	return resp, err
}

type signalBody struct {
	io.ReadCloser
	once sync.Once
	ch   chan struct{}
}

func (b *signalBody) Close() error {
	err := b.ReadCloser.Close()
	b.once.Do(func() { close(b.ch) })
	return err
}

// Over real HTTP, an interrupt lets cmdCheck save and report the apps it
// finished, report a real failure as an error, list the app it cut short as
// not checked with its state as it was, and return the interrupt.
func TestCmdCheck_Interrupt(t *testing.T) {
	ctx, stop, kill := newInterruptContext()
	defer kill()
	closed := map[string]chan struct{}{"/ok": make(chan struct{}), "/bad": make(chan struct{})}
	srv := newDownloadServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			fmt.Fprint(w, "version 2")
		case "/bad":
			http.NotFound(w, r)
		default:
			for _, ch := range []chan struct{}{closed["/ok"], closed["/bad"]} {
				select {
				case <-ch:
				case <-time.After(10 * time.Second):
					// cmdCheck reports the unfinished app; the asserts fail.
				}
			}
			stop()
			<-r.Context().Done()
		}
	}))
	prev := checkTransport
	checkTransport = closeSignalTransport{rt: srv.Client().Transport, closed: closed}
	t.Cleanup(func() { checkTransport = prev })
	app := func(name string) App {
		return App{
			Name:    name,
			Enabled: true,
			Checker: CheckerConfig{Type: "html", URL: srv.URL + "/" + name, VersionRegex: `version (\d+)`},
			Local:   LocalConfig{Type: "none"},
		}
	}
	configEnv(t, app("ok"), app("bad"), app("stop"))
	if err := SaveState(State{"stop": {InstalledVersion: "0.9"}}); err != nil {
		t.Fatal(err)
	}

	out, err := captureOutput(t, func() error { return cmdCheck(ctx, nil) })

	if !errors.Is(err, context.Canceled) {
		t.Errorf("cmdCheck = %v, want context.Canceled", err)
	}
	for _, want := range []string{"UPDATES AVAILABLE (1)", "[NEW]  ok", "ERRORS (1)", "[ERR]  bad", "NOT CHECKED (1, interrupted)", "[STOP] stop"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "[ERR]  stop") {
		t.Errorf("the interrupt was reported as an error:\n%s", out)
	}
	got, err := LoadState()
	if err != nil {
		t.Fatal(err)
	}
	if st := got["ok"]; st == nil || st.LatestVersion != "2" {
		t.Errorf("ok's state = %+v, want latest version 2 saved", st)
	}
	if st := got["stop"]; st == nil || *st != (AppState{InstalledVersion: "0.9"}) {
		t.Errorf("stop's state = %+v, want it untouched", st)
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

// Ctrl+C while a file is launched launches no more, skips the mark prompt and
// returns the interrupt, after naming what didn't run and reporting the
// failures, with or without a detector.
func TestInstall_InterruptWhileLaunching(t *testing.T) {
	for _, localType := range []string{"none", "exe"} {
		t.Run(localType, func(t *testing.T) {
			newInstallEnv(t, localType, serveAssets(false))
			ctx, stop, kill := newInterruptContext()
			defer kill()
			var launched []string
			prev := launch
			launch = func(path, _ string) error {
				launched = append(launched, filepath.Base(path))
				stop()
				return errors.New("bad archive")
			}
			t.Cleanup(func() { launch = prev })
			p := &stopAtPrompter{answers: []string{"y", "y", "y"}, at: -1}

			out, err := installApp(t, ctx, p)

			if !errors.Is(err, context.Canceled) {
				t.Errorf("install = %v, want context.Canceled", err)
			}
			if strings.Join(launched, " ") != "a.zip" {
				t.Errorf("launched %q, want a.zip alone", launched)
			}
			if len(p.asked) != 2 {
				t.Errorf("asked %q, want no mark prompt after the interrupt", p.asked)
			}
			for _, want := range []string{"Error opening a.zip: bad archive", "Not run or opened: b.zip", "Error: 1 of 2 files failed to run or extract: a.zip"} {
				if !strings.Contains(out, want) {
					t.Errorf("output lacks %q:\n%s", want, out)
				}
			}
			if got := markedVersion(t); got != "" {
				t.Errorf("marked %q after an interrupt", got)
			}
		})
	}
}

// A check that really fails as Ctrl+C lands is reported, and install still
// returns the interrupt.
func TestInstall_CheckFailsAsInterrupted(t *testing.T) {
	ctx, stop, kill := newInterruptContext()
	defer kill()
	srv := newDownloadServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "no version here")
	}))
	prev := checkTransport
	checkTransport = stopAfterTransport{rt: srv.Client().Transport, stop: stop}
	t.Cleanup(func() { checkTransport = prev })
	configEnv(t, App{
		Name:    "app",
		Checker: CheckerConfig{Type: "html", URL: srv.URL + "/", VersionRegex: `version (\d+\.\d+)`, AssetPatterns: []string{"*.zip"}},
	})

	out, err := installApp(t, ctx, &stopAtPrompter{at: -1})

	if !errors.Is(err, context.Canceled) {
		t.Errorf("install = %v, want context.Canceled", err)
	}
	if !strings.Contains(out, "Error: check app: ") {
		t.Errorf("output lacks the check's failure:\n%s", out)
	}
}

// Ctrl+C at the run prompt after a download failed still reports the failure.
func TestInstall_InterruptAfterDownloadFailed(t *testing.T) {
	newInstallEnv(t, "none", serveAssets(true))
	ctx, stop, kill := newInterruptContext()
	defer kill()
	p := &stopAtPrompter{answers: []string{"y", "y"}, at: 1, stop: stop}

	out, err := installApp(t, ctx, p)

	if !errors.Is(err, context.Canceled) {
		t.Errorf("install = %v, want context.Canceled", err)
	}
	if want := "Error: 1 of 2 assets failed to download: b.zip"; !strings.Contains(out, want) {
		t.Errorf("output lacks %q:\n%s", want, out)
	}
}

// Ctrl+C while install checks for the latest version stops it before it says
// what it found.
func TestInstall_InterruptDuringCheck(t *testing.T) {
	ctx, stop, kill := newInterruptContext()
	defer kill()
	srv := newDownloadServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		stop()
		fmt.Fprint(w, `version 1.0 <a href="/a.zip">a</a>`)
	}))
	prev := checkTransport
	checkTransport = srv.Client().Transport
	t.Cleanup(func() { checkTransport = prev })
	configEnv(t, App{
		Name:    "app",
		Checker: CheckerConfig{Type: "html", URL: srv.URL + "/", VersionRegex: `version (\d+\.\d+)`, AssetPatterns: []string{"*.zip"}},
	})
	p := &stopAtPrompter{answers: []string{"y"}, at: -1}

	out, err := installApp(t, ctx, p)

	if !errors.Is(err, context.Canceled) {
		t.Errorf("install = %v, want context.Canceled", err)
	}
	if strings.Contains(out, "Latest version") || strings.Contains(out, "Error:") || len(p.asked) != 0 {
		t.Errorf("install went on after the interrupt (asked %q):\n%s", p.asked, out)
	}
}

// fileErr is the error from stat'ing path: nil when it exists.
func fileErr(path string) error {
	_, err := os.Stat(path)
	return err
}

// appDownloadDir is where install saves app's downloads.
func appDownloadDir(t *testing.T) string {
	t.Helper()
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	dir, err := cfg.DefaultDownloadDir()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, "app")
}

// A partial download the interrupt couldn't delete is named with the reason,
// so the user can remove it. The delete is blocked by an open handle on
// Windows and by a read-only folder elsewhere.
func TestInstall_InterruptLeavesPart(t *testing.T) {
	if runtime.GOOS != "windows" && os.Geteuid() == 0 {
		t.Skip("root can delete from a read-only folder")
	}
	ctx, stop, kill := newInterruptContext()
	defer kill()
	var part string
	var blocked atomic.Pointer[func()] // undoes the block
	newInstallEnv(t, "none", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("PK partial"))
		w.(http.Flusher).Flush()
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if f, err := os.Open(part); err == nil {
				undo := func() { _ = f.Close() }
				if runtime.GOOS != "windows" {
					dir := filepath.Dir(part)
					_ = os.Chmod(dir, 0o500)
					undo = func() { _ = f.Close(); _ = os.Chmod(dir, 0o700) }
				}
				blocked.Store(&undo)
				break
			}
		}
		stop()
		<-r.Context().Done()
	})
	part = filepath.Join(appDownloadDir(t), "a.zip.part")

	out, err := installApp(t, ctx, &stopAtPrompter{answers: []string{"y"}, at: -1})

	undo := blocked.Load()
	if undo == nil {
		t.Fatalf("the .part never appeared:\n%s", out)
	}
	(*undo)() // before t.TempDir's cleanup deletes it
	if !errors.Is(err, context.Canceled) {
		t.Errorf("install = %v, want context.Canceled", err)
	}
	if !strings.Contains(out, "Could not delete the partial download "+part+": ") || strings.Contains(out, "remove "+part) {
		t.Errorf("output doesn't name the leftover %s and why:\n%s", part, out)
	}
}

// A .part a failed attempt couldn't delete is still named when Ctrl+C lands
// in the backoff before the next attempt.
func TestInstall_InterruptInBackoffLeavesPart(t *testing.T) {
	if runtime.GOOS != "windows" && os.Geteuid() == 0 {
		t.Skip("root can rename and delete in a read-only folder")
	}
	ctx, stop, kill := newInterruptContext()
	defer kill()
	var part string
	var blocked atomic.Pointer[func()] // undoes the block
	newInstallEnv(t, "none", func(w http.ResponseWriter, _ *http.Request) {
		if blocked.Load() != nil {
			return // no second attempt is expected
		}
		_, _ = w.Write([]byte("PK partial"))
		w.(http.Flusher).Flush()
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if f, err := os.Open(part); err == nil {
				undo := func() { _ = f.Close() }
				if runtime.GOOS != "windows" {
					dir := filepath.Dir(part)
					_ = os.Chmod(dir, 0o500)
					undo = func() { _ = f.Close(); _ = os.Chmod(dir, 0o700) }
				}
				blocked.Store(&undo)
				break
			}
		}
		go func() {
			time.Sleep(retryBackoff / 6) // into the backoff
			stop()
		}()
	})
	part = filepath.Join(appDownloadDir(t), "a.zip.part")

	out, err := installApp(t, ctx, &stopAtPrompter{answers: []string{"y"}, at: -1})

	undo := blocked.Load()
	if undo == nil {
		t.Fatalf("the .part never appeared:\n%s", out)
	}
	(*undo)() // before t.TempDir's cleanup deletes it
	if !errors.Is(err, context.Canceled) {
		t.Errorf("install = %v, want context.Canceled", err)
	}
	if !strings.Contains(out, "retrying in") || strings.Count(out, "Could not delete the partial download "+part+": ") != 1 || strings.Contains(out, "remove "+part) {
		t.Errorf("output doesn't show the backoff and name the leftover %s:\n%s", part, out)
	}
}

// A .part an earlier run left isn't reported when this run's download was
// cut short before it wrote anything.
func TestInstall_InterruptKeepsStalePartQuiet(t *testing.T) {
	ctx, stop, kill := newInterruptContext()
	defer kill()
	newInstallEnv(t, "none", func(_ http.ResponseWriter, r *http.Request) {
		stop()
		<-r.Context().Done()
	})
	dir := appDownloadDir(t)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.zip.part"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}

	out, err := installApp(t, ctx, &stopAtPrompter{answers: []string{"y"}, at: -1})

	if !errors.Is(err, context.Canceled) {
		t.Errorf("install = %v, want context.Canceled", err)
	}
	if strings.Contains(out, "Could not delete") {
		t.Errorf("a stale .part was reported as this run's:\n%s", out)
	}
	if fileErr(filepath.Join(dir, "a.zip.part")) != nil {
		t.Error("the stale .part is gone: the download got as far as writing")
	}
}

// stopAfterTransport reads each whole response, then fires stop: the Ctrl+C
// lands just after the check has its answer, whether it then succeeds or fails.
type stopAfterTransport struct {
	rt   http.RoundTripper
	stop func()
}

func (s stopAfterTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := s.rt.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		return nil, err
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	s.stop()
	return resp, nil
}

// A Ctrl+C that lands after a successful check stops the install before it
// reports the version or asks anything.
func TestInstall_InterruptAfterCheck(t *testing.T) {
	ctx, stop, kill := newInterruptContext()
	defer kill()
	srv := newDownloadServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `version 1.0 <a href="/a.zip">a</a>`)
	}))
	prev := checkTransport
	checkTransport = stopAfterTransport{rt: srv.Client().Transport, stop: stop}
	t.Cleanup(func() { checkTransport = prev })
	configEnv(t, App{
		Name:    "app",
		Checker: CheckerConfig{Type: "html", URL: srv.URL + "/", VersionRegex: `version (\d+\.\d+)`, AssetPatterns: []string{"*.zip"}},
	})
	p := &stopAtPrompter{answers: []string{"y"}, at: -1}

	out, err := installApp(t, ctx, p)

	if !errors.Is(err, context.Canceled) {
		t.Errorf("install = %v, want context.Canceled", err)
	}
	if strings.Contains(out, "Latest version") || strings.Contains(out, "Error:") || len(p.asked) != 0 {
		t.Errorf("install went on after the interrupt (asked %q):\n%s", p.asked, out)
	}
}

// Without an interrupt, an update command runs only on a yes, and its
// failure is an error.
func TestInstall_UpdateCommand(t *testing.T) {
	cases := []struct {
		mode, answer string
		wantRun      bool
		wantErr      string
	}{
		{"ready", "y", true, ""},
		{"fail", "y", true, "update command failed"},
		{"ready", "n", false, ""},
		{"ready", "", false, ""}, // no answer: input ended
	}
	for _, tc := range cases {
		t.Run(tc.mode+"-"+tc.answer, func(t *testing.T) {
			readyFile := filepath.Join(t.TempDir(), "ready")
			t.Setenv(helperEnv, tc.mode)
			t.Setenv(readyEnv, readyFile)
			configEnv(t, App{Name: "app", Update: &UpdateConfig{Command: os.Args[0]}})
			var answers []string
			if tc.answer != "" {
				answers = []string{tc.answer}
			}

			_, err := installApp(t, t.Context(), &stopAtPrompter{answers: answers, at: -1})

			if (err == nil) != (tc.wantErr == "") || (err != nil && !strings.Contains(err.Error(), tc.wantErr)) {
				t.Errorf("install = %v, want error %q", err, tc.wantErr)
			}
			if errors.Is(err, context.Canceled) {
				t.Errorf("a failure without an interrupt was reported as one: %v", err)
			}
			if ran := fileErr(readyFile) == nil; ran != tc.wantRun {
				t.Errorf("command ran: %v, want %v", ran, tc.wantRun)
			}
		})
	}
}

// An update command the same Ctrl+C ends can exit, failing or not, before
// sw-update hears of it; install still reports the interrupt, after printing
// any failure.
func TestInstall_UpdateCommandEndsFirst(t *testing.T) {
	for _, mode := range []string{"fail", "ready"} {
		t.Run(mode, func(t *testing.T) {
			readyFile := filepath.Join(t.TempDir(), "ready")
			t.Setenv(helperEnv, mode)
			t.Setenv(readyEnv, readyFile)
			configEnv(t, App{Name: "app", Update: &UpdateConfig{Command: os.Args[0]}})
			ctx, stop, kill := newInterruptContext()
			defer kill()
			go func() {
				for fileErr(readyFile) != nil {
					time.Sleep(5 * time.Millisecond)
				}
				time.Sleep(eofGrace / 5)
				stop()
			}()

			out, err := installApp(t, ctx, &stopAtPrompter{answers: []string{"y"}, at: -1})

			if !errors.Is(err, context.Canceled) {
				t.Errorf("install = %v, want context.Canceled", err)
			}
			if failed := strings.Contains(out, "Update command failed:"); failed != (mode == "fail") {
				t.Errorf("failure printed: %v, want %v:\n%s", failed, mode == "fail", out)
			}
		})
	}
}

// Ctrl+C at the update prompt runs nothing, even when it lands with a yes.
func TestInstall_InterruptAtUpdatePrompt(t *testing.T) {
	readyFile := filepath.Join(t.TempDir(), "ready")
	t.Setenv(helperEnv, "ready")
	t.Setenv(readyEnv, readyFile)
	configEnv(t, App{Name: "app", Update: &UpdateConfig{Command: os.Args[0]}})
	ctx, stop, kill := newInterruptContext()
	defer kill()

	_, err := installApp(t, ctx, &stopAtPrompter{answers: []string{"y"}, at: 0, stop: stop})

	if !errors.Is(err, context.Canceled) {
		t.Errorf("install = %v, want context.Canceled", err)
	}
	if fileErr(readyFile) == nil {
		t.Error("the update command ran after the interrupt")
	}
}

// confirm treats an input error as no, whatever the default.
func TestConfirm_ReadError(t *testing.T) {
	p := &failingPrompter{err: errors.New("read failed")}
	if got, err := confirm(t.Context(), p, "Q?", true); got || err != nil {
		t.Errorf("confirm = %v, %v; want false, nil", got, err)
	}
}

// failingPrompter fails every Ask with err.
type failingPrompter struct{ err error }

func (p *failingPrompter) Ask(string) (string, error) { return "", p.err }

// A killed exe detector returns promptly even when a grandchild it started
// holds its output open. On Windows the kill doesn't reach the grandchild, so
// only killWaitDelay ends the wait; on Unix the group kill takes it too.
func TestDetectViaExe_KilledWrapper(t *testing.T) {
	dir := t.TempDir()
	readyFile, pidFile := filepath.Join(dir, "ready"), filepath.Join(dir, "pid")
	t.Setenv(helperEnv, "wrapper")
	t.Setenv(readyEnv, readyFile)
	t.Setenv(pidEnv, pidFile)
	t.Cleanup(func() {
		b, err := os.ReadFile(pidFile)
		if err != nil {
			return
		}
		pid, _ := strconv.Atoi(string(b))
		if p, err := os.FindProcess(pid); err == nil {
			_ = p.Kill()
		}
	})
	ctx, stop, kill := newInterruptContext()
	defer kill()
	result := make(chan error, 1)
	go func() {
		_, err := detectViaExe(ctx, LocalConfig{Path: os.Args[0], VersionRegex: `(ready)`})
		result <- err
	}()
	waitForFile(t, readyFile)

	stop()
	kill()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("detectViaExe = %v, want context.Canceled", err)
		}
	case <-time.After(killWaitDelay + 5*time.Second):
		t.Fatal("still waiting on the grandchild's output after the kill")
	}
}

// Without a kill, an exe detector waits for all of its output, even what a
// launcher's child prints after the launcher exits.
func TestDetectViaExe_Launcher(t *testing.T) {
	t.Setenv(helperEnv, "launcher")
	got, err := detectViaExe(t.Context(), LocalConfig{Path: os.Args[0], VersionRegex: `v(\S+)`})
	if err != nil || got != "1.2.3" {
		t.Errorf("detectViaExe = %q, %v; want 1.2.3", got, err)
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
		// Once the 503 is on its way, well before the retry.
		time.AfterFunc(retryBackoff/10, stop)
	}))
	start := time.Now()

	out, err := captureOutput(t, func() error {
		_, err := downloadAsset(ctx, Asset{Name: "a.zip", URL: srv.URL + "/a.zip"}, t.TempDir(), "")
		return err
	})

	if !errors.Is(err, context.Canceled) {
		t.Errorf("downloadAsset = %v, want context.Canceled", err)
	}
	if !strings.Contains(out, "retrying in") {
		t.Errorf("never reached the backoff:\n%s", out)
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
			type outcome struct {
				out string
				err error
			}
			result := make(chan outcome, 1)
			go func() {
				out, err := installApp(t, ctx, &stopAtPrompter{answers: []string{"y"}, at: -1})
				result <- outcome{out, err}
			}()
			waitForFile(t, readyFile)

			stop()
			kill()
			select {
			case got := <-result:
				if !errors.Is(got.err, context.Canceled) {
					t.Errorf("install = %v, want context.Canceled", got.err)
				}
				if failed := strings.Contains(got.out, "Update command failed: exit status 1"); failed != (mode == "slow-fail") {
					t.Errorf("failure reported: %v, want %v:\n%s", failed, mode == "slow-fail", got.out)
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
