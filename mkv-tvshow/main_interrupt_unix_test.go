//go:build unix

package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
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
