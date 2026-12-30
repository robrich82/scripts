package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

var (
	songDate   = time.Date(2019, 4, 5, 13, 0, 0, 0, time.UTC)
	lyricsDate = time.Date(2026, 12, 30, 19, 59, 0, 0, time.UTC)
)

// setDate gives root/name date d as its modified and creation times.
func setDate(t *testing.T, root, name string, d time.Time) {
	t.Helper()
	if err := applyFileTimestamps(filepath.Join(root, filepath.FromSlash(name)), d, &win32FileTimer{}); err != nil {
		t.Fatal(err)
	}
}

func assertDate(t *testing.T, root, name string, want time.Time) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(name))
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().Equal(want) {
		t.Errorf("%s mtime = %v, want %v", name, info.ModTime(), want)
	}
	created, ok, err := (&win32FileTimer{}).CreationTime(path)
	if err != nil || ok != (runtime.GOOS == "windows") {
		t.Fatalf("CreationTime = ok %v, err %v", ok, err)
	}
	if ok && !created.Equal(want) {
		t.Errorf("%s ctime = %v, want %v", name, created, want)
	}
}

func TestSongFor(t *testing.T) {
	for _, tc := range []struct {
		name, lyrics string
		files        []string
		want         string
	}{
		{"same name", "01 - A.lrc", []string{"01 - A.lrc", "01 - A.flac", "02 - B.flac"}, "01 - A.flac"},
		{"title ending in a dot", "02 - S.O..lrc", []string{"02 - S.O.flac", "02 - S.O..flac"}, "02 - S.O..flac"},
		{"video is no song", "01 - A.lrc", []string{"01 - A.mkv"}, ""},
		{"longer name is another song", "01 - A.lrc", []string{"01 - A (Live).flac"}, ""},
		{"exact case wins", "01 - a.lrc", []string{"01 - A.flac", "01 - a.dsf"}, "01 - a.dsf"},
		{"other case", "01 - a.LRC", []string{"01 - A.FLAC"}, "01 - A.FLAC"},
		{"two formats", "01 - A.lrc", []string{"01 - A.dsf", "01 - A.flac"}, "01 - A.flac"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := songFor(tc.lyrics, tc.files)
			if got != tc.want || ok != (tc.want != "") {
				t.Errorf("songFor = %q, %v, want %q", got, ok, tc.want)
			}
		})
	}
}

func TestSyncLyrics_CopiesSongDates(t *testing.T) {
	root := artistDirs(t, "A/X/01 - One.flac", "A/X/01 - One.lrc", "A/Y/01 - One.lrc", "A/Z/01 - One.flac", "A/Z/01 - One.LRC")
	setDate(t, root, "A/X/01 - One.flac", songDate)
	setDate(t, root, "A/X/01 - One.lrc", lyricsDate)
	setDate(t, root, "A/Y/01 - One.lrc", lyricsDate)
	setDate(t, root, "A/Z/01 - One.flac", songDate)
	setDate(t, root, "A/Z/01 - One.LRC", lyricsDate)

	out := captureStdout(t, func() { syncLyrics(t.Context(), root, &win32FileTimer{}) })
	if !strings.Contains(out, "Lyrics timestamps: 2 updated, 0 failed") {
		t.Errorf("output = %q", out)
	}
	assertDate(t, root, "A/X/01 - One.lrc", songDate)
	assertDate(t, root, "A/X/01 - One.flac", songDate)
	assertDate(t, root, "A/Z/01 - One.LRC", songDate)
	assertDate(t, root, "A/Y/01 - One.lrc", lyricsDate) // its song is not in this directory

	if out := captureStdout(t, func() { syncLyrics(t.Context(), root, &win32FileTimer{}) }); out != "" {
		t.Errorf("second run printed %q, want nothing", out)
	}
}

func TestSyncLyrics_OnlyCreationTimeDiffers(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("creation times are only set on Windows")
	}
	root := artistDirs(t, "A/01 - One.flac", "A/01 - One.lrc")
	setDate(t, root, "A/01 - One.flac", songDate)
	setDate(t, root, "A/01 - One.lrc", lyricsDate)
	if err := os.Chtimes(filepath.Join(root, "A", "01 - One.lrc"), songDate, songDate); err != nil {
		t.Fatal(err)
	}
	stats, err := SetLyricsTimestamps(t.Context(), root, &win32FileTimer{})
	if err != nil || stats != (LyricsStats{Updated: 1}) {
		t.Errorf("stats = %+v, err %v", stats, err)
	}
	assertDate(t, root, "A/01 - One.lrc", songDate)
}

func TestSyncLyrics_FailureIsCounted(t *testing.T) {
	root := artistDirs(t, "A/01 - One.flac", "A/01 - One.lrc")
	setDate(t, root, "A/01 - One.flac", songDate)
	timer := &fakeFileTimer{setTimesErr: errors.New("denied")}
	out := captureStdout(t, func() { syncLyrics(t.Context(), root, timer) })
	if !strings.Contains(out, "[LYRICS] Error: 01 - One.lrc: denied") || !strings.Contains(out, "0 updated, 1 failed") {
		t.Errorf("output = %q", out)
	}
}

// createdTimer has a creation time to copy, and fails as told.
type createdTimer struct {
	fakeFileTimer
	createdErr error
}

func (c *createdTimer) CreationTime(string) (time.Time, bool, error) {
	return songDate, c.createdErr == nil, c.createdErr
}

func TestSyncLyrics_CreationTimeFailuresAreCounted(t *testing.T) {
	denied := errors.New("denied")
	for name, timer := range map[string]*createdTimer{
		"read": {createdErr: denied},
		"set":  {fakeFileTimer: fakeFileTimer{setCreationTimeErr: denied}},
	} {
		t.Run(name, func(t *testing.T) {
			root := artistDirs(t, "A/01 - One.flac", "A/01 - One.lrc")
			var stats LyricsStats
			captureStdout(t, func() { stats, _ = SetLyricsTimestamps(t.Context(), root, timer) })
			if stats != (LyricsStats{Failed: 1}) {
				t.Errorf("stats = %+v, want 1 failed", stats)
			}
		})
	}
}

func TestSyncLyrics_LinkIsLeftAlone(t *testing.T) {
	root := artistDirs(t, "A/01 - One.flac", "A/target.txt")
	setDate(t, root, "A/01 - One.flac", songDate)
	setDate(t, root, "A/target.txt", lyricsDate)
	if err := os.Symlink("target.txt", filepath.Join(root, "A", "01 - One.lrc")); err != nil {
		t.Skipf("can't create symlinks: %v", err)
	}
	if stats, err := SetLyricsTimestamps(t.Context(), root, &win32FileTimer{}); err != nil || stats != (LyricsStats{}) {
		t.Errorf("stats = %+v, err %v", stats, err)
	}
	assertDate(t, root, "A/target.txt", lyricsDate)
}

func TestSyncLyrics_Interrupted(t *testing.T) {
	root := artistDirs(t, "A/01 - One.flac", "A/01 - One.lrc")
	setDate(t, root, "A/01 - One.flac", songDate)
	setDate(t, root, "A/01 - One.lrc", lyricsDate)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	out := captureStdout(t, func() { syncLyrics(ctx, root, &win32FileTimer{}) })
	if out != "\nLyrics timestamp sync skipped (interrupted)\n" {
		t.Errorf("output = %q", out)
	}
	assertDate(t, root, "A/01 - One.lrc", lyricsDate)
}

// stoppingTimer cancels the run as it sets the first file's times.
type stoppingTimer struct {
	win32FileTimer
	stop func()
}

func (s *stoppingTimer) SetTimes(path string, d time.Time) error {
	s.stop()
	return s.win32FileTimer.SetTimes(path, d)
}

func TestSyncLyrics_InterruptFinishesCurrentFile(t *testing.T) {
	root := artistDirs(t, "A/01 - One.flac", "A/01 - One.lrc", "A/02 - Two.flac", "A/02 - Two.lrc")
	for _, n := range []string{"01 - One", "02 - Two"} {
		setDate(t, root, "A/"+n+".flac", songDate)
		setDate(t, root, "A/"+n+".lrc", lyricsDate)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	out := captureStdout(t, func() { syncLyrics(ctx, root, &stoppingTimer{stop: cancel}) })
	if !strings.Contains(out, "Lyrics timestamps (interrupted): 1 updated, 0 failed") {
		t.Errorf("output = %q", out)
	}
	assertDate(t, root, "A/01 - One.lrc", songDate)
	assertDate(t, root, "A/02 - Two.lrc", lyricsDate)
}
