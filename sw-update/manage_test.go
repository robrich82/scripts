package main

import (
	"os"
	"path/filepath"
	"testing"
)

// `sw-update add` turns pre-releases on for "y" or "yes" only.
func TestCmdAdd_PrereleaseAnswers(t *testing.T) {
	for ans, want := range map[string]bool{"y": true, "yes": true, "YES": true, "no": false, "": false} {
		t.Run(ans, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("APPDATA", root)         // os.UserConfigDir on Windows
			t.Setenv("XDG_CONFIG_HOME", root) // on Linux
			t.Setenv("HOME", root)            // and on macOS

			// Name, URL, checker type, repo, pre-releases, asset patterns.
			in := filepath.Join(t.TempDir(), "stdin")
			if err := os.WriteFile(in, []byte("app\n\n\nowner/repo\n"+ans+"\n\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			stdin, err := os.Open(in)
			if err != nil {
				t.Fatal(err)
			}
			defer stdin.Close()
			prev := os.Stdin
			os.Stdin = stdin
			defer func() { os.Stdin = prev }()

			if err := cmdAdd(nil); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadConfig()
			if err != nil {
				t.Fatal(err)
			}
			app := cfg.FindApp("app")
			if app == nil {
				t.Fatal("app not saved")
			}
			if app.Checker.Prerelease != want {
				t.Errorf("Prerelease = %v after %q, want %v", app.Checker.Prerelease, ans, want)
			}
		})
	}
}
