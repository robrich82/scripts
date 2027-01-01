package main

import (
	"context"
	"errors"
	"io"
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
		{"retitled: track number", []string{"01 - Other.flac", "02 - New.flac", "02 - Old.lrc"}, "A/X/02 - New.lrc"},
		{"renumbered: title", []string{"01 - First.flac", "01 - First.lrc", "02 - Intro.flac", "03 - Moved Song.flac", "05 - Moved Song.lrc"}, "A/X/03 - Moved Song.lrc"},
		{"no track numbers", []string{"Another.flac", "Moved Song (Live).flac", "Moved Song.lrc"}, "A/X/Moved Song (Live).lrc"},
		{"upper-case extensions", []string{"01 - Other.FLAC", "02 - New.FLAC", "02 - Old.LRC"}, "A/X/02 - New.LRC"},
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

func TestRenameLyrics_OnlyRRenames(t *testing.T) {
	for answer, renames := range map[string]bool{"s": false, "": false, "x": false, " R ": true} {
		t.Run(answer, func(t *testing.T) {
			root := artistDirs(t, "A/01 - New.flac", "A/01 - Old.lrc")
			p, _, _ := renameRun(t, root, time.Time{}, answer)
			if renames {
				assertLyrics(t, root, "A/01 - New.lrc")
				return
			}
			assertLyrics(t, root, "A/01 - Old.lrc")
			if l := p.Lyrics(); !slices.Equal(l.NotRenamed, []string{filepath.Join(root, "A", "01 - Old.lrc")}) {
				t.Errorf("outcome = %+v", l)
			}
			if len(p.touchedArtists) != 0 {
				t.Errorf("touched %v after a skip", p.touchedArtists)
			}
		})
	}
}

func TestRenameLyrics_EndOfInputSkips(t *testing.T) {
	root := artistDirs(t, "A/01 - New.flac", "A/01 - Old.lrc")
	p := NewProcessor(root, "", newPrompter(t.Context(), strings.NewReader(""), io.Discard))
	captureStdout(t, func() { p.Run(t.Context()) })
	assertLyrics(t, root, "A/01 - Old.lrc")
	if l := p.Lyrics(); len(l.NotRenamed) != 1 {
		t.Errorf("outcome = %+v", l)
	}
}

func TestMatchLyrics(t *testing.T) {
	for _, tc := range []struct {
		name, lyrics string
		files        []string
		want         string
	}{
		{"number every song shares", "311 - Zyxw.lrc", []string{"311 - Down.flac", "311 - Down.lrc", "311 - Amber.flac"}, ""},
		{"shared number, same title", "01 - Amber.lrc", []string{"01 - Down.flac", "01 - Amber (Live).flac"}, "01 - Amber (Live)"},
		{"lone song, retitled", "01 - Old.lrc", []string{"01 - New.flac"}, "01 - New"},
		{"lone song in two formats", "01 - Old.lrc", []string{"01 - New.flac", "01 - New.dsf"}, "01 - New"},
		{"unrelated instrumental", "01 - Hello World.lrc", []string{"01 - Hello.flac", "01 - Hello.lrc", "07 - Interlude.flac"}, ""},
		{"song with lyrics in other case", "01 - Old.lrc", []string{"01 - \u0394\u03a1\u039f\u039c\u039f\u03a3.flac", "01 - \u03b4\u03c1\u03bf\u03bc\u03bf\u03c2.lrc"}, ""},
		{"title in other case", "05 - DOWN.lrc", []string{"01 - Amber.flac", "02 - down.flac"}, "02 - down"},
		{"only free song, retitled", "02 - Old.lrc", []string{"01 - A.flac", "01 - A.lrc", "02 - New.flac"}, "02 - New"},
		{"two songs with the number", "01 - Amber.lrc", []string{"01 - Alpha.flac", "01 - Amber (Live).flac", "02 - X.flac"}, "01 - Amber (Live)"},
		{"only the artist in common", "Metallica - Enter Sandman.lrc", []string{"Metallica - Orion.flac"}, ""},
		{"same artist, retitled", "Metallica - Orion.lrc", []string{"Metallica - Blackened.flac", "Metallica - Orion (Live).flac"}, "Metallica - Orion (Live)"},
		{"identical title before number", "01 - beta.lrc", []string{"01 - Alpha.flac", "02 - Beta.flac"}, "02 - Beta"},
		{"number before similar title", "01 - Beta.lrc", []string{"01 - Alpha.flac", "02 - Beta (Live).flac"}, "01 - Alpha"},
		{"identical title has lyrics", "01 - Beta.lrc", []string{"01 - Alpha.flac", "02 - Beta.flac", "02 - Beta.lrc"}, "01 - Alpha"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := matchLyrics(tc.lyrics, append(tc.files, tc.lyrics))
			if got != tc.want || ok != (tc.want != "") {
				t.Errorf("matchLyrics = %q, %v, want %q", got, ok, tc.want)
			}
		})
	}
}

func TestRenameLyrics_RenumberedAlbum(t *testing.T) {
	for _, tc := range []struct {
		name          string
		songs, lyrics []string
		want          map[string]string // new name -> the lyrics it must hold
	}{
		{
			"swapped",
			[]string{"01 - B", "02 - A"},
			[]string{"01 - A", "02 - B"},
			map[string]string{"01 - B": "02 - B", "02 - A": "01 - A"},
		},
		{
			"shifted by a new track 1",
			[]string{"01 - Intro", "02 - Alpha", "03 - Beta"},
			[]string{"01 - Alpha", "02 - Beta"},
			map[string]string{"02 - Alpha": "01 - Alpha", "03 - Beta": "02 - Beta"},
		},
		{
			"retitled lyrics don't take another's song",
			[]string{"01 - Beta", "02 - New"},
			[]string{"01 - Old", "02 - Beta"},
			map[string]string{"01 - Beta": "02 - Beta"},
		},
		{
			"two lyrics with one title",
			[]string{"02 - Gamma", "03 - Interlude"},
			[]string{"01 - Interlude", "02 - Interlude", "03 - Gamma"},
			map[string]string{"02 - Gamma": "03 - Gamma", "03 - Interlude": "01 - Interlude"},
		},
		{
			"title whose song has lyrics",
			[]string{"01 - Gamma", "02 - Beta"},
			[]string{"01 - Beta", "02 - Beta", "03 - Gamma"},
			map[string]string{"01 - Gamma": "03 - Gamma", "02 - Beta": "02 - Beta"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var names []string
			for _, s := range tc.songs {
				names = append(names, "A/"+s+".flac")
			}
			root := artistDirs(t, names...)
			for _, l := range tc.lyrics {
				if err := os.WriteFile(filepath.Join(root, "A", l+".lrc"), []byte(l), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			renameRun(t, root, time.Time{}, "r", "r", "r")
			for name, want := range tc.want {
				if got, err := os.ReadFile(filepath.Join(root, "A", name+".lrc")); err != nil || string(got) != want {
					t.Errorf("%s.lrc holds %q (err %v), want %q", name, got, err, want)
				}
			}
		})
	}
}

// The video loop runs first, and may free the lyrics' name.
func TestRenameLyrics_AfterVideoRename(t *testing.T) {
	root := artistDirs(t, "A/01 - New.flac", "A/02 - B.flac", "A/01 - Old.mp4", "A/01 - Old.lrc")
	p, asked, out := renameRun(t, root, time.Time{}, "r", "r")
	if asked != 2 || p.Lyrics().Renamed != 1 {
		t.Errorf("asked %d, outcome = %+v:\n%s", asked, p.Lyrics(), out)
	}
	assertLyrics(t, root, "A/01 - New.lrc")
}

// Lyrics named after a video, or a song in a format mkv-music doesn't handle,
// are not leftovers.
func TestRenameLyrics_OwnedByAnotherFile(t *testing.T) {
	root := artistDirs(t, "A/X/01 - One.flac", "A/X/01 - One - One-video.mp4", "A/X/01 - One - One-video.lrc",
		"A/Y/01 - Song.opus", "A/Y/01 - Song.lrc", "A/Y/02 - Song.flac")
	p, asked, _ := renameRun(t, root, time.Time{}, "r")
	if l := p.Lyrics(); asked != 0 || l.Renamed+len(l.NotRenamed)+len(l.Unmatched) != 0 {
		t.Errorf("asked %d, outcome = %+v", asked, l)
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
