package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// renameRun runs a Processor over root, answering its prompts from answers,
// and returns it with the questions' count and the output.
func renameRun(t *testing.T, root string, cutoff time.Time, answers ...string) (p *Processor, asked int, out string) {
	t.Helper()
	prompter := &fakePrompter{answers: answers}
	p = NewProcessor(root, "", prompter)
	p.cutoffDate = cutoff
	out = captureStdout(t, func() { p.Run(t.Context()) })
	return p, prompter.idx, out
}

func assertLyrics(t *testing.T, root string, want ...string) {
	t.Helper()
	var got []string
	for _, pattern := range []string{"*/*.lrc", "*/*/*.lrc"} {
		paths, err := filepath.Glob(filepath.Join(root, filepath.FromSlash(pattern)))
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range paths {
			rel, err := filepath.Rel(root, path)
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, filepath.ToSlash(rel))
		}
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("lyrics = %q, want %q", got, want)
	}
}

func TestRenameLyrics_FollowsRenamedSong(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files []string
		want  string
	}{
		{"retitled: track number", []string{"01 - New.flac", "02 - Other.flac", "01 - Old.lrc"}, "A/X/01 - New.lrc"},
		{"renumbered: title", []string{"01 - First.flac", "01 - First.lrc", "03 - Moved Song.flac", "02 - Moved Song.lrc"}, "A/X/03 - Moved Song.lrc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var names []string
			for _, f := range tc.files {
				names = append(names, "A/X/"+f)
			}
			root := artistDirs(t, names...)
			orphan := names[len(names)-1]
			path := filepath.Join(root, filepath.FromSlash(orphan))
			if err := os.WriteFile(path, []byte("[00:01.00]la"), 0o644); err != nil {
				t.Fatal(err)
			}
			// A cutoff in the future: lyrics are checked however old they are.
			p, _, out := renameRun(t, root, time.Now().Add(time.Hour), "r")
			if exists(t, root, orphan) || !exists(t, root, tc.want) {
				t.Fatalf("not renamed to %s:\n%s", tc.want, out)
			}
			got, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(tc.want)))
			if err != nil || string(got) != "[00:01.00]la" {
				t.Errorf("content = %q, err %v", got, err)
			}
			if l := p.Lyrics(); l.Renamed != 1 || len(l.NotRenamed)+len(l.Unmatched) != 0 {
				t.Errorf("outcome = %+v", l)
			}
			if _, ok := p.touchedArtists["A"]; !ok {
				t.Error("artist not marked for a Plex refresh")
			}
			if _, asked, _ := renameRun(t, root, time.Time{}, "r"); asked != 0 {
				t.Errorf("second run asked %d questions", asked)
			}
		})
	}
}

func TestRenameLyrics_ThenDated(t *testing.T) {
	root := artistDirs(t, "A/01 - New.flac", "A/01 - Old.lrc")
	setDate(t, root, "A/01 - New.flac", songDate)
	setDate(t, root, "A/01 - Old.lrc", lyricsDate)
	renameRun(t, root, time.Time{}, "r")
	captureStdout(t, func() { syncLyrics(t.Context(), root, &win32FileTimer{}) })
	assertDate(t, root, "A/01 - New.lrc", songDate)
}

func TestRenameLyrics_MatchedAsksNothing(t *testing.T) {
	root := artistDirs(t, "A/01 - One.flac", "A/01 - One.lrc", "A/02 - Two..flac", "A/02 - Two..lrc", "A/03 - Three.flac")
	p, asked, out := renameRun(t, root, time.Time{}, "r")
	if asked != 0 || out != "" {
		t.Errorf("asked %d, printed %q", asked, out)
	}
	if l := p.Lyrics(); l.Renamed != 0 || len(l.NotRenamed)+len(l.Unmatched) != 0 {
		t.Errorf("outcome = %+v", l)
	}
}

func TestRenameLyrics_SkipKeepsName(t *testing.T) {
	root := artistDirs(t, "A/01 - New.flac", "A/01 - Old.lrc")
	p, _, _ := renameRun(t, root, time.Time{}, "s")
	assertLyrics(t, root, "A/01 - Old.lrc")
	if l := p.Lyrics(); !slices.Equal(l.NotRenamed, []string{filepath.Join(root, "A", "01 - Old.lrc")}) {
		t.Errorf("outcome = %+v", l)
	}
	if len(p.touchedArtists) != 0 {
		t.Errorf("touched %v after a skip", p.touchedArtists)
	}
}

// Every song already has lyrics, or is in another directory: nothing to offer.
func TestRenameLyrics_NoSongIsReportedAndKept(t *testing.T) {
	root := artistDirs(t, "A/X/01 - New.flac", "A/X/01 - New.lrc", "A/X/01 - Old.lrc", "A/Y/05 - Song.lrc", "A/Z/05 - Song.flac")
	p, asked, _ := renameRun(t, root, time.Time{}, "r")
	if asked != 0 {
		t.Errorf("asked %d questions", asked)
	}
	assertLyrics(t, root, "A/X/01 - New.lrc", "A/X/01 - Old.lrc", "A/Y/05 - Song.lrc")
	want := []string{filepath.Join(root, "A", "X", "01 - Old.lrc"), filepath.Join(root, "A", "Y", "05 - Song.lrc")}
	if l := p.Lyrics(); !slices.Equal(l.Unmatched, want) {
		t.Errorf("Unmatched = %q, want %q", l.Unmatched, want)
	}
}

// Two leftovers for one song: the first takes it, the second is left alone.
func TestRenameLyrics_SongTakenOnce(t *testing.T) {
	root := artistDirs(t, "A/01 - New.flac", "A/01 - Old A.lrc", "A/01 - Old B.lrc")
	p, asked, _ := renameRun(t, root, time.Time{}, "r", "r")
	if asked != 1 {
		t.Errorf("asked %d questions, want 1", asked)
	}
	assertLyrics(t, root, "A/01 - New.lrc", "A/01 - Old B.lrc")
	if l := p.Lyrics(); l.Renamed != 1 || len(l.Unmatched) != 1 {
		t.Errorf("outcome = %+v", l)
	}
}

// writingPrompter answers "r" after creating path, as another program might
// while the prompt waits.
type writingPrompter struct{ path string }

func (w writingPrompter) Ask(string) (string, error) {
	return "r", os.WriteFile(w.path, []byte("theirs"), 0o644)
}

func TestRenameLyrics_NeverOverwrites(t *testing.T) {
	root := artistDirs(t, "A/01 - New.flac", "A/01 - Old.lrc")
	target := filepath.Join(root, "A", "01 - New.lrc")
	p := NewProcessor(root, "", writingPrompter{target})
	out := captureStdout(t, func() { p.Run(t.Context()) })
	if !strings.Contains(out, "Target already exists") {
		t.Errorf("output = %q", out)
	}
	assertLyrics(t, root, "A/01 - New.lrc", "A/01 - Old.lrc")
	if got, err := os.ReadFile(target); err != nil || string(got) != "theirs" {
		t.Errorf("target = %q, err %v", got, err)
	}
}

func TestRenameLyrics_RenameErrorIsReported(t *testing.T) {
	root := artistDirs(t, "A/01 - New.flac", "A/01 - Old.lrc")
	p := NewProcessor(root, "", &fakePrompter{answers: []string{"r"}})
	p.renamer = func(string, string) error { return errors.New("in use") }
	out := captureStdout(t, func() { p.Run(t.Context()) })
	if l := p.Lyrics(); l.Renamed != 0 || len(l.NotRenamed) != 1 || !strings.Contains(out, "Could not rename: in use") {
		t.Errorf("outcome = %+v, output %q", l, out)
	}
}

func TestRenameLyrics_InterruptAtPromptRenamesNothing(t *testing.T) {
	root := artistDirs(t, "A/01 - New.flac", "A/01 - Old.lrc", "A/02 - New.flac", "A/02 - Old.lrc")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	prompter := &stopAtPrompter{answers: []string{"r", "r"}, stop: cancel}
	p := NewProcessor(root, "", prompter)
	captureStdout(t, func() { p.Run(ctx) })
	if len(prompter.asked) != 1 {
		t.Errorf("asked %d questions, want 1", len(prompter.asked))
	}
	assertLyrics(t, root, "A/01 - Old.lrc", "A/02 - Old.lrc")
}
