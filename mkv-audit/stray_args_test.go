package main

import (
	"errors"
	"os"
	"os/exec"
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
		{[]string{"foo", "--clean"}, `Error: unexpected argument "foo": mkv-audit takes only flags; quote a flag value that has spaces.`},
		{[]string{"--all", "foo"}, `Error: unexpected argument "foo": mkv-audit takes only flags; quote a flag value that has spaces.`},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			cfgHome := t.TempDir()
			cmd := exec.CommandContext(t.Context(), os.Args[0], tc.args...)
			cmd.Dir = t.TempDir()
			cmd.Env = append(os.Environ(), helperEnv+"=main", "PLEX_URL=", "PLEX_TOKEN=", "APPDATA="+cfgHome, "XDG_CONFIG_HOME="+cfgHome, "HOME="+cfgHome)
			out, err := cmd.CombinedOutput()
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
				t.Fatalf("err = %v; want exit status 1:\n%s", err, out)
			}
			if got := strings.TrimSpace(string(out)); got != tc.want {
				t.Errorf("output %q; want only %q", got, tc.want)
			}
			if entries, err := os.ReadDir(cfgHome); err != nil || len(entries) > 0 {
				t.Errorf("config dir holds %v (err %v); want it untouched", entries, err)
			}
		})
	}
}

func TestMain_FlagsOnly_Runs(t *testing.T) {
	cfgHome := t.TempDir()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "--clean")
	cmd.Dir = t.TempDir()
	cmd.Env = append(os.Environ(), helperEnv+"=main", "PLEX_URL=", "PLEX_TOKEN=", "APPDATA="+cfgHome, "XDG_CONFIG_HOME="+cfgHome, "HOME="+cfgHome)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("--clean: %v\n%s", err, out)
	}
}
