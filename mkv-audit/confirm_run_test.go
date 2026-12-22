package main

import (
	"path/filepath"
	"testing"
	"time"
)

// "yes" fixes a language as "y" does; "no" leaves the file alone.
func TestRunAll_LangFixAnswers(t *testing.T) {
	for ans, want := range map[string]int{"y": 1, "yes": 1, "YES": 1, "no": 0} {
		t.Run(ans, func(t *testing.T) {
			dir := t.TempDir()
			makeMKVFile(t, dir, "ep.mkv")
			lib := &Library{Path: dir, Overrides: []DirOverride{{Path: ".", IETF: map[string]string{"jpn": "ja-JP"}}}}
			info := &MKVInfo{Tracks: []Track{
				{ID: 0, Type: "video", Properties: TrackProperties{Language: "eng", LanguageIETF: "en-US"}},
				{ID: 1, Type: "audio", Properties: TrackProperties{Language: "eng", LanguageIETF: "en-US", CodecID: "A_AC3", AudioChannels: 6, DefaultTrack: true}},
			}}
			ed := &editRecorder{}
			pr := &prefixPrompter{answers: map[string]string{"[LANGFIX]": ans}}
			out := captureStdout(t, func() {
				_, _ = RunAll(t.Context(), dir, t.TempDir(), lib, &fakeIdentifier{info: info}, ed, pr, nil, nil, nil, time.Time{})
			})
			if pr.count("[LANGFIX]") != 1 {
				t.Fatalf("prompts = %q, want one [LANGFIX]\n%s", pr.asked, out)
			}
			if got := len(ed.retagEdits("jpn")); got != want {
				t.Errorf("language edits = %d, want %d\n%s", got, want, out)
			}
		})
	}
}

// "yes" trims as "y" does; "no" leaves the files alone.
func TestRunAll_TrimAnswers(t *testing.T) {
	for ans, want := range map[string]int{"y": 2, "yes": 2, "YES": 2, "no": 0} {
		t.Run(ans, func(t *testing.T) {
			dir, lib, info := trimLibrary(t)
			remuxer := &recordingRemuxer{}
			pr := &prefixPrompter{answers: map[string]string{"[TRIM]": ans}}
			out := captureStdout(t, func() {
				_, _ = RunAll(t.Context(), dir, t.TempDir(), lib, &fakeIdentifier{info: info}, &fakeEditor{}, pr, nil, remuxer, nil, time.Time{})
			})
			if pr.count("[TRIM]") != 2 {
				t.Fatalf("prompts = %q, want two [TRIM]\n%s", pr.asked, out)
			}
			if got := len(remuxer.plans); got != want {
				t.Errorf("remuxes = %d, want %d\n%s", got, want, out)
			}
		})
	}
}

// "yes" scans only the files that failed before, as "y" does; "no" scans all.
func TestRunAll_RetryFailedAnswers(t *testing.T) {
	for ans, want := range map[string]int{"y": 1, "yes": 1, "YES": 1, "no": 2} {
		t.Run(ans, func(t *testing.T) {
			dir, stateDir := t.TempDir(), t.TempDir()
			makeMKVFile(t, dir, "failed.mkv")
			makeMKVFile(t, dir, "other.mkv")
			if err := saveFailedCache(stateDir, []string{filepath.Join(dir, "failed.mkv")}); err != nil {
				t.Fatal(err)
			}
			pr := &prefixPrompter{answers: map[string]string{"Found 1 previously failed": ans}}
			var stats Stats
			out := captureStdout(t, func() {
				stats, _ = RunAll(t.Context(), dir, stateDir, nil, &fakeIdentifier{info: &MKVInfo{}}, &fakeEditor{}, pr, nil, nil, nil, time.Time{})
			})
			if stats.Scanned != want {
				t.Errorf("scanned %d files, want %d\n%s", stats.Scanned, want, out)
			}
		})
	}
}
