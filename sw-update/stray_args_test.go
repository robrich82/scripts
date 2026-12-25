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
		{[]string{"list", "x"}, `Error: unexpected argument "x": quote a name or path that has spaces`},
		{[]string{"add", "x"}, `Error: unexpected argument "x": quote a name or path that has spaces`},
		{[]string{"clean", "x"}, `Error: unexpected argument "x": quote a name or path that has spaces`},
		{[]string{"check", "My", "-v", "App"}, `Error: unexpected argument "App": quote a name or path that has spaces`},
		{[]string{"install", "My", "App"}, `Error: unexpected argument "App": quote a name or path that has spaces`},
		{[]string{"update", "My", "App"}, `Error: unexpected argument "App": quote a name or path that has spaces`},
		{[]string{"remove", "My", "App"}, `Error: unexpected argument "App": quote a name or path that has spaces`},
		{[]string{"enable", "My", "App"}, `Error: unexpected argument "App": quote a name or path that has spaces`},
		{[]string{"disable", "My", "App"}, `Error: unexpected argument "App": quote a name or path that has spaces`},
		{[]string{"mark", "My", "App"}, `Error: unexpected argument "App": quote a name or path that has spaces`},
		{[]string{"import", "My", "App"}, `Error: unexpected argument "App": quote a name or path that has spaces`},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			cfgHome := t.TempDir()
			cmd := exec.CommandContext(t.Context(), os.Args[0], tc.args...)
			cmd.Dir = t.TempDir()
			cmd.Env = append(os.Environ(), helperEnv+"=main", "APPDATA="+cfgHome, "XDG_CONFIG_HOME="+cfgHome, "HOME="+cfgHome)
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
