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
		{[]string{"foo", "--clean"}, `Error: unexpected argument "foo": mkv-tvshow takes only flags; quote a flag value that has spaces.`},
		{[]string{"--all", "foo"}, `Error: unexpected argument "foo": mkv-tvshow takes only flags; quote a flag value that has spaces.`},
		{[]string{"--set-rating", "R16", "extra"}, `Error: unexpected argument "extra": mkv-tvshow takes only flags; quote a flag value that has spaces.`},
		{[]string{"foo", "--clear-history", "Fargo"}, `Error: unexpected argument "foo": mkv-tvshow takes only flags; quote a flag value that has spaces.`},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			cfgHome := t.TempDir()
			out, err := runMainStdin(t, t.TempDir(), cfgHome, []string{"TMDB_API_KEY=unused"}, "", tc.args...)
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
				t.Fatalf("err = %v; want exit status 1:\n%s", err, out)
			}
			if got := strings.TrimSpace(out); got != tc.want {
				t.Errorf("output %q; want only %q", got, tc.want)
			}
			if entries, err := os.ReadDir(cfgHome); err != nil || len(entries) > 0 {
				t.Errorf("config dir holds %v (err %v); want it untouched", entries, err)
			}
		})
	}
}
