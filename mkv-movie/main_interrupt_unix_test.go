//go:build unix

package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// syncBuffer is a strings.Builder a test can read while a command writes to it.
type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func writeTestFile(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

// signalMain runs mkv-movie in dir with the config home cfgHome, sends it sig
// once ready says it has got far enough, and returns its exit code and output.
// Its stdin stays open, so only the signal can end a prompt.
func signalMain(t *testing.T, sig syscall.Signal, dir, cfgHome string, env, args []string, ready func(out string) bool) (code int, out string) {
	t.Helper()
	if signal.Ignored(sig) {
		t.Skip("the signal is ignored here, so the child would ignore it too")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], append([]string{"-test.run=^TestRunMainHelper$", "--"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "MKV_MOVIE_RUN_MAIN=1", "XDG_CONFIG_HOME="+cfgHome, "HOME="+cfgHome,
		"TMDB_API_KEY=x", "PLEX_URL=", "PLEX_TOKEN=", "PLEX_ALT_TOKEN=", "PLEX_ALT2_TOKEN=")
	cmd.Env = append(cmd.Env, env...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stdin.Close() }()
	buf := &syncBuffer{}
	cmd.Stdout, cmd.Stderr = buf, buf
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for !ready(buf.String()) {
		if ctx.Err() != nil {
			_ = cmd.Wait()
			t.Fatalf("mkv-movie never got ready for the signal:\n%s", buf.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := cmd.Process.Signal(sig); err != nil {
		t.Fatal(err)
	}
	err = cmd.Wait()
	if err == nil {
		return 0, buf.String()
	}
	exitErr, ok := errors.AsType[*exec.ExitError](err)
	if !ok {
		t.Fatalf("err = %v; output:\n%s", err, buf.String())
	}
	return exitErr.ExitCode(), buf.String() // -1 when a signal ended it
}

// loseCache makes every later save of cfgHome's rating cache fail: a save can't
// replace a directory.
func loseCache(t *testing.T, cfgHome string) {
	t.Helper()
	path := filepath.Join(cfgHome, "mkv-movie", "movie_rating_cache.json")
	if err := errors.Join(os.RemoveAll(path), os.Mkdir(path, 0o755)); err != nil {
		t.Fatal(err)
	}
}

// slowServer answers every request with body after half a second. asked reports
// whether the first has arrived.
func slowServer(t *testing.T, body string) (url string, asked func(string) bool) {
	t.Helper()
	first := make(chan struct{})
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		once.Do(func() { close(first) })
		time.Sleep(500 * time.Millisecond)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func(string) bool {
		select {
		case <-first:
			return true
		default:
			return false
		}
	}
}

// A real Ctrl+C during a file: mkv-movie finishes it, leaves the next one,
// heads its summary INTERRUPTED and exits 130.
func TestMain_DebandOnlyCtrlC(t *testing.T) {
	dir, cfgHome, bin := t.TempDir(), t.TempDir(), t.TempDir()
	writeMovieFile(t, dir, "A (2001).mkv")
	writeMovieFile(t, dir, "B (2001).mkv")
	writeTestFile(t, filepath.Join(cfgHome, "mkv-movie", "manual_data.json"), `{"A (2001)": {"deband": true}, "B (2001)": {"deband": true}}`, 0o644)
	readyFile := filepath.Join(bin, "ready")
	writeTestFile(t, filepath.Join(bin, "mkvextract"), "#!/bin/sh\n: > '"+readyFile+"'\nsleep 1\n", 0o755)
	writeTestFile(t, filepath.Join(bin, "mkvpropedit"), "#!/bin/sh\nexit 0\n", 0o755)

	env := []string{"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH")}
	code, out := signalMain(t, syscall.SIGINT, dir, cfgHome, env, []string{"--deband-only"}, func(string) bool {
		_, err := os.Stat(readyFile)
		return err == nil
	})
	if want := "INTERRUPTED. Updated: 1  Failed: 0  Not reached: 1"; code != 130 || !strings.Contains(out, want) {
		t.Errorf("exit code %d; want 130 and %q:\n%s", code, want, out)
	}
}

// A real Ctrl+C at a prompt ends it. The run exits 130, or 1 when the cache
// couldn't be saved.
func TestMain_CtrlCAtPrompt(t *testing.T) {
	tmdbURL, _ := slowServer(t, `{"results": []}`)
	for _, tc := range []struct {
		name, want string
		args       []string
		lost       bool
		code       int
	}{
		{"main", "INTERRUPTED. Updated: 0  Skipped: 0  Skipped (old): 0  Errors: 0  Not reached: 2\n", []string{"--all"}, false, 130},
		{"main, save lost", "INTERRUPTED. Updated: 0  Skipped: 0  Skipped (old): 0  Errors: 0  Not reached: 2\n", []string{"--all"}, true, 1},
		{"ratings-only", "INTERRUPTED. Updated: 0  Skipped: 0  Errors: 0  Not reached: 2\n", []string{"--ratings-only"}, false, 130},
		{"ratings-only, save lost", "INTERRUPTED. Updated: 0  Skipped: 0  Errors: 0  Not reached: 2\n", []string{"--ratings-only"}, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, cfgHome, bin := t.TempDir(), t.TempDir(), t.TempDir()
			writeMovieFile(t, dir, "A (2001).mkv")
			writeMovieFile(t, dir, "B (2001).mkv")
			for _, tool := range []string{"mkvextract", "mkvpropedit"} { // --ratings-only needs them, or Plex
				writeTestFile(t, filepath.Join(bin, tool), "#!/bin/sh\nexit 0\n", 0o755)
			}
			env := []string{"MKV_MOVIE_TEST_TMDB=" + tmdbURL, "PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH")}
			code, out := signalMain(t, syscall.SIGINT, dir, cfgHome, env, tc.args, func(out string) bool {
				if !strings.Contains(out, "blank to skip: ") {
					return false
				}
				if tc.lost {
					loseCache(t, cfgHome)
				}
				return true
			})
			if code != tc.code || !strings.Contains(out, tc.want) {
				t.Errorf("exit code %d; want %d and %q:\n%s", code, tc.code, tc.want, out)
			}
			if got := strings.Contains(out, "The rating cache was never saved"); got != tc.lost {
				t.Errorf("output reports a lost save = %v; want %v:\n%s", got, tc.lost, out)
			}
		})
	}
}

// A Ctrl+C while Plex is asked to refresh lets that finish, and SIGTERM
// abandons it. Neither starts on the files.
func TestMain_InterruptedRefresh(t *testing.T) {
	for sig, stopped := range map[syscall.Signal]bool{syscall.SIGINT: false, syscall.SIGTERM: true} {
		t.Run(sig.String(), func(t *testing.T) {
			url, asked := slowServer(t, "{}")
			dir := t.TempDir()
			writeMovieFile(t, dir, "A (2001).mkv")
			code, out := signalMain(t, sig, dir, t.TempDir(), []string{"PLEX_URL=" + url, "PLEX_TOKEN=x"}, []string{"--all"}, asked)
			if code != 130 || !strings.Contains(out, "INTERRUPTED. Updated: 0") {
				t.Errorf("exit code %d; want 130:\n%s", code, out)
			}
			if got := strings.Contains(out, "[STOP] Plex: libraries not refreshed."); got != stopped || strings.Contains(out, "[!]") {
				t.Errorf("refresh reported as stopped = %v; want %v, and no failure:\n%s", got, stopped, out)
			}
		})
	}
}

// --language-only exits 1 when its last save was lost, with no interrupt.
func TestMain_LanguageOnlyLostSave(t *testing.T) {
	url, asked := slowServer(t, "{}")
	cfgHome := t.TempDir()
	cfg := filepath.Join(cfgHome, "mkv-movie")
	writeTestFile(t, filepath.Join(cfg, "movie_rating_cache.json"), `{"movies": {}, "tmdb_ids": {"A:2001": "1"}, "files": {"/x/A (2001).mkv": "1"}}`, 0o644)
	writeTestFile(t, filepath.Join(cfg, "manual_data.json"), `{"A (2001)": {"language": "ja"}}`, 0o644)
	env := []string{"PLEX_URL=" + url, "PLEX_TOKEN=x", "MKV_MOVIE_TEST_TMDB=" + url}
	none := syscall.Signal(0) // only checks the child is running
	code, out := signalMain(t, none, t.TempDir(), cfgHome, env, []string{"--language-only"}, func(out string) bool {
		if !asked(out) {
			return false
		}
		loseCache(t, cfgHome)
		return true
	})
	if code != 1 || !strings.Contains(out, "Done. Updated: ") || !strings.Contains(out, "are lost") {
		t.Errorf("exit code %d; want 1 with the loss reported:\n%s", code, out)
	}
}

// slowCache makes cfgHome's rating cache one that takes half a second to load.
// loading reports whether that has begun.
func slowCache(t *testing.T, cfgHome string) (loading func(string) bool) {
	t.Helper()
	cache := filepath.Join(cfgHome, "mkv-movie", "movie_rating_cache.json")
	if err := os.MkdirAll(filepath.Dir(cache), 0o755); err != nil {
		t.Fatal(err)
	}
	// Reading a FIFO waits until it is written to and closed.
	if err := syscall.Mkfifo(cache, 0o644); err != nil {
		t.Fatal(err)
	}
	return func(string) bool {
		f, err := os.OpenFile(cache, os.O_WRONLY|syscall.O_NONBLOCK, 0) // fails until it's being read
		if err != nil {
			return false
		}
		time.AfterFunc(500*time.Millisecond, func() { _, _ = f.WriteString("{}"); _ = f.Close() })
		return true
	}
}

// A real Ctrl+C ends --clean and --reset-rating at once.
func TestMain_CtrlCEndsOfflineModes(t *testing.T) {
	for _, args := range [][]string{{"--clean"}, {"--reset-rating", "A"}} {
		t.Run(args[0], func(t *testing.T) {
			cfgHome := t.TempDir()
			if code, out := signalMain(t, syscall.SIGINT, t.TempDir(), cfgHome, nil, args, slowCache(t, cfgHome)); code != -1 {
				t.Errorf("exit code %d; want the signal to end it:\n%s", code, out)
			}
		})
	}
}

// A real Ctrl+C ends --clear-history's prompt, and its wait for plex.tv's rate
// limit, without deleting anything.
func TestMain_ClearHistoryCtrlC(t *testing.T) {
	for name, at := range map[string]string{"prompt": "[y/N]: ", "rate limit": "plex.tv rate limit: waiting"} {
		t.Run(name, func(t *testing.T) {
			pms := &fakePMS{t: t, accounts: []plexAccount{{ID: 1, Name: "QuienNZ"}}, history: heatPlays(1)}
			tv := newFakePlexTV(t)
			if name == "rate limit" {
				tv.historyRateLimits = 1 // the wait is longer than signalMain's
			}
			env := []string{"PLEX_URL=" + pms.serve().URL, "PLEX_TOKEN=" + secretToken, "MKV_MOVIE_TEST_PLEXTV=" + tv.serve().URL}
			code, out := signalMain(t, syscall.SIGINT, t.TempDir(), t.TempDir(), env, []string{"--clear-history", "Heat"},
				func(out string) bool { return strings.Contains(out, at) })
			if code != 130 || !strings.Contains(out, "INTERRUPTED. Nothing was deleted.") || len(pms.deleted) != 0 {
				t.Errorf("exit code %d, deleted %v; want 130 after none:\n%s", code, pms.deleted, out)
			}
		})
	}
}

// A real Ctrl+C while a normal run loads its cache: Plex isn't asked to
// refresh its libraries.
func TestMain_CtrlCWhileLoading(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
	defer srv.Close()
	dir, cfgHome := t.TempDir(), t.TempDir()
	writeMovieFile(t, dir, "A (2001).mkv")
	env := []string{"PLEX_URL=" + srv.URL, "PLEX_TOKEN=x"}
	code, out := signalMain(t, syscall.SIGINT, dir, cfgHome, env, []string{"--all"}, slowCache(t, cfgHome))
	if code != 130 || requests.Load() != 0 || !strings.Contains(out, "INTERRUPTED.") {
		t.Errorf("exit code %d after %d Plex requests; want 130 after none:\n%s", code, requests.Load(), out)
	}
}

// A real Ctrl+C in each one-shot mode that prompts or uses the network ends it
// with what it left and exit code 130, or 1 when the cache's save was lost.
func TestMain_ModesCtrlC(t *testing.T) {
	plexURL, plexAsked := slowServer(t, `{"MediaContainer": {"Account": [{"id": 1, "name": "Owner"}]}}`)
	langURL, langAsked := slowServer(t, "{}")
	lostURL, lostAsked := slowServer(t, "{}")
	for _, tc := range []struct {
		name  string
		args  []string
		url   string // Plex's and TMDB's
		ready func(string) bool
		want  string
		lost  bool
	}{
		{"set-rating", []string{"--set-rating", "R16"}, "", func(out string) bool { return strings.Contains(out, "[y/N]: ") }, "INTERRUPTED. No rating was set.", false},
		{"language-only", []string{"--language-only"}, langURL, langAsked, "INTERRUPTED. Updated: 0  Skipped: 1  Errors: 0  Not reached: 1\n", false},
		{"language-only, save lost", []string{"--language-only"}, lostURL, lostAsked, "INTERRUPTED. Updated: 0  Skipped: 1  Errors: 0  Not reached: 1\n", true},
		{"clear-history", []string{"--clear-history", "A"}, plexURL, plexAsked, "INTERRUPTED. Nothing was deleted.", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, cfgHome := t.TempDir(), t.TempDir()
			writeMovieFile(t, dir, "A (2001).mkv")
			cfg := filepath.Join(cfgHome, "mkv-movie")
			writeTestFile(t, filepath.Join(cfg, "movie_rating_cache.json"),
				`{"movies": {}, "tmdb_ids": {"A:2001": "1", "B:2001": "2"}, "files": {"/x/A (2001).mkv": "1", "/x/B (2001).mkv": "2"}}`, 0o644)
			writeTestFile(t, filepath.Join(cfg, "manual_data.json"), `{"A (2001)": {"language": "ja"}, "B (2001)": {"language": "ja"}}`, 0o644)
			ready, wantCode := tc.ready, 130
			if tc.lost {
				wantCode = 1
				ready = func(out string) bool {
					if !tc.ready(out) {
						return false
					}
					loseCache(t, cfgHome)
					return true
				}
			}
			env := []string{"PLEX_URL=" + tc.url, "PLEX_TOKEN=x", "MKV_MOVIE_TEST_TMDB=" + tc.url}
			code, out := signalMain(t, syscall.SIGINT, dir, cfgHome, env, tc.args, ready)
			if code != wantCode || !strings.Contains(out, tc.want) {
				t.Errorf("exit code %d; want %d and %q:\n%s", code, wantCode, tc.want, out)
			}
		})
	}
}
