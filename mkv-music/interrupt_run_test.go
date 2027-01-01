package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// artistDirs makes root/<artist>/<file> for each "artist/file" in names.
func artistDirs(t *testing.T, names ...string) string {
	t.Helper()
	root := t.TempDir()
	for _, n := range names {
		path := filepath.Join(root, filepath.FromSlash(n))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// exists reports whether root/name exists.
func exists(t *testing.T, root, name string) bool {
	t.Helper()
	_, err := os.Stat(filepath.Join(root, filepath.FromSlash(name)))
	return err == nil
}

// stopAtPrompter answers each question from answers; at the one whose index
// is stopAt, the Ctrl+C lands just as it is answered.
type stopAtPrompter struct {
	answers []string
	stopAt  int
	stop    func()
	asked   []string
}

func (p *stopAtPrompter) Ask(q string) (string, error) {
	i := len(p.asked)
	p.asked = append(p.asked, q)
	if i == p.stopAt {
		p.stop()
	}
	if i < len(p.answers) {
		return p.answers[i], nil
	}
	return "", nil
}

// Two misnamed videos, one per artist, each offered a rename.
var misnamed = []string{"A/01 - Foo.flac", "A/01 - Fooo.mkv", "B/01 - Bar.flac", "B/01 - Barr.mkv"}

// A Ctrl+C landing as the rename prompt is answered "r" renames nothing and
// asks nothing more.
func TestRun_InterruptAtRenamePromptRenamesNothing(t *testing.T) {
	root := artistDirs(t, misnamed...)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	prompter := &stopAtPrompter{answers: []string{"r", "r"}, stopAt: 0, stop: stop}
	p := NewProcessor(root, "", prompter)
	tagger := &fakeTagger{}
	p.tagger = tagger

	var stats Stats
	out := captureStdout(t, func() { stats, _, _ = p.Run(ctx) })
	if stats != (Stats{}) {
		t.Errorf("stats = %+v, want none", stats)
	}
	if len(prompter.asked) != 1 {
		t.Errorf("asked %d questions, want 1", len(prompter.asked))
	}
	if !exists(t, root, "A/01 - Fooo.mkv") || !exists(t, root, "B/01 - Barr.mkv") {
		t.Error("a video was renamed after the interrupt")
	}
	if len(tagger.calls) != 0 {
		t.Errorf("tags copied after the interrupt: %v", tagger.calls)
	}
	if !strings.Contains(out, "[STOP] Interrupted; left unchanged.") {
		t.Errorf("output missing the stop notice:\n%s", out)
	}
}

// Without the interrupt the same answers rename both, so the test above can
// tell an interrupt from a run that renames nothing anyway.
func TestRun_RenamePromptControl(t *testing.T) {
	root := artistDirs(t, misnamed...)
	prompter := &stopAtPrompter{answers: []string{"r", "r"}, stopAt: -1}
	var stats Stats
	captureStdout(t, func() { stats, _, _ = NewProcessor(root, "", prompter).Run(t.Context()) })
	if stats.Renamed != 2 || !exists(t, root, "A/01 - Foo - Foo-video.mkv") || !exists(t, root, "B/01 - Bar - Bar-video.mkv") {
		t.Errorf("stats = %+v; want both renamed", stats)
	}
}

// A Ctrl+C landing as the pattern prompt is answered saves no pattern.
func TestRun_InterruptAtPatternPromptSavesNothing(t *testing.T) {
	root := artistDirs(t, "A/01 - Foo.flac", "A/01 - Foo [HD].mkv")
	ignoreFile := filepath.Join(t.TempDir(), "ignore.json")
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	prompter := &stopAtPrompter{answers: []string{"i", " [HD]"}, stopAt: 1, stop: stop}
	p := NewProcessor(root, ignoreFile, prompter)

	out := captureStdout(t, func() { p.Run(ctx) })
	if _, err := os.Stat(ignoreFile); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("ignore file written after the interrupt: %v", err)
	}
	if len(p.ignoreData.FilePatterns) != 0 {
		t.Errorf("patterns = %v, want none", p.ignoreData.FilePatterns)
	}
	if !strings.Contains(out, "[STOP] Interrupted; left unchanged.") {
		t.Errorf("output missing the stop notice:\n%s", out)
	}
}

// An interrupt before the run starts nothing.
func TestRun_InterruptedBeforeStart(t *testing.T) {
	root := artistDirs(t, misnamed...)
	ctx, stop := context.WithCancel(t.Context())
	stop()
	prompter := &stopAtPrompter{stopAt: -1}
	captureStdout(t, func() { NewProcessor(root, "", prompter).Run(ctx) })
	if len(prompter.asked) != 0 {
		t.Errorf("asked %v after the interrupt", prompter.asked)
	}
}

// stoppingTagger is a fakeTagger whose first copy is interrupted by the
// first Ctrl+C, which lets it finish.
type stoppingTagger struct {
	fakeTagger
	stop func()
}

func (f *stoppingTagger) CopyTagsToMKV(ctx context.Context, audioPath, mkvPath, titleSuffix string) error {
	f.stop()
	return f.fakeTagger.CopyTagsToMKV(ctx, audioPath, mkvPath, titleSuffix)
}

// The file in progress at the first Ctrl+C is finished, and no other started.
func TestRun_InterruptFinishesCurrentFile(t *testing.T) {
	root := artistDirs(t, "A/01 - Foo.flac", "A/01 - Foo - Foo-video.mkv", "B/01 - Bar.flac", "B/01 - Bar - Bar-video.mkv")
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	tagger := &stoppingTagger{stop: stop}
	p := NewProcessor(root, "", &stopAtPrompter{stopAt: -1})
	p.tagger = tagger
	captureStdout(t, func() { p.Run(ctx) })
	if len(tagger.calls) != 1 || p.Tags().Copied != 1 {
		t.Errorf("copies = %v, outcome %+v; want the first file's only", tagger.calls, p.Tags())
	}
}

// killingTagger is a fakeTagger whose step named by at is stopped by the
// kill (the second Ctrl+C), returning the kill's error.
type killingTagger struct {
	fakeTagger
	at   string // "match", "copy" or "date"
	kill func()
}

func (f *killingTagger) killed(step string) error {
	if f.at != step {
		return nil
	}
	f.kill()
	return context.Canceled
}

func (f *killingTagger) TagsMatchMKV(ctx context.Context, audioPath, mkvPath, titleSuffix string) (bool, error) {
	if err := f.killed("match"); err != nil {
		return false, err
	}
	return f.fakeTagger.TagsMatchMKV(ctx, audioPath, mkvPath, titleSuffix)
}

func (f *killingTagger) CopyTagsToMKV(ctx context.Context, audioPath, mkvPath, titleSuffix string) error {
	if err := f.killed("copy"); err != nil {
		return err
	}
	return f.fakeTagger.CopyTagsToMKV(ctx, audioPath, mkvPath, titleSuffix)
}

func (f *killingTagger) MKVDate(ctx context.Context, mkvPath string) (time.Time, bool, error) {
	if err := f.killed("date"); err != nil {
		return time.Time{}, false, err
	}
	return f.fakeTagger.MKVDate(ctx, mkvPath)
}

// A tagging step the kill stops is neither a failure nor a copy: it is
// reported as left unchanged and listed in the summary, for the next run.
func TestCopyTags_KilledIsNotAFailure(t *testing.T) {
	for _, tc := range []struct {
		at, step string
		upToDate bool
	}{
		{"match", "tags", false},
		{"copy", "tags", false},
		{"date", "timestamps", false},
		{"date", "timestamps", true},
	} {
		t.Run(fmt.Sprintf("%s up-to-date=%v", tc.at, tc.upToDate), func(t *testing.T) {
			ctx, stop, kill := newInterruptContext()
			defer kill()
			stop()
			dir := t.TempDir()
			tagger := &killingTagger{at: tc.at, kill: kill}
			tagger.date = time.Date(2020, 1, 2, 0, 0, 0, 0, time.UTC)
			tagger.tagsMatch = tc.upToDate
			p := NewProcessor(dir, "", nil)
			p.tagger, p.timer = tagger, &fakeFileTimer{}
			mkv := filepath.Join(dir, "01 - Foo - Foo-video.mkv")
			out := captureStdout(t, func() {
				p.copyTagsIfConfigured(ctx, mkv, "01 - Foo", "01 - Foo - Foo", "", dir, mkv, map[string]string{"01 - Foo": "01 - Foo.flac"})
			})
			want := mkv + " (stopped: " + tc.step + ")"
			if got := p.Tags(); got.Copied != 0 || len(got.Failed) != 0 || !slices.Equal(got.Stopped, []string{want}) {
				t.Errorf("outcome = %+v, want neither copied nor failed, and listed as %q", got, want)
			}
			if tc.at == "match" && len(tagger.calls) != 0 {
				t.Errorf("copied after a killed check: %v", tagger.calls)
			}
			if notice := "[STOP] Interrupted; " + tc.step + " left unchanged"; !strings.Contains(out, notice) {
				t.Errorf("output missing %q:\n%s", notice, out)
			}
		})
	}
}

// fakePlex records the calls made to it. Like the real client, a call whose
// ctx is done sends nothing and returns ctx's error. on runs for each call
// sent, keyed by the call ("refresh A"), before it answers; after runs once the
// call has its answer, so a kill there follows a request that succeeded.
type fakePlex struct {
	calls     []string
	on, after map[string]func()
}

func (f *fakePlex) call(ctx context.Context, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.calls = append(f.calls, name)
	if hook := f.on[name]; hook != nil {
		hook()
	}
	err := ctx.Err()
	if hook := f.after[name]; hook != nil {
		hook()
	}
	return err
}

func (f *fakePlex) FindArtistByTitle(ctx context.Context, title string) (string, error) {
	return title, f.call(ctx, "find "+title)
}

func (f *fakePlex) RefreshMetadata(ctx context.Context, key string) error {
	return f.call(ctx, "refresh "+key)
}

func (f *fakePlex) AnalyzeMedia(ctx context.Context, key string) error {
	return f.call(ctx, "analyze "+key)
}

// The first Ctrl+C during the Plex refresh lets the artist in progress
// finish; the second abandons it. Either way the artists left unrefreshed are
// listed, and nothing is reported as a Plex failure. A "kill after" lands just
// after a call succeeded: a refresh or analyze that succeeded still counts (a
// find doesn't: its refresh never goes out).
func TestRefreshPlexArtists_Interrupted(t *testing.T) {
	refreshed := func(a string) string {
		return `  [Plex] Refreshed artist: "` + a + `"` + "\n" + `  [Plex] Media analysis triggered for "` + a + `"` + "\n"
	}
	notRefreshed := func(as ...string) string {
		var s string
		for _, a := range as {
			s += `  [Plex] Not refreshed (interrupted): "` + a + `"` + "\n"
		}
		return s
	}
	for _, tc := range []struct {
		at, signal string
		calls      []string
		out        string
	}{
		{"find A", "stop", []string{"find A", "refresh A", "analyze A"}, refreshed("A") + notRefreshed("B", "C")},
		{"refresh A", "stop", []string{"find A", "refresh A", "analyze A"}, refreshed("A") + notRefreshed("B", "C")},
		{"analyze B", "stop", []string{"find A", "refresh A", "analyze A", "find B", "refresh B", "analyze B"}, refreshed("A") + refreshed("B") + notRefreshed("C")},
		{"find A", "kill", []string{"find A"}, notRefreshed("A", "B", "C")},
		{"refresh A", "kill", []string{"find A", "refresh A"}, notRefreshed("A", "B", "C")},
		{"analyze A", "kill", []string{"find A", "refresh A", "analyze A"}, `  [Plex] Refreshed artist: "A"` + "\n" + `  [Plex] Not analysed (interrupted): "A"` + "\n" + notRefreshed("B", "C")},
		{"find B", "kill", []string{"find A", "refresh A", "analyze A", "find B"}, refreshed("A") + notRefreshed("B", "C")},
		{"refresh B", "kill", []string{"find A", "refresh A", "analyze A", "find B", "refresh B"}, refreshed("A") + notRefreshed("B", "C")},
		{"find A", "kill after", []string{"find A"}, notRefreshed("A", "B", "C")},
		{"refresh A", "kill after", []string{"find A", "refresh A"}, `  [Plex] Refreshed artist: "A"` + "\n" + `  [Plex] Not analysed (interrupted): "A"` + "\n" + notRefreshed("B", "C")},
		{"analyze A", "kill after", []string{"find A", "refresh A", "analyze A"}, refreshed("A") + notRefreshed("B", "C")},
	} {
		t.Run(tc.signal+" at "+tc.at, func(t *testing.T) {
			ctx, stop, kill := newInterruptContext()
			defer kill()
			plex := &fakePlex{}
			switch tc.signal {
			case "stop":
				plex.on = map[string]func(){tc.at: stop}
			case "kill":
				plex.on = map[string]func(){tc.at: func() { stop(); kill() }}
			case "kill after":
				plex.after = map[string]func(){tc.at: func() { stop(); kill() }}
			}
			p := NewProcessor(t.TempDir(), "", nil)
			p.plex = plex
			for _, a := range []string{"C", "A", "B"} {
				p.touchedArtists[a] = struct{}{}
			}
			out := captureStdout(t, func() { p.refreshPlexArtists(ctx) })
			if !slices.Equal(plex.calls, tc.calls) {
				t.Errorf("calls = %v, want %v", plex.calls, tc.calls)
			}
			if out != tc.out {
				t.Errorf("output = %q, want %q", out, tc.out)
			}
		})
	}
}

// Uninterrupted, every touched artist is refreshed and analysed.
func TestRefreshPlexArtists_All(t *testing.T) {
	plex := &fakePlex{}
	p := NewProcessor(t.TempDir(), "", nil)
	p.plex = plex
	p.touchedArtists["B"], p.touchedArtists["A"] = struct{}{}, struct{}{}
	captureStdout(t, func() { p.refreshPlexArtists(t.Context()) })
	want := []string{"find A", "refresh A", "analyze A", "find B", "refresh B", "analyze B"}
	if !slices.Equal(plex.calls, want) {
		t.Errorf("calls = %v, want %v", plex.calls, want)
	}
}

// A Plex request takes ctx: once it is cancelled, nothing is sent.
func TestHTTPPlexClient_CancelledSendsNothing(t *testing.T) {
	var reqs int
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reqs++ }))
	defer srv.Close()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	c := newHTTPPlexClient(srv.URL, "token")
	if _, err := c.FindArtistByTitle(ctx, "A"); !errors.Is(err, context.Canceled) {
		t.Errorf("find error = %v, want context.Canceled", err)
	}
	if err := c.RefreshMetadata(ctx, "1"); !errors.Is(err, context.Canceled) {
		t.Errorf("refresh error = %v, want context.Canceled", err)
	}
	if reqs != 0 {
		t.Errorf("%d requests sent after the interrupt", reqs)
	}
}

// waitReady waits for the helper to create readyFile.
func waitReady(t *testing.T, readyFile string, result <-chan error) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; {
		if _, err := os.Stat(readyFile); err == nil {
			return
		}
		select {
		case r := <-result:
			t.Fatalf("ended before the helper was ready: %v", r)
		case <-time.After(20 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatal("helper never started")
		}
	}
}

// helperTool makes every child run the test binary's helper mode, which
// creates the returned file once ready.
func helperTool(t *testing.T, mode string) (path, readyFile string) {
	t.Helper()
	readyFile = filepath.Join(t.TempDir(), "ready")
	t.Setenv(helperEnv, mode)
	t.Setenv(readyEnv, readyFile)
	return os.Args[0], readyFile
}

// mkvmerge's header read outlives the first Ctrl+C; the second kills it, and
// the read reports the kill, not the exit code 1 a killed Windows child gets.
func TestReadMKVHeaderDate_KilledIsTheInterrupt(t *testing.T) {
	mkvmerge, readyFile := helperTool(t, "sleep")
	ctx, stop, kill := newInterruptContext()
	t.Cleanup(kill)
	result := make(chan error, 1)
	go func() {
		_, _, err := readMKVHeaderDate(ctx, mkvmerge, "a.mkv")
		result <- err
	}()
	waitReady(t, readyFile, result)
	stop()
	wantRunning(t, result)
	kill()
	if err := awaitErr(t, result); !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
}

// After the kill, CopyTagsToMKV runs no mkvpropedit: tags read by a killed
// mkvextract would be incomplete. Without the kill, the same call runs it.
func TestCopyTagsToMKV_NoEditAfterKill(t *testing.T) {
	for _, killed := range []bool{true, false} {
		t.Run(map[bool]string{true: "killed", false: "control"}[killed], func(t *testing.T) {
			tool, readyFile := helperTool(t, "ready")
			tagger := &realMusicVideoTagger{mkvpropeditPath: tool, mkvextractPath: "", mkvmergePath: ""}
			ctx, stop, kill := newInterruptContext()
			defer kill()
			if killed {
				stop()
				kill()
			}
			dir := t.TempDir()
			err := tagger.CopyTagsToMKV(ctx, filepath.Join(dir, "a.mka"), filepath.Join(dir, "a.mkv"), "")
			_, statErr := os.Stat(readyFile)
			if ran := statErr == nil; ran == killed {
				t.Errorf("mkvpropedit ran = %v (error %v)", ran, err)
			}
			if killed != errors.Is(err, context.Canceled) {
				t.Errorf("error = %v", err)
			}
		})
	}
}

// exiftool's read outlives the first Ctrl+C; the second kills it, and the
// audio pass stops without counting the file as having no date.
func TestSetAudioTimestamps_KilledIsTheInterrupt(t *testing.T) {
	exiftool, readyFile := helperTool(t, "sleep")
	root := artistDirs(t, "A/01 - Foo.mka")
	ctx, stop, kill := newInterruptContext()
	t.Cleanup(kill)
	result := make(chan error, 1)
	var stats AudioTimestampStats
	go func() {
		var err error
		stats, err = SetAudioTimestamps(ctx, root, time.Time{}, &fakeFileTimer{}, exiftool)
		result <- err
	}()
	waitReady(t, readyFile, result)
	stop()
	wantRunning(t, result)
	kill()
	if err := awaitErr(t, result); !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
	if stats != (AudioTimestampStats{}) {
		t.Errorf("stats = %+v, want none", stats)
	}
}

// An interrupted run's summary is headed INTERRUPTED, never claims that
// nothing was skipped, lists the videos whose tagging it stopped, and exits 130.
func TestFinish(t *testing.T) {
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	for _, tc := range []struct {
		ctx     context.Context
		code    int
		heading string
	}{
		{t.Context(), 0, "--- Scan Complete ---"},
		{cancelled, 130, "--- INTERRUPTED ---"},
	} {
		var code int
		out := captureStdout(t, func() { code = finish(tc.ctx, Stats{}, []string{"x.mkv"}, nil, TagOutcome{}, LyricsOutcome{}) })
		if code != tc.code || !strings.Contains(out, tc.heading) || !strings.Contains(out, "x.mkv") {
			t.Errorf("exit %d, output %q; want %d under %q", code, out, tc.code, tc.heading)
		}
		out = captureStdout(t, func() { finish(tc.ctx, Stats{}, nil, nil, TagOutcome{Stopped: []string{"s.mkv"}}, LyricsOutcome{}) })
		if claims := strings.Contains(out, "No music videos were skipped or unmatched."); claims == (tc.code == 130) {
			t.Errorf("exit %d: output %q; want the all-clear only when not interrupted", tc.code, out)
		}
		if !strings.Contains(out, "--- TAGGING INTERRUPTED (1) ---\ns.mkv") {
			t.Errorf("output %q doesn't list the stopped video", out)
		}
	}
}

// After the kill, every read fails, which for an untagged audio file and MKV
// would look like a match: TagsMatchMKV reports the kill instead.
func TestTagsMatchMKV_KilledIsNoMatch(t *testing.T) {
	ctx, stop, kill := newInterruptContext()
	stop()
	kill()
	dir := t.TempDir()
	tagger := &realMusicVideoTagger{mkvextractPath: "mkvextract", mkvmergePath: "mkvmerge"}
	match, err := tagger.TagsMatchMKV(ctx, filepath.Join(dir, "a.mka"), filepath.Join(dir, "a.mkv"), "")
	if match || !errors.Is(err, context.Canceled) {
		t.Errorf("TagsMatchMKV = %v, %v; want false, context.Canceled", match, err)
	}
}

// An audio pass started after the interrupt reads no file.
func TestSetAudioTimestamps_InterruptedBeforeStart(t *testing.T) {
	root := artistDirs(t, "A/01 - Foo.flac")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var stats AudioTimestampStats
	var err error
	out := captureStdout(t, func() { stats, err = SetAudioTimestamps(ctx, root, time.Time{}, &fakeFileTimer{}, "") })
	if stats != (AudioTimestampStats{}) || !errors.Is(err, context.Canceled) || out != "" {
		t.Errorf("stats %+v, err %v, output %q; want nothing done", stats, err, out)
	}
}

// Once the walk sees the interrupt it reads no further, so even an
// unreadable root goes unreported.
func TestRun_InterruptedBeforeStartWalksNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	root := filepath.Join(t.TempDir(), "missing")
	if out := captureStdout(t, func() { NewProcessor(root, "", nil).Run(ctx) }); out != "" {
		t.Errorf("output = %q, want nothing", out)
	}
}

// mkvpropedit edits in place, so the kill lets it finish.
func TestCopyTagsToMKV_KillSparesTheEdit(t *testing.T) {
	tool, readyFile := helperTool(t, "slow-edit")
	tagger := &realMusicVideoTagger{mkvpropeditPath: tool, mkvextractPath: tool, mkvmergePath: tool}
	ctx, stop, kill := newInterruptContext()
	t.Cleanup(kill)
	dir := t.TempDir()
	result := make(chan error, 1)
	go func() {
		result <- tagger.CopyTagsToMKV(ctx, filepath.Join(dir, "a.mka"), filepath.Join(dir, "a.mkv"), "")
	}()
	waitReady(t, readyFile, result)
	stop()
	kill()
	wantRunning(t, result)
	if err := awaitErr(t, result); err != nil {
		t.Errorf("error = %v, want the edit to finish", err)
	}
}

// The kill reaches every read a tag check or copy makes: a read it missed
// would sleep for a minute.
func TestTagger_KillReachesEveryRead(t *testing.T) {
	for _, name := range []string{"match", "copy"} {
		t.Run(name, func(t *testing.T) {
			tool, readyFile := helperTool(t, "sleep")
			tagger := &realMusicVideoTagger{mkvpropeditPath: tool, mkvextractPath: tool, mkvmergePath: tool}
			ctx, stop, kill := newInterruptContext()
			t.Cleanup(kill)
			dir := t.TempDir()
			audio, mkv := filepath.Join(dir, "a.mka"), filepath.Join(dir, "a.mkv")
			result := make(chan error, 1)
			go func() {
				if name == "match" {
					_, err := tagger.TagsMatchMKV(ctx, audio, mkv, "")
					result <- err
				} else {
					result <- tagger.CopyTagsToMKV(ctx, audio, mkv, "")
				}
			}()
			waitReady(t, readyFile, result)
			stop()
			kill()
			if err := awaitErr(t, result); !errors.Is(err, context.Canceled) {
				t.Errorf("error = %v, want context.Canceled", err)
			}
		})
	}
}

// failingTagger is a fakeTagger whose copy fails on its own (a locked file)
// while the kill fires.
type failingTagger struct {
	fakeTagger
	kill func()
}

func (f *failingTagger) CopyTagsToMKV(context.Context, string, string, string) error {
	f.kill()
	return errors.New("mkvpropedit: exit status 2")
}

// A copy that fails on its own is a failure, even if the kill fired meanwhile.
func TestCopyTags_FailureDuringKillIsAFailure(t *testing.T) {
	ctx, stop, kill := newInterruptContext()
	defer kill()
	stop()
	dir := t.TempDir()
	p := NewProcessor(dir, "", nil)
	p.tagger = &failingTagger{kill: kill}
	mkv := filepath.Join(dir, "01 - Foo - Foo-video.mkv")
	captureStdout(t, func() {
		p.copyTagsIfConfigured(ctx, mkv, "01 - Foo", "01 - Foo - Foo", "", dir, mkv, map[string]string{"01 - Foo": "01 - Foo.flac"})
	})
	if got := p.Tags(); len(got.Failed) != 1 || len(got.Stopped) != 0 {
		t.Errorf("outcome = %+v, want one failure", got)
	}
}

// With input ended (stdin closed), each video offered a rename is skipped and
// listed, as before the interrupt handling; so is one whose ignore-pattern
// prompt finds input ended, and no pattern is saved for it.
func TestRun_EndOfInputSkips(t *testing.T) {
	for _, input := range []string{"", "i"} {
		t.Run(fmt.Sprintf("input %q", input), func(t *testing.T) {
			root := artistDirs(t, misnamed...)
			ignoreFile := filepath.Join(t.TempDir(), "ignore.json")
			p := NewProcessor(root, ignoreFile, newPrompter(t.Context(), strings.NewReader(input), io.Discard))
			var stats Stats
			var skipped []string
			out := captureStdout(t, func() { stats, skipped, _ = p.Run(t.Context()) })
			if stats.Skipped != 2 || len(skipped) != 2 || stats.Renamed != 0 {
				t.Errorf("stats = %+v, skipped %v; want both skipped", stats, skipped)
			}
			if !strings.Contains(out, "[SKIP] No answer (EOF); kept original name.") {
				t.Errorf("output missing the skip notice:\n%s", out)
			}
			if _, err := os.Stat(ignoreFile); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("ignore file written: %v", err)
			}
		})
	}
}

// A rename the first Ctrl+C lands on is finished, tags and all; the next
// video is not started.
func TestRun_InterruptAfterRenameFinishesIt(t *testing.T) {
	root := artistDirs(t, misnamed...)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	prompter := &stopAtPrompter{answers: []string{"r", "r"}, stopAt: -1}
	p := NewProcessor(root, "", prompter)
	tagger := &fakeTagger{}
	p.tagger, p.timer = tagger, &fakeFileTimer{}
	p.renamer = func(from, to string) error { stop(); return os.Rename(from, to) }
	var stats Stats
	var skipped []string
	out := captureStdout(t, func() { stats, skipped, _ = p.Run(ctx) })
	renamed := filepath.Join(root, "A", "01 - Foo - Foo-video.mkv")
	if stats != (Stats{Renamed: 1}) || len(skipped) != 0 || !exists(t, root, "A/01 - Foo - Foo-video.mkv") || !exists(t, root, "B/01 - Barr.mkv") || exists(t, root, "B/01 - Bar - Bar-video.mkv") {
		t.Errorf("stats = %+v, skipped %v; want only A's video renamed", stats, skipped)
	}
	if strings.Contains(out, "[STOP]") {
		t.Errorf("output has a stop notice:\n%s", out)
	}
	if len(tagger.calls) != 1 || tagger.calls[0].mkvPath != renamed || p.Tags().Copied != 1 {
		t.Errorf("copies = %v, outcome %+v; want the renamed video tagged", tagger.calls, p.Tags())
	}
	if len(prompter.asked) != 1 {
		t.Errorf("asked %d questions, want 1", len(prompter.asked))
	}
	if _, ok := p.touchedArtists["A"]; !ok {
		t.Error("artist A not marked for the Plex refresh")
	}
}

// The first Ctrl+C stops the run before the next video in the same folder.
func TestRun_InterruptStopsWithinFolder(t *testing.T) {
	root := artistDirs(t, "A/01 - Foo.flac", "A/01 - Foo - Foo-video.mkv", "A/02 - Bar.flac", "A/02 - Bar - Bar-video.mkv")
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	tagger := &stoppingTagger{stop: stop}
	p := NewProcessor(root, "", &stopAtPrompter{stopAt: -1})
	p.tagger = tagger
	captureStdout(t, func() { p.Run(ctx) })
	first := filepath.Join(root, "A", "01 - Foo - Foo-video.mkv")
	if len(tagger.calls) != 1 || tagger.calls[0].mkvPath != first {
		t.Errorf("copies = %v, want the first video's only", tagger.calls)
	}
	if got := p.Tags(); got.Copied != 1 || len(got.Stopped) != 0 || len(got.Failed) != 0 {
		t.Errorf("outcome = %+v, want one copied", got)
	}
}

// The audio pass is skipped once the run is interrupted, and says so.
func TestSyncAudio_SkippedAfterInterrupt(t *testing.T) {
	root := artistDirs(t, "A/01 - Foo.flac")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	timer := &fakeFileTimer{}
	if out := captureStdout(t, func() { syncAudio(ctx, root, time.Time{}, timer, "exiftool", nil) }); out != "\nAudio timestamp sync skipped (interrupted)\n" {
		t.Errorf("output = %q, want only the skip notice", out)
	}
	if len(timer.setTimes) != 0 {
		t.Errorf("timestamps set: %v", timer.setTimes)
	}
}

// Without a usable exiftool the audio pass is skipped with a warning naming
// the error, unless the run was interrupted, which takes precedence.
func TestSyncAudio_ExiftoolUnavailable(t *testing.T) {
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	for _, tc := range []struct {
		ctx            context.Context
		stdout, stderr string
	}{
		{t.Context(), "", "Warning: audio timestamp sync disabled: " + exec.ErrDot.Error() + "\n"},
		{cancelled, "\nAudio timestamp sync skipped (interrupted)\n", ""},
	} {
		root := artistDirs(t, "A/01 - Foo.flac")
		timer := &fakeFileTimer{}
		var stdout string
		stderr := captureStderr(t, func() {
			stdout = captureStdout(t, func() { syncAudio(tc.ctx, root, time.Time{}, timer, "", exec.ErrDot) })
		})
		if stdout != tc.stdout || stderr != tc.stderr || len(timer.setTimes) != 0 {
			t.Errorf("stdout %q, stderr %q, set %v; want %q, %q, nothing set", stdout, stderr, timer.setTimes, tc.stdout, tc.stderr)
		}
	}
}

// An audio pass the kill stops part-way reports its counts as interrupted.
func TestSyncAudio_KilledMidPass(t *testing.T) {
	exiftool, readyFile := helperTool(t, "sleep")
	root := artistDirs(t, "A/01 - Foo.mka")
	ctx, stop, kill := newInterruptContext()
	t.Cleanup(kill)
	out := captureStdout(t, func() {
		result := make(chan error, 1)
		go func() {
			syncAudio(ctx, root, time.Time{}, &fakeFileTimer{}, exiftool, nil)
			result <- nil
		}()
		waitReady(t, readyFile, result)
		stop()
		kill()
		_ = awaitErr(t, result)
	})
	if want := "\nAudio timestamps (interrupted): 0 updated, 0 no date, 0 failed, 0 skipped (old)\n"; !strings.HasSuffix(out, want) {
		t.Errorf("output = %q, want it to end %q", out, want)
	}
}

// dateFailingTagger is a fakeTagger whose date read fails on its own (output
// it can't parse) while the kill fires.
type dateFailingTagger struct {
	fakeTagger
	kill func()
}

func (f *dateFailingTagger) MKVDate(context.Context, string) (time.Time, bool, error) {
	f.kill()
	return time.Time{}, false, errors.New("parse mkvmerge output: unexpected end of JSON input")
}

// A date read that fails on its own is a failure, even if the kill fired
// meanwhile: only the kill's own error is a stop.
func TestSyncTimestamps_FailureDuringKillIsAFailure(t *testing.T) {
	ctx, stop, kill := newInterruptContext()
	defer kill()
	stop()
	dir := t.TempDir()
	p := NewProcessor(dir, "", nil)
	p.tagger, p.timer = &dateFailingTagger{kill: kill}, &fakeFileTimer{}
	mkv := filepath.Join(dir, "01 - Foo - Foo-video.mkv")
	captureStdout(t, func() {
		p.copyTagsIfConfigured(ctx, mkv, "01 - Foo", "01 - Foo - Foo", "", dir, mkv, map[string]string{"01 - Foo": "01 - Foo.flac"})
	})
	want := []string{mkv + " (failed: date)"}
	if got := p.Tags(); !slices.Equal(got.Failed, want) || len(got.Stopped) != 0 || got.Copied != 0 {
		t.Errorf("outcome = %+v, want failed %v", got, want)
	}
}

// errPrompter fails every question with err.
type errPrompter struct {
	err   error
	asked int
}

func (p *errPrompter) Ask(string) (string, error) {
	p.asked++
	return "", p.err
}

// A prompt that fails other than at the end of input skips its video, names
// the error, and goes on to the next.
func TestRun_PromptErrorSkips(t *testing.T) {
	root := artistDirs(t, misnamed...)
	prompter := &errPrompter{err: errors.New("read stdin: broken")}
	var stats Stats
	var skipped []string
	out := captureStdout(t, func() { stats, skipped, _ = NewProcessor(root, "", prompter).Run(t.Context()) })
	if stats != (Stats{Skipped: 2}) || len(skipped) != 2 || prompter.asked != 2 {
		t.Errorf("stats = %+v, skipped %v, asked %d; want both skipped", stats, skipped, prompter.asked)
	}
	if !strings.Contains(out, "[SKIP] No answer (read stdin: broken); kept original name.") {
		t.Errorf("output missing the skip notice:\n%s", out)
	}
	if !exists(t, root, "A/01 - Fooo.mkv") || !exists(t, root, "B/01 - Barr.mkv") {
		t.Error("a video was renamed")
	}
}
