package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// #256: a stray argument stops the run before it does anything, where main used
// to ignore it and every flag after it.
func TestMain_StrayArgument_Exits(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{".", "--dry-run"}, `Error: unexpected argument "--dry-run": cbz-fix takes one directory, quoted if it has spaces, after any flags.`},
		{[]string{"--check", "My", "Comics"}, `Error: unexpected argument "Comics": cbz-fix takes one directory, quoted if it has spaces, after any flags.`},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), os.Args[0], tc.args...)
			cmd.Dir = t.TempDir()
			cmd.Env = append(os.Environ(), helperEnv+"=main")
			out, err := cmd.CombinedOutput()
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
				t.Fatalf("err = %v; want exit status 1:\n%s", err, out)
			}
			if got := strings.TrimSpace(string(out)); got != tc.want {
				t.Errorf("output %q; want only %q", got, tc.want)
			}
		})
	}
}

// One directory after the flags is still the one processed.
func TestMain_DirectoryArgument(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.cbz"), []byte("Rar!\x1a\x07\x00"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "--check", dir)
	cmd.Dir = t.TempDir()
	cmd.Env = append(os.Environ(), helperEnv+"=main")
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 || !strings.Contains(string(out), "a.cbz") {
		t.Errorf("err = %v; want exit status 1 for a.cbz:\n%s", err, out)
	}
}
