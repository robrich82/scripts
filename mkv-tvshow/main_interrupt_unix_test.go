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
	"syscall"
	"testing"
	"time"
)

// A real Ctrl+C during a file: mkv-tvshow finishes it, leaves the next one,
// heads its summary INTERRUPTED and exits 130.
func TestMain_DebandOnlyCtrlC(t *testing.T) {
	if signal.Ignored(os.Interrupt) {
		t.Skip("SIGINT is ignored here, so the child would ignore it too")
	}
	dir := showLibrary(t, "A", "A - S01E01.mkv", "A - S01E02.mkv")
	cfgHome, bin := t.TempDir(), t.TempDir()
	write := func(path, body string, mode os.FileMode) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(cfgHome, "mkv-tvshow", "manual_data.json"), `{"A": {"deband": true}}`, 0o644)
	readyFile := filepath.Join(bin, "ready")
	write(filepath.Join(bin, "mkvextract"), "#!/bin/sh\n: > '"+readyFile+"'\nsleep 1\n", 0o755)
	write(filepath.Join(bin, "mkvpropedit"), "#!/bin/sh\nexit 0\n", 0o755)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRunMainHelper$", "--", "--deband-only")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "MKV_TVSHOW_RUN_MAIN=1", "XDG_CONFIG_HOME="+cfgHome, "HOME="+cfgHome,
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(readyFile); err == nil {
			break
		}
		if ctx.Err() != nil {
			_ = cmd.Wait()
			t.Fatalf("mkvextract never started:\n%s", out.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	err := cmd.Wait()
	exitErr, ok := errors.AsType[*exec.ExitError](err)
	if !ok || exitErr.ExitCode() != 130 {
		t.Errorf("err = %v; want exit status 130", err)
	}
	if want := "INTERRUPTED. Updated: 1  Failed: 0  Not reached: 1"; !strings.Contains(out.String(), want) {
		t.Errorf("output lacks %q:\n%s", want, out.String())
	}
}
