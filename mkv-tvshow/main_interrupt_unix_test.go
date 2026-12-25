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

// interruptMain runs mkv-tvshow in dir with the config home cfgHome, sends it a
// Ctrl+C once ready says it has got far enough, and returns its exit code and
// output. Its stdin stays open, so only the Ctrl+C can end a prompt.
func interruptMain(t *testing.T, dir, cfgHome string, env, args []string, ready func(out string) bool) (code int, out string) {
	t.Helper()
	if signal.Ignored(os.Interrupt) {
		t.Skip("SIGINT is ignored here, so the child would ignore it too")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], append([]string{"-test.run=^TestRunMainHelper$", "--"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "MKV_TVSHOW_RUN_MAIN=1", "XDG_CONFIG_HOME="+cfgHome, "HOME="+cfgHome)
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
			t.Fatalf("mkv-tvshow never got ready for the Ctrl+C:\n%s", buf.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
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

// A real Ctrl+C during a file: mkv-tvshow finishes it, leaves the next one,
// heads its summary INTERRUPTED and exits 130.
func TestMain_DebandOnlyCtrlC(t *testing.T) {
	dir := showLibrary(t, "A", "A - S01E01.mkv", "A - S01E02.mkv")
	cfgHome, bin := t.TempDir(), t.TempDir()
	writeTestFile(t, filepath.Join(cfgHome, "mkv-tvshow", "manual_data.json"), `{"A": {"deband": true}}`, 0o644)
	readyFile := filepath.Join(bin, "ready")
	writeTestFile(t, filepath.Join(bin, "mkvextract"), "#!/bin/sh\n: > '"+readyFile+"'\nsleep 1\n", 0o755)
	writeTestFile(t, filepath.Join(bin, "mkvpropedit"), "#!/bin/sh\nexit 0\n", 0o755)

	env := []string{"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH")}
	code, out := interruptMain(t, dir, cfgHome, env, []string{"--deband-only"}, func(string) bool {
		_, err := os.Stat(readyFile)
		return err == nil
	})
	if code != 130 {
		t.Errorf("exit code = %d; want 130", code)
	}
	if want := "INTERRUPTED. Updated: 1  Failed: 0  Not reached: 1"; !strings.Contains(out, want) {
		t.Errorf("output lacks %q:\n%s", want, out)
	}
}

// A real Ctrl+C at a main-pass prompt ends the prompt, and the file left goes
// on the retry list. It exits 130, or 1 when that list couldn't be saved.
func TestMain_CtrlCAtPrompt(t *testing.T) {
	for _, lostSave := range []bool{false, true} {
		name, wantCode := "saved", 130
		if lostSave {
			name, wantCode = "save lost", 1
		}
		t.Run(name, func(t *testing.T) {
			dir := showLibrary(t, "A", "A - S01E01.mkv")
			cfgHome := t.TempDir()
			cfg := filepath.Join(cfgHome, "mkv-tvshow")
			writeTestFile(t, filepath.Join(cfg, "show_cache.json"), `{"A": "1"}`, 0o644)
			retryPath := filepath.Join(cfg, "pending_dates.json")

			env := []string{"TMDB_API_KEY=x", "PLEX_URL=", "PLEX_TOKEN="}
			args := []string{"--prompt-each", "--cutoff-date", "2000-01-01"}
			code, out := interruptMain(t, dir, cfgHome, env, args, func(out string) bool {
				if !strings.Contains(out, "Process? [y/n]") {
					return false
				}
				if lostSave { // the list is loaded by now, and can't replace a directory
					if err := os.Mkdir(retryPath, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				return true
			})
			if code != wantCode {
				t.Errorf("exit code = %d; want %d", code, wantCode)
			}
			want := "INTERRUPTED. Success: 0  Failed: 0  Skipped (old): 0  Plex errors: 0  Not reached: 1"
			if lostSave {
				want += "\n"
			} else {
				want += " (queued for the next run)\n"
			}
			if !strings.Contains(out, want) {
				t.Errorf("output lacks %q:\n%s", want, out)
			}
			if got := strings.Contains(out, "Cache saves failed: 1"); got != lostSave {
				t.Errorf("output reports a lost save = %v; want %v:\n%s", got, lostSave, out)
			}
			if lostSave {
				return
			}
			retry, err := LoadRetryList(retryPath)
			if err != nil {
				t.Fatal(err)
			}
			if retry.Len() != 1 {
				t.Errorf("%d files on the retry list; want 1", retry.Len())
			}
		})
	}
}

// slowCache makes cfgHome's cache file name one that takes half a second to
// load. loading reports whether that has begun.
func slowCache(t *testing.T, cfgHome, name string) (loading func(string) bool) {
	t.Helper()
	cache := filepath.Join(cfgHome, "mkv-tvshow", name)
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
			if code, out := interruptMain(t, t.TempDir(), cfgHome, nil, args, slowCache(t, cfgHome, "show_cache.json")); code != -1 {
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
			pms := &fakePMS{t: t, accounts: []plexAccount{{ID: 1, Name: "QuienNZ"}}, history: blueyEpisodes(1)}
			tv := newFakePlexTV(t)
			if name == "rate limit" {
				tv.historyRateLimits = 1 // the wait is longer than interruptMain's
			}
			env := []string{"PLEX_URL=" + pms.serve().URL, "PLEX_TOKEN=" + secretToken, "MKV_TVSHOW_TEST_PLEXTV=" + tv.serve().URL}
			code, out := interruptMain(t, t.TempDir(), t.TempDir(), env, []string{"--clear-history", "Bluey"},
				func(out string) bool { return strings.Contains(out, at) })
			if code != 130 || !strings.Contains(out, "INTERRUPTED. Nothing was deleted.") || len(pms.deleted) != 0 {
				t.Errorf("exit code %d, deleted %v; want 130 after none:\n%s", code, pms.deleted, out)
			}
		})
	}
}

// A real Ctrl+C while a normal run loads its caches: Plex isn't asked to
// refresh its libraries.
func TestMain_CtrlCWhileLoading(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
	defer srv.Close()
	cfgHome := t.TempDir()
	env := []string{"TMDB_API_KEY=x", "PLEX_URL=" + srv.URL, "PLEX_TOKEN=x", "PLEX_ALT_TOKEN=", "PLEX_ALT2_TOKEN="}
	code, out := interruptMain(t, showLibrary(t, "A", "A - S01E01.mkv"), cfgHome, env, nil, slowCache(t, cfgHome, "rating_cache.json"))
	if code != 130 || requests.Load() != 0 || !strings.Contains(out, "INTERRUPTED.") {
		t.Errorf("exit code %d after %d Plex requests; want 130 after none:\n%s", code, requests.Load(), out)
	}
}

// A real Ctrl+C in each one-shot mode that prompts or uses the network ends it
// with what it left and exit code 130, or 1 when a cache save was lost, and
// changes nothing it asked about.
func TestMain_ModesCtrlC(t *testing.T) {
	// asked signals the first request, whose answer waits for the Ctrl+C.
	asked := func(status int, body string) (url string, ready func(string) bool) {
		first := make(chan struct{})
		var once sync.Once
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			once.Do(func() { close(first) })
			time.Sleep(500 * time.Millisecond)
			w.WriteHeader(status)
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
	prompted := func(prompt string) func(string) bool {
		return func(out string) bool { return strings.Contains(out, prompt) }
	}
	plexURL, plexAsked := asked(http.StatusOK, `{"MediaContainer": {"Account": [{"id": 1, "name": "Owner"}]}}`)
	langURL, langAsked := asked(http.StatusOK, "{}")
	lostURL, lostAsked := asked(http.StatusOK, "{}")
	// TMDB's address is fixed, so its requests go to a proxy that refuses them.
	proxyURL, tmdbAsked := asked(http.StatusBadGateway, "")

	for _, tc := range []struct {
		name  string
		args  []string
		env   []string
		ready func(string) bool
		want  string
		lost  string // a cache that can't be saved from the Ctrl+C on
	}{
		{"set-rating", []string{"--set-rating", "R16"}, nil, prompted("[y/N]: "), "INTERRUPTED. No rating was set.", ""},
		{"title-check", []string{"--title-check"}, nil, prompted("Rename? [y/n]: "), "INTERRUPTED.  Not reached: 1\n", ""},
		{"title-check save lost", []string{"--title-check"}, nil, prompted("Rename? [y/n]: "), "INTERRUPTED.  Not reached: 1\n", "title_cache.json"},
		{"missing", []string{"--missing"}, []string{"HTTPS_PROXY=" + proxyURL}, tmdbAsked, "INTERRUPTED.  Not reached: 1\n", ""},
		{"language-only", []string{"--language-only"}, []string{"PLEX_URL=" + langURL}, langAsked, "INTERRUPTED. Updated: 1  Skipped: 0  Errors: 0  Not reached: 1\n", ""},
		{"language-only save lost", []string{"--language-only"}, []string{"PLEX_URL=" + lostURL}, lostAsked, "INTERRUPTED. Updated: 1  Skipped: 0  Errors: 0  Not reached: 1\n", "rating_cache.json"},
		{"clear-history", []string{"--clear-history", "A"}, []string{"PLEX_URL=" + plexURL}, plexAsked, "INTERRUPTED. Nothing was deleted.", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := showLibrary(t, "A", "A - S01E01 - Old.mkv")
			if tc.name == "missing" {
				if err := os.Mkdir(filepath.Join(dir, "B"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			cfgHome := t.TempDir()
			cfg := filepath.Join(cfgHome, "mkv-tvshow")
			writeTestFile(t, filepath.Join(cfg, "show_cache.json"), `{"A": "1", "B": "2"}`, 0o644)
			writeTestFile(t, filepath.Join(cfg, "manual_data.json"),
				`{"A": {"language": "ja", "title_overrides": {"S01E01": "New"}}, "B": {"language": "ja"}}`, 0o644)
			writeTestFile(t, filepath.Join(cfg, "rating_cache.json"), `{"plex_keys": {"1": "10", "2": "20"}}`, 0o644)
			if tc.lost == "title_cache.json" { // S01E00 gets its title set, so there is one to save
				writeTestFile(t, filepath.Join(dir, "A", "A - S01E00 - New.mkv"), "", 0o644)
				writeTestFile(t, filepath.Join(cfg, "manual_data.json"), `{"A": {"title_overrides": {"S01E00": "New", "S01E01": "New"}}}`, 0o644)
				bin := t.TempDir()
				writeTestFile(t, filepath.Join(bin, "mkvpropedit"), "#!/bin/sh\nexit 0\n", 0o755)
				tc.env = append(tc.env, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			}
			ready, wantCode := tc.ready, 130
			if tc.lost != "" {
				wantCode = 1
				ready = func(out string) bool {
					if !tc.ready(out) {
						return false
					}
					path := filepath.Join(cfg, tc.lost) // loaded by now, and a save can't replace a directory
					if err := errors.Join(os.RemoveAll(path), os.Mkdir(path, 0o755)); err != nil {
						t.Fatal(err)
					}
					return true
				}
			}
			env := append([]string{"TMDB_API_KEY=x", "PLEX_URL=", "PLEX_TOKEN=x", "PLEX_ALT_TOKEN=", "PLEX_ALT2_TOKEN="}, tc.env...)
			code, out := interruptMain(t, dir, cfgHome, env, tc.args, ready)
			if code != wantCode || !strings.Contains(out, tc.want) {
				t.Errorf("exit code %d; want %d and %q:\n%s", code, wantCode, tc.want, out)
			}
			if _, err := os.Stat(filepath.Join(dir, "A", "A - S01E01 - Old.mkv")); err != nil {
				t.Error(err)
			}
		})
	}
}
