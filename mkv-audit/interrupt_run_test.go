package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func init() {
	// The mkvmerge helper stands in for mkvmerge: it answers --identify with one
	// video track, and otherwise writes its -o file, reports ready and sleeps
	// until killed.
	helperModes["mkvmerge"] = func() {
		if slices.Contains(os.Args, "--identify") {
			fmt.Println(`{"tracks":[{"id":0,"type":"video"}]}`)
			return
		}
		if i := slices.Index(os.Args, "-o"); i >= 0 && i+1 < len(os.Args) {
			if err := os.WriteFile(os.Args[i+1], []byte("partial"), 0o644); err != nil {
				panic(err)
			}
		}
		ready()
		time.Sleep(time.Minute)
	}
}

// stopPrompter is a Ctrl+C at the prompt: it stops the run and returns the
// blank answer that accepts a prompt's default.
type stopPrompter struct {
	stop  func()
	asked int
}

func (p *stopPrompter) Ask(string) (string, error) {
	p.asked++
	p.stop()
	return "", context.Canceled
}

// interruptingIdentifier returns info, and on call number at (from 1) first
// stops the run, and kills it too when kill is set, returning
// context.Canceled after a kill as the real one does.
type interruptingIdentifier struct {
	info       *MKVInfo
	at         int64
	stop, kill func()
	calls      atomic.Int64
}

func (f *interruptingIdentifier) Identify(context.Context, string) (*MKVInfo, error) {
	if f.calls.Add(1) != f.at {
		return f.info, nil
	}
	f.stop()
	if f.kill != nil {
		f.kill()
		return nil, fmt.Errorf("identify: %w", context.Canceled)
	}
	return f.info, nil
}

func (f *interruptingIdentifier) ReadTagDate(context.Context, string) (time.Time, bool) {
	return time.Time{}, false
}

// cleanAudio needs no edits; needsLangFix needs one.
var (
	cleanAudio = &MKVInfo{Tracks: []Track{{ID: 0, Type: "audio", Properties: TrackProperties{
		Language: "eng", LanguageIETF: "en-US", CodecID: "A_FLAC", AudioChannels: 6, DefaultTrack: true,
	}}}}
	needsLangFix = &MKVInfo{Tracks: []Track{{ID: 0, Type: "audio", Properties: TrackProperties{
		Language: "en", LanguageIETF: "en", CodecID: "A_AC3", AudioChannels: 2, DefaultTrack: true,
	}}}}
)

// A Ctrl+C before the run starts stops it before anything is read.
func TestRunAll_InterruptedBeforeStart(t *testing.T) {
	dir := t.TempDir()
	makeMKVFile(t, dir, "a.mkv")
	ctx, stop, kill := newInterruptContext()
	t.Cleanup(kill)
	stop()
	ident := &interruptingIdentifier{info: cleanAudio}

	stats, err := RunAll(ctx, dir, t.TempDir(), nil, ident, &fakeEditor{}, &fakePrompter{}, nil, nil, nil, time.Time{})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	if n := ident.calls.Load(); n != 0 || stats.Scanned != 0 {
		t.Errorf("identified %d files, scanned %d; want none", n, stats.Scanned)
	}
}

// A Ctrl+C at the und prompt applies nothing: the blank answer it reads
// would otherwise accept the default language.
func TestRunAll_InterruptAtUndPromptAppliesNothing(t *testing.T) {
	dir := t.TempDir()
	makeMKVFile(t, dir, "a.mkv")
	und := &MKVInfo{Tracks: []Track{{ID: 0, Type: "audio", Properties: TrackProperties{Language: "und", CodecID: "A_AC3", AudioChannels: 2}}}}
	ctx, stop, kill := newInterruptContext()
	t.Cleanup(kill)
	editor := &fakeEditor{}
	p := &stopPrompter{stop: stop}

	var err error
	captureStdout(t, func() {
		_, err = RunAll(ctx, dir, t.TempDir(), nil, &fakeIdentifier{info: und}, editor, p, nil, nil, nil, time.Time{})
	})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	if p.asked != 1 || len(editor.calls) != 0 {
		t.Errorf("asked %d times, applied %v; want one question and no edits", p.asked, editor.calls)
	}
}

// A Ctrl+C at the TMDB prompt saves no ID: the blank answer it reads would
// otherwise accept the top result.
func TestFetchOrigins_InterruptAtPromptSavesNothing(t *testing.T) {
	root, paths := siblingLibrary(t, "Show (2020)", "Show - S01E01.mkv")
	paths = append(paths, addEntry(t, root, "Other (2021)", "Other - S01E01.mkv")...)
	ctx, stop, kill := newInterruptContext()
	t.Cleanup(kill)
	p := &stopPrompter{stop: stop}

	out := captureStdout(t, func() {
		if origins, _ := fetchOrigins(ctx, paths, root, "tv", searchTMDB{}, p); len(origins) != 0 {
			t.Errorf("origins = %v; want none", origins)
		}
	})
	if p.asked != 1 || strings.Contains(out, "no input") || strings.Contains(out, "no match") {
		t.Errorf("asked %d times; want 1, with no 'no input' or 'no match' line:\n%s", p.asked, out)
	}
	if _, err := os.Stat(tvShowCachePath()); !os.IsNotExist(err) {
		t.Errorf("show cache saved; want nothing saved (%v)", err)
	}
}

// A read the second Ctrl+C killed leaves the file unscanned rather than
// failed, and the failure list keeps earlier failures the run never retried.
func TestRunAll_KilledIdentifyIsNotAFailure(t *testing.T) {
	dir, stateDir := t.TempDir(), t.TempDir()
	makeMKVFile(t, dir, "a.mkv")
	// a.mkv is read but killed; old.mkv is outside the scan.
	old := []string{filepath.Join(dir, "a.mkv"), filepath.Join(t.TempDir(), "old.mkv")}
	if err := saveFailedCache(stateDir, old); err != nil {
		t.Fatal(err)
	}
	ctx, stop, kill := newInterruptContext()
	t.Cleanup(kill)
	// Call 1 is the und pass; call 2 is the main pass.
	ident := &interruptingIdentifier{info: cleanAudio, at: 2, stop: stop, kill: kill}

	var stats Stats
	var err error
	out := captureStdout(t, func() {
		stats, err = RunAll(ctx, dir, stateDir, nil, ident, &fakeEditor{}, &fakePrompter{answer: "n"}, nil, nil, nil, time.Time{})
	})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	if stats.Failed != 0 || stats.Scanned != 0 {
		t.Errorf("Failed = %d, Scanned = %d; want 0 and 0", stats.Failed, stats.Scanned)
	}
	if !strings.Contains(out, "[STOP]   a.mkv: interrupted; left unchanged") {
		t.Errorf("missing the stop line:\n%s", out)
	}
	if got := loadFailedCache(stateDir); !slices.Equal(got, old) {
		t.Errorf("failure list = %v, want the untried %v", got, old)
	}
}

// After the second Ctrl+C no edit starts, even for a file already read.
func TestRunAll_NoEditAfterKill(t *testing.T) {
	dir := t.TempDir()
	makeMKVFile(t, dir, "a.mkv")
	ctx, stop, kill := newInterruptContext()
	t.Cleanup(kill)
	ident := &interruptingIdentifier{info: needsLangFix, at: 2, stop: func() { stop(); kill() }}
	editor := &fakeEditor{}

	var stats Stats
	var err error
	out := captureStdout(t, func() {
		stats, err = RunAll(ctx, dir, t.TempDir(), nil, ident, editor, &fakePrompter{}, nil, nil, nil, time.Time{})
	})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	if len(editor.calls) != 0 || stats.Scanned != 0 {
		t.Errorf("applied %v, scanned %d; want no edit and no scan", editor.calls, stats.Scanned)
	}
	if !strings.Contains(out, "[STOP]   a.mkv: interrupted; left unchanged") {
		t.Errorf("missing the stop line:\n%s", out)
	}
}

// An interrupted run takes a failure off the list only once every phase has
// finished that file. It keeps the rest, including one whose file is gone,
// since a walk it cut short can't tell a gone file from an offline drive.
func TestRunAll_InterruptKeepsOnlyUnfinishedFailures(t *testing.T) {
	cases := []struct {
		name string
		// run stops the run in the trim phase and returns the files trimmed.
		run func(ctx context.Context, stop, kill func(), dir, stateDir string, lib *Library, info *MKVInfo) []string
	}{
		{"stop at the trim prompt", func(ctx context.Context, stop, _ func(), dir, stateDir string, lib *Library, info *MKVInfo) []string {
			_, _ = RunAll(ctx, dir, stateDir, lib, &fakeIdentifier{info: info}, &fakeEditor{}, &stopAtPrompter{prefix: "[TRIM]", stop: stop}, nil, &recordingRemuxer{}, nil, time.Time{})
			return nil
		}},
		{"stop during a remux", func(ctx context.Context, stop, _ func(), dir, stateDir string, lib *Library, info *MKVInfo) []string {
			r := &interruptingRemuxer{stop: stop}
			_, _ = RunAll(ctx, dir, stateDir, lib, &fakeIdentifier{info: info}, &fakeEditor{}, &fakePrompter{answer: "a"}, nil, r, nil, time.Time{})
			return r.paths
		}},
		{"kill during a remux", func(ctx context.Context, stop, kill func(), dir, stateDir string, lib *Library, info *MKVInfo) []string {
			r := &interruptingRemuxer{stop: stop, kill: kill}
			_, _ = RunAll(ctx, dir, stateDir, lib, &fakeIdentifier{info: info}, &fakeEditor{}, &fakePrompter{answer: "a"}, nil, r, nil, time.Time{})
			return nil
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir, lib, info := trimLibrary(t)
			stateDir := t.TempDir()
			e1, e2 := filepath.Join(dir, "e1.mkv"), filepath.Join(dir, "e2.mkv")
			gone := filepath.Join(dir, "gone.mkv")
			elsewhere := filepath.Join(t.TempDir(), "x.mkv") // outside the scan
			if err := saveFailedCache(stateDir, []string{e1, e2, gone, elsewhere}); err != nil {
				t.Fatal(err)
			}
			ctx, stop, kill := newInterruptContext()
			t.Cleanup(kill)

			var trimmed []string
			captureStdout(t, func() { trimmed = tc.run(ctx, stop, kill, dir, stateDir, lib, info) })
			var want []string
			for _, p := range []string{e1, e2, gone, elsewhere} {
				if !slices.Contains(trimmed, p) {
					want = append(want, p)
				}
			}
			if got := loadFailedCache(stateDir); !slices.Equal(got, want) {
				t.Errorf("failure list = %v, want %v", got, want)
			}
		})
	}
}

// An earlier failure the run converted, then finished as an MKV, comes off
// the list even if the run is interrupted afterwards.
func TestRunAll_InterruptDropsAFinishedConversion(t *testing.T) {
	dir, stateDir := t.TempDir(), t.TempDir()
	src := filepath.Join(dir, "x.mp4")
	if err := os.WriteFile(src, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := saveFailedCache(stateDir, []string{src}); err != nil {
		t.Fatal(err)
	}
	ctx, stop, kill := newInterruptContext()
	t.Cleanup(kill)
	// Call 1 is the und pass; the Ctrl+C lands during the main pass's read.
	ident := &interruptingIdentifier{info: cleanAudio, at: 2, stop: stop}

	var err error
	captureStdout(t, func() {
		_, err = RunAll(ctx, dir, stateDir, nil, ident, &fakeEditor{}, &fakePrompter{answer: "y"}, nil, nil, &fakeConverter{}, time.Time{})
	})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	if got := loadFailedCache(stateDir); len(got) != 0 {
		t.Errorf("failure list = %v, want it empty", got)
	}
}

// An earlier failure the run converted stays listed if the interrupt stopped
// the trim of its MKV.
func TestRunAll_InterruptKeepsAnUnfinishedConversion(t *testing.T) {
	dir, lib, info := trimLibrary(t)
	stateDir := t.TempDir()
	src := filepath.Join(dir, "x.mp4")
	if err := os.WriteFile(src, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := saveFailedCache(stateDir, []string{src}); err != nil {
		t.Fatal(err)
	}
	ctx, stop, kill := newInterruptContext()
	t.Cleanup(kill)
	p := &stopAtPrompter{prefix: "[TRIM]", stop: stop}

	captureStdout(t, func() {
		_, _ = RunAll(ctx, dir, stateDir, lib, &fakeIdentifier{info: info}, &fakeEditor{}, p, nil, &recordingRemuxer{}, &fakeConverter{}, time.Time{})
	})
	if got := loadFailedCache(stateDir); !slices.Equal(got, []string{src}) {
		t.Errorf("failure list = %v, want [%s]", got, src)
	}
}

// A failure from an interrupted run is listed.
func TestRunAll_InterruptListsANewFailure(t *testing.T) {
	dir, stateDir := t.TempDir(), t.TempDir()
	makeMKVFile(t, dir, "a.mkv")
	ctx, stop, kill := newInterruptContext()
	t.Cleanup(kill)
	// The Ctrl+C lands during the main pass's read; the edit then fails.
	ident := &interruptingIdentifier{info: needsLangFix, at: 2, stop: stop}
	editor := &fakeEditor{err: errors.New("locked")}

	captureStdout(t, func() {
		_, _ = RunAll(ctx, dir, stateDir, nil, ident, editor, &fakePrompter{}, nil, nil, nil, time.Time{})
	})
	if len(editor.calls) != 1 {
		t.Fatalf("applied %v, want the one failing edit", editor.calls)
	}
	if got, want := loadFailedCache(stateDir), filepath.Join(dir, "a.mkv"); !slices.Equal(got, []string{want}) {
		t.Errorf("failure list = %v, want [%s]", got, want)
	}
}

// A file that fails in two phases of one run is listed once.
func TestRunAll_ListsAFailureOnce(t *testing.T) {
	dir, stateDir := t.TempDir(), t.TempDir()
	makeMKVFile(t, dir, "a.mkv")
	und := &MKVInfo{Tracks: []Track{{ID: 0, Type: "audio", Properties: TrackProperties{Language: "und", CodecID: "A_AC3", AudioChannels: 2}}}}
	editor := &fakeEditor{err: errors.New("locked")}

	captureStdout(t, func() {
		_, _ = RunAll(t.Context(), dir, stateDir, nil, &fakeIdentifier{info: und}, editor, &fakePrompter{}, nil, nil, nil, time.Time{})
	})
	if len(editor.calls) != 2 {
		t.Fatalf("applied %v, want the und edit and the main-pass edit", editor.calls)
	}
	if got, want := loadFailedCache(stateDir), filepath.Join(dir, "a.mkv"); !slices.Equal(got, []string{want}) {
		t.Errorf("failure list = %v, want [%s]", got, want)
	}
}

// A file on the failure list that fails again before the interrupt is
// listed once.
func TestRunAll_InterruptListsAFailureOnce(t *testing.T) {
	dir, stateDir := t.TempDir(), t.TempDir()
	makeMKVFile(t, dir, "a.mkv")
	a := filepath.Join(dir, "a.mkv")
	if err := saveFailedCache(stateDir, []string{a}); err != nil {
		t.Fatal(err)
	}
	ctx, stop, kill := newInterruptContext()
	t.Cleanup(kill)
	und := &MKVInfo{Tracks: []Track{{ID: 0, Type: "audio", Properties: TrackProperties{Language: "und", CodecID: "A_AC3", AudioChannels: 2}}}}
	// The und edit fails, then the main pass's read (call 2) is killed.
	ident := &interruptingIdentifier{info: und, at: 2, stop: stop, kill: kill}
	editor := &fakeEditor{err: errors.New("locked")}

	captureStdout(t, func() {
		_, _ = RunAll(ctx, dir, stateDir, nil, ident, editor, &fakePrompter{}, nil, nil, nil, time.Time{})
	})
	if len(editor.calls) != 1 {
		t.Fatalf("applied %v, want the one failing und edit", editor.calls)
	}
	if got := loadFailedCache(stateDir); !slices.Equal(got, []string{a}) {
		t.Errorf("failure list = %v, want [%s]", got, a)
	}
}

// stopAtPrompter answers "n" until a prompt starting with prefix, which it
// answers "y" just as the Ctrl+C lands. It counts the edits made before then.
type stopAtPrompter struct {
	prefix string
	stop   func()
	editor *fakeEditor
	before int // editor calls when the Ctrl+C landed
	asked  []string
}

func (p *stopAtPrompter) Ask(q string) (string, error) {
	p.asked = append(p.asked, q)
	if !strings.HasPrefix(q, p.prefix) {
		return "n", nil
	}
	if p.editor != nil {
		p.before = len(p.editor.calls)
	}
	p.stop()
	return "y", nil
}

// A Ctrl+C landing as a prompt is answered "y" applies nothing more, asks
// nothing more, and keeps the earlier failures of the files it stopped.
func TestRunAll_InterruptAtPromptAppliesNothing(t *testing.T) {
	langFix := func(t *testing.T) (string, *Library, *MKVInfo) {
		t.Helper()
		// The folder's override says Japanese; the tracks say English.
		dir := t.TempDir()
		makeMKVFile(t, dir, "e1.mkv")
		makeMKVFile(t, dir, "e2.mkv")
		return dir, &Library{Path: dir, Overrides: []DirOverride{{Path: ".", IETF: map[string]string{"jpn": "ja-JP"}}}}, &MKVInfo{Tracks: []Track{
			{ID: 0, Type: "video", Properties: TrackProperties{Language: "eng", LanguageIETF: "en-US"}},
			{ID: 1, Type: "audio", Properties: TrackProperties{Language: "eng", LanguageIETF: "en-US", CodecID: "A_AC3", AudioChannels: 6, DefaultTrack: true}},
		}}
	}
	cases := []struct {
		prefix string
		setup  func(t *testing.T) (dir string, lib *Library, info *MKVInfo)
		noTrim bool // run with no remuxer, so no trim phase
	}{
		{"[RETAG]", func(t *testing.T) (string, *Library, *MKVInfo) {
			t.Helper()
			// The only audio track is English in a Japanese library.
			dir := t.TempDir()
			makeMKVFile(t, dir, "e1.mkv")
			makeMKVFile(t, dir, "e2.mkv")
			return dir, &Library{Path: dir, Overrides: []DirOverride{{Path: ".", OriginLang: "jpn"}}}, &MKVInfo{Tracks: []Track{
				{ID: 0, Type: "video", Properties: TrackProperties{Language: "jpn", LanguageIETF: "ja"}},
				{ID: 1, Type: "audio", Properties: TrackProperties{Language: "eng", LanguageIETF: "en-US", CodecID: "A_AC3", AudioChannels: 6, DefaultTrack: true}},
				{ID: 2, Type: "subtitles", Properties: TrackProperties{Language: "fre", LanguageIETF: "fr", CodecID: "S_TEXT/ASS"}},
			}}
		}, false},
		{"[TRIM]", trimLibrary, false},
		{"[LANGFIX]", langFix, false},
		{"[LANGFIX]", langFix, true},
	}
	for _, tc := range cases {
		t.Run(tc.prefix, func(t *testing.T) {
			dir, lib, info := tc.setup(t)
			// Both files failed before; neither gets through this run.
			stateDir := t.TempDir()
			old := []string{filepath.Join(dir, "e1.mkv"), filepath.Join(dir, "e2.mkv")}
			if err := saveFailedCache(stateDir, old); err != nil {
				t.Fatal(err)
			}
			ctx, stop, kill := newInterruptContext()
			t.Cleanup(kill)
			editor := &fakeEditor{}
			p := &stopAtPrompter{prefix: tc.prefix, stop: stop, editor: editor}
			remuxer := &recordingRemuxer{}
			var rm MKVRemuxer = remuxer
			if tc.noTrim {
				rm = nil
			}

			captureStdout(t, func() {
				_, _ = RunAll(ctx, dir, stateDir, lib, &fakeIdentifier{info: info}, editor, p, nil, rm, nil, time.Time{})
			})
			if got := loadFailedCache(stateDir); !slices.Equal(got, old) {
				t.Errorf("failure list = %v, want both kept", got)
			}
			var at int
			for _, q := range p.asked {
				if strings.HasPrefix(q, tc.prefix) {
					at++
				}
			}
			if at != 1 {
				t.Fatalf("asked %d %s prompts, want 1 (asked: %q)", at, tc.prefix, p.asked)
			}
			if !strings.HasPrefix(p.asked[len(p.asked)-1], tc.prefix) {
				t.Errorf("asked %q after the interrupt", p.asked[len(p.asked)-1])
			}
			if len(editor.calls) != p.before || len(remuxer.plans) != 0 {
				t.Errorf("%d edits and %d remuxes after the interrupt; want none", len(editor.calls)-p.before, len(remuxer.plans))
			}
		})
	}
}

// A Ctrl+C at the retry prompt stops before anything is read, and leaves the
// failure list alone, even when the library is offline.
func TestRunAll_InterruptAtRetryPrompt(t *testing.T) {
	for _, offline := range []bool{false, true} {
		t.Run(fmt.Sprintf("offline=%v", offline), func(t *testing.T) {
			dir, stateDir := t.TempDir(), t.TempDir()
			makeMKVFile(t, dir, "a.mkv")
			old := []string{filepath.Join(dir, "a.mkv")}
			if offline {
				dir = filepath.Join(dir, "offline")
				old = []string{filepath.Join(dir, "Show", "a.mkv")}
			}
			if err := saveFailedCache(stateDir, old); err != nil {
				t.Fatal(err)
			}
			ctx, stop, kill := newInterruptContext()
			t.Cleanup(kill)
			ident := &interruptingIdentifier{info: cleanAudio}

			_, err := RunAll(ctx, dir, stateDir, nil, ident, &fakeEditor{}, &stopPrompter{stop: stop}, nil, nil, nil, time.Time{})
			if !errors.Is(err, context.Canceled) {
				t.Errorf("err = %v, want context.Canceled", err)
			}
			if n := ident.calls.Load(); n != 0 {
				t.Errorf("identified %d files, want none", n)
			}
			if got := loadFailedCache(stateDir); !slices.Equal(got, old) {
				t.Errorf("failure list = %v, want it unchanged", got)
			}
		})
	}
}

// stoppingTMDB is searchTMDB with a Ctrl+C landing during the origin lookup.
// With cut set the lookup ends with the interrupt; otherwise it completes.
type stoppingTMDB struct {
	searchTMDB
	stop     func()
	cut      bool
	searches *int
}

func (f stoppingTMDB) SearchTV(ctx context.Context, title, year string) ([]TVSearchCandidate, error) {
	*f.searches++
	return f.searchTMDB.SearchTV(ctx, title, year)
}

func (f stoppingTMDB) GetTVOriginByID(ctx context.Context, id string) (OriginInfo, bool, error) {
	f.stop()
	if f.cut {
		return OriginInfo{}, false, fmt.Errorf("get: %w", context.Canceled)
	}
	return f.searchTMDB.GetTVOriginByID(ctx, id)
}

// A confirmed ID is saved if its lookup finished before the Ctrl+C took
// effect, and not if the Ctrl+C cut it short. No later show is looked up.
func TestFetchOrigins_InterruptDuringLookup(t *testing.T) {
	for _, cut := range []bool{false, true} {
		t.Run(fmt.Sprintf("cut=%v", cut), func(t *testing.T) {
			root, paths := siblingLibrary(t, "Show (2020)", "Show - S01E01.mkv")
			paths = append(paths, addEntry(t, root, "Zed (2021)", "Zed - S01E01.mkv")...)
			ctx, stop, kill := newInterruptContext()
			t.Cleanup(kill)
			p := &scriptPrompter{answers: []string{"y", "y"}}
			var searches int

			var origins map[string]OriginInfo
			out := captureStdout(t, func() {
				origins, _ = fetchOrigins(ctx, paths, root, "tv", stoppingTMDB{stop: stop, cut: cut, searches: &searches}, p)
			})
			if len(p.asked) != 1 || searches != 1 {
				t.Errorf("asked %d times and searched %d; want 1 and 1", len(p.asked), searches)
			}
			if strings.Contains(out, "canceled") {
				t.Errorf("the interrupt was reported as a TMDB error:\n%s", out)
			}
			show := filepath.Join(root, "Show (2020)")
			_, statErr := os.Stat(tvShowCachePath())
			if cut {
				if len(origins) != 0 || !os.IsNotExist(statErr) {
					t.Errorf("origins = %v, cache err = %v; want nothing found or saved", origins, statErr)
				}
				return
			}
			if origins["Show (2020)"].OrigLang != "ja" {
				t.Errorf("origins = %v, want Show's", origins)
			}
			if got := string(readSibling(t, tvShowCachePath())[show]); got != `"77"` {
				t.Errorf("saved %s for Show, want \"77\"", got)
			}
		})
	}
}

// After one Ctrl+C a file already read is still edited, so it isn't left
// with half its fixes.
func TestRunAll_EditFinishesAfterStop(t *testing.T) {
	dir := t.TempDir()
	makeMKVFile(t, dir, "a.mkv")
	ctx, stop, kill := newInterruptContext()
	t.Cleanup(kill)
	ident := &interruptingIdentifier{info: needsLangFix, at: 2, stop: stop}
	editor := &fakeEditor{}

	var stats Stats
	captureStdout(t, func() {
		stats, _ = RunAll(ctx, dir, t.TempDir(), nil, ident, editor, &fakePrompter{}, nil, nil, nil, time.Time{})
	})
	if len(editor.calls) != 1 || stats.Fixed != 1 {
		t.Errorf("applied %v, fixed %d; want the read file edited", editor.calls, stats.Fixed)
	}
}

// A Ctrl+C in the main pass starts no more files than are already running.
func TestRunAll_InterruptStopsStartingFiles(t *testing.T) {
	dir := t.TempDir()
	n := 4*runtime.NumCPU() + 4
	for i := range n {
		makeMKVFile(t, dir, fmt.Sprintf("%03d.mkv", i))
	}
	ctx, stop, kill := newInterruptContext()
	t.Cleanup(kill)
	// The und pass reads all n; the main pass's first read stops the run.
	ident := &interruptingIdentifier{info: cleanAudio, at: int64(n) + 1, stop: stop}

	var stats Stats
	var err error
	captureStdout(t, func() {
		stats, err = RunAll(ctx, dir, t.TempDir(), nil, ident, &fakeEditor{}, &fakePrompter{}, nil, nil, nil, time.Time{})
	})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	if extra := ident.calls.Load() - int64(n); extra > int64(runtime.NumCPU()) || stats.Scanned > runtime.NumCPU() {
		t.Errorf("main pass read %d files and scanned %d after the interrupt; want at most %d", extra, stats.Scanned, runtime.NumCPU())
	}
}

// interruptingRemuxer stops the run during its first remux. With kill set it
// also kills it and reports the interrupt, as a killed mkvmerge does.
type interruptingRemuxer struct {
	stop, kill func()
	calls      int
	paths      []string // the files it remuxed
}

func (r *interruptingRemuxer) Remux(_ context.Context, path string, _ *TrimPlan, _ MKVInfo) error {
	r.calls++
	if r.calls == 1 {
		r.stop()
		if r.kill != nil {
			r.kill()
			return fmt.Errorf("mkvmerge: %w", context.Canceled)
		}
	}
	r.paths = append(r.paths, path)
	return nil
}

// trimLibrary is two episodes whose French subtitles a jpn-origin library trims.
func trimLibrary(t *testing.T) (dir string, lib *Library, info *MKVInfo) {
	t.Helper()
	dir = t.TempDir()
	makeMKVFile(t, dir, "e1.mkv")
	makeMKVFile(t, dir, "e2.mkv")
	lib = &Library{Path: dir, Overrides: []DirOverride{{Path: ".", OriginLang: "jpn"}}}
	info = &MKVInfo{Tracks: []Track{
		{ID: 0, Type: "video", Properties: TrackProperties{Language: "jpn", LanguageIETF: "ja"}},
		{ID: 1, Type: "audio", Properties: TrackProperties{Language: "jpn", LanguageIETF: "ja", CodecID: "A_AC3", AudioChannels: 6, DefaultTrack: true}},
		{ID: 2, Type: "subtitles", Properties: TrackProperties{Language: "fre", LanguageIETF: "fr", CodecID: "S_TEXT/ASS"}},
	}}
	return dir, lib, info
}

// A Ctrl+C during a remux lets it finish and starts no other.
func TestRunAll_InterruptStopsBeforeNextRemux(t *testing.T) {
	dir, lib, info := trimLibrary(t)
	ctx, stop, kill := newInterruptContext()
	t.Cleanup(kill)
	remuxer := &interruptingRemuxer{stop: stop}

	var stats Stats
	captureStdout(t, func() {
		stats, _ = RunAll(ctx, dir, t.TempDir(), lib, &fakeIdentifier{info: info}, &fakeEditor{}, &fakePrompter{answer: "a"}, nil, remuxer, nil, time.Time{})
	})
	if remuxer.calls != 1 || stats.Trimmed != 1 {
		t.Errorf("remuxed %d, trimmed %d; want 1 and 1", remuxer.calls, stats.Trimmed)
	}
}

// A remux the second Ctrl+C killed is reported as stopped, not failed.
func TestRunAll_KilledRemuxIsNotAFailure(t *testing.T) {
	dir, lib, info := trimLibrary(t)
	ctx, stop, kill := newInterruptContext()
	t.Cleanup(kill)
	remuxer := &interruptingRemuxer{stop: stop, kill: kill}

	var stats Stats
	out := captureStdout(t, func() {
		stats, _ = RunAll(ctx, dir, t.TempDir(), lib, &fakeIdentifier{info: info}, &fakeEditor{}, &fakePrompter{answer: "a"}, nil, remuxer, nil, time.Time{})
	})
	if stats.Failed != 0 || stats.Trimmed != 0 || remuxer.calls != 1 {
		t.Errorf("Failed = %d, Trimmed = %d, remuxes = %d; want 0, 0, 1", stats.Failed, stats.Trimmed, remuxer.calls)
	}
	if strings.Count(out, ".mkv: interrupted; left unchanged") != 1 { // trim order follows the parallel scan
		t.Errorf("missing the stop line:\n%s", out)
	}
}

// killingConverter kills the run during its first conversion.
type killingConverter struct {
	stop, kill func()
	calls      int
}

func (c *killingConverter) ConvertToMKV(context.Context, string) (string, error) {
	c.calls++
	c.stop()
	c.kill()
	return "", fmt.Errorf("mkvmerge: %w", context.Canceled)
}

// A conversion the second Ctrl+C killed isn't a failure, and no other starts.
func TestConvertAll_KilledIsNotAFailure(t *testing.T) {
	ctx, stop, kill := newInterruptContext()
	t.Cleanup(kill)
	conv := &killingConverter{stop: stop, kill: kill}
	var stats Stats

	var out []string
	printed := captureStdout(t, func() {
		out, _ = convertAll(ctx, []string{"a.mp4", "b.mp4", "c.mkv"}, conv, &stats)
	})
	if conv.calls != 1 || stats.Failed != 0 || stats.Converted != 0 {
		t.Errorf("conversions %d, Failed %d, Converted %d; want 1, 0, 0", conv.calls, stats.Failed, stats.Converted)
	}
	if !slices.Equal(out, []string{"c.mkv"}) {
		t.Errorf("kept %v, want only c.mkv", out)
	}
	if !strings.Contains(printed, "[STOP]   a.mp4: interrupted; left unchanged") {
		t.Errorf("missing the stop line:\n%s", printed)
	}
}

// waitReady waits for the helper's ready file, failing if result ends first.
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

// fakeMKVMerge points a runner's mkvmerge at the test binary's helper mode.
func fakeMKVMerge(t *testing.T, mode string) (r *realMKVRunner, readyFile string) {
	t.Helper()
	readyFile = filepath.Join(t.TempDir(), "ready")
	t.Setenv(helperEnv, mode)
	t.Setenv(readyEnv, readyFile)
	return &realMKVRunner{mkvmerge: os.Args[0]}, readyFile
}

// mkvmerge's read outlives the first Ctrl+C; the second kills it and Identify
// reports the interrupt.
func TestIdentify_KilledIsTheInterrupt(t *testing.T) {
	r, readyFile := fakeMKVMerge(t, "sleep")
	ctx, stop, kill := newInterruptContext()
	t.Cleanup(kill)
	result := make(chan error, 1)
	go func() {
		_, err := r.Identify(ctx, "a.mkv")
		result <- err
	}()
	waitReady(t, readyFile, result)

	stop()
	wantRunning(t, result)
	kill()
	wantKilled(t, result)
}

// A remux the second Ctrl+C kills leaves the file as it was and no temp file.
func TestRemux_KilledLeavesFile(t *testing.T) {
	r, readyFile := fakeMKVMerge(t, "mkvmerge")
	dir := t.TempDir()
	src := filepath.Join(dir, "a.mkv")
	if err := os.WriteFile(src, []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, stop, kill := newInterruptContext()
	t.Cleanup(kill)
	result := make(chan error, 1)
	go func() { result <- r.Remux(ctx, src, &TrimPlan{}, MKVInfo{}) }()
	waitReady(t, readyFile, result)

	stop()
	wantRunning(t, result)
	kill()
	wantKilled(t, result)
	if got, err := os.ReadFile(src); err != nil || string(got) != "original" {
		t.Errorf("file = %q, %v; want it unchanged", got, err)
	}
	assertOnly(t, dir, "a.mkv")
}

// mkvmerge's mux outlives the first Ctrl+C; the second kills it, and mux
// reports the interrupt, not the warnings a Windows exit code 1 would mean.
func TestMux_KilledIsTheInterrupt(t *testing.T) {
	r, readyFile := fakeMKVMerge(t, "mkvmerge")
	dir := t.TempDir()
	ctx, stop, kill := newInterruptContext()
	t.Cleanup(kill)
	result := make(chan error, 1)
	go func() { result <- r.mux(ctx, filepath.Join(dir, "a.mp4"), filepath.Join(dir, "a.mkv")) }()
	waitReady(t, readyFile, result)

	stop()
	wantRunning(t, result)
	kill()
	wantKilled(t, result)
}

// mkvextract outlives the first Ctrl+C and the second kills it.
func TestReadTagDate_Killed(t *testing.T) {
	readyFile := filepath.Join(t.TempDir(), "ready")
	t.Setenv(helperEnv, "sleep")
	t.Setenv(readyEnv, readyFile)
	ctx, stop, kill := newInterruptContext()
	t.Cleanup(kill)
	result := make(chan error, 1)
	go func() {
		if _, ok := readTagDateFromMKA(ctx, os.Args[0], "a.mka"); ok {
			result <- errors.New("found a date")
			return
		}
		result <- context.Canceled // what wantKilled looks for
	}()
	waitReady(t, readyFile, result)

	stop()
	wantRunning(t, result)
	kill()
	wantKilled(t, result)
}

// matchEditor records edits, and stops the run on the first edit holding match.
type matchEditor struct {
	match string
	stop  func()
	hits  int
}

func (e *matchEditor) Apply(_ string, edits []string) error {
	if slices.ContainsFunc(edits, func(s string) bool { return strings.Contains(s, e.match) }) {
		e.hits++
		if e.hits == 1 {
			e.stop()
		}
	}
	return nil
}

// After "a" (all) at a prompt, a Ctrl+C during an edit starts no more.
func TestRunAll_InterruptStopsAutoAll(t *testing.T) {
	cases := []struct {
		prompt, match string
		lib           func(dir string) *Library
		info          *MKVInfo
		kept          int // earlier failures still listed: those not finished
	}{
		{"[UND]", "language=eng", func(string) *Library { return nil }, &MKVInfo{Tracks: []Track{
			{ID: 0, Type: "audio", Properties: TrackProperties{Language: "und", CodecID: "A_AC3", AudioChannels: 2}},
		}}, 3},
		{"[LANGFIX]", "language=jpn", func(dir string) *Library {
			return &Library{Path: dir, Overrides: []DirOverride{{Path: ".", IETF: map[string]string{"jpn": "ja-JP"}}}}
		}, &MKVInfo{Tracks: []Track{
			{ID: 0, Type: "video", Properties: TrackProperties{Language: "eng", LanguageIETF: "en-US"}},
			{ID: 1, Type: "audio", Properties: TrackProperties{Language: "eng", LanguageIETF: "en-US", CodecID: "A_AC3", AudioChannels: 6, DefaultTrack: true}},
		}}, 2},
	}
	for _, tc := range cases {
		t.Run(tc.prompt, func(t *testing.T) {
			dir, stateDir := t.TempDir(), t.TempDir()
			var old []string
			for _, f := range []string{"a.mkv", "b.mkv", "c.mkv"} {
				makeMKVFile(t, dir, f)
				old = append(old, filepath.Join(dir, f))
			}
			if err := saveFailedCache(stateDir, old); err != nil {
				t.Fatal(err)
			}
			ctx, stop, kill := newInterruptContext()
			t.Cleanup(kill)
			ed := &matchEditor{match: tc.match, stop: stop}
			p := &prefixPrompter{answers: map[string]string{tc.prompt: "a"}}

			captureStdout(t, func() {
				_, _ = RunAll(ctx, dir, stateDir, tc.lib(dir), &fakeIdentifier{info: tc.info}, ed, p, nil, nil, nil, time.Time{})
			})
			if p.count(tc.prompt) != 1 || ed.hits != 1 {
				t.Errorf("asked %d %s prompts, made %d %s edits; want 1 and only the one in progress", p.count(tc.prompt), tc.prompt, ed.hits, tc.match)
			}
			if got := loadFailedCache(stateDir); len(got) != tc.kept {
				t.Errorf("failure list = %v, want %d of %v", got, tc.kept, old)
			}
		})
	}
}

// A conversion the second Ctrl+C kills leaves the source and makes no MKV.
func TestConvertToMKV_KilledLeavesSource(t *testing.T) {
	r, readyFile := fakeMKVMerge(t, "mkvmerge")
	dir := t.TempDir()
	src := filepath.Join(dir, "a.mp4")
	if err := os.WriteFile(src, []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, stop, kill := newInterruptContext()
	t.Cleanup(kill)
	result := make(chan error, 1)
	go func() {
		_, err := r.ConvertToMKV(ctx, src)
		result <- err
	}()
	waitReady(t, readyFile, result)

	stop()
	wantRunning(t, result)
	kill()
	wantKilled(t, result)
	assertOnly(t, dir, "a.mp4")
}

// A TMDB request in flight ends with the Ctrl+C, and the error still hides
// the API key.
func TestGetTMDB_InterruptEndsRequest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	c := &httpTMDBOriginClient{apiKey: "secret", client: srv.Client()}
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(50*time.Millisecond, cancel)

	result := make(chan error, 1)
	go func() {
		resp, err := c.getTMDB(ctx, srv.URL+"/3/tv/1?api_key=secret")
		if err == nil {
			resp.Body.Close()
		}
		result <- err
	}()
	err := awaitErr(t, result)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	if err != nil && strings.Contains(err.Error(), "secret") {
		t.Errorf("err = %v shows the API key", err)
	}
}

func TestFinish(t *testing.T) {
	cases := []struct {
		name      string
		err       error
		wantCode  int
		wantLabel string
	}{
		{"done", nil, 0, "FINAL SUMMARY"},
		{"interrupted", fmt.Errorf("walk: %w", context.Canceled), 130, "INTERRUPTED"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var w strings.Builder
			if code := finish(&w, Stats{Fixed: 3}, tc.err); code != tc.wantCode {
				t.Errorf("exit code = %d, want %d", code, tc.wantCode)
			}
			if !strings.Contains(w.String(), "=\n"+tc.wantLabel+"\n=") || !strings.Contains(w.String(), "Total Fixed:            3") {
				t.Errorf("summary = %q, want it headed %q with the counts", w.String(), tc.wantLabel)
			}
		})
	}
}

func TestPrompter_Answers(t *testing.T) {
	cases := []struct{ input, want string }{{"y\n", "y"}, {" a \r\n", "a"}, {"\n", ""}, {"en-GB", "en-GB"}}
	for _, tc := range cases {
		var w strings.Builder
		got, err := newPrompter(t.Context(), strings.NewReader(tc.input), &w).Ask("fix? ")
		if err != nil || got != tc.want {
			t.Errorf("answer %q = %q, %v; want %q", tc.input, got, err, tc.want)
		}
		if w.String() != "fix? " {
			t.Errorf("question written as %q", w.String())
		}
	}
}

// EOF with no answer and no interrupt is an error.
func TestPrompter_EOF(t *testing.T) {
	if _, err := newPrompter(t.Context(), strings.NewReader(""), io.Discard).Ask("q"); !errors.Is(err, io.EOF) {
		t.Errorf("error = %v, want io.EOF", err)
	}
}

// Once input has ended, later prompts still print their question but return
// io.EOF at once: only the first waits for an interrupt.
func TestPrompter_EOFSticks(t *testing.T) {
	var w strings.Builder
	p := newPrompter(t.Context(), strings.NewReader("y"), &w)
	if got, err := p.Ask("1 "); got != "y" || err != nil {
		t.Fatalf("last line without a newline = %q, %v; want y", got, err)
	}
	start := time.Now()
	for _, q := range []string{"2 ", "3 ", "4 ", "5 "} {
		if _, err := p.Ask(q); !errors.Is(err, io.EOF) {
			t.Fatalf("Ask(%q) error = %v, want io.EOF", q, err)
		}
	}
	if d := time.Since(start); d > 2*eofGrace {
		t.Errorf("4 prompts after EOF took %v; want one eofGrace at most", d)
	}
	if w.String() != "1 2 3 4 5 " {
		t.Errorf("questions written as %q", w.String())
	}
}

// An interrupt stops a prompt that is waiting for an answer.
func TestPrompter_InterruptWhileWaiting(t *testing.T) {
	r, w := io.Pipe()
	t.Cleanup(func() { w.Close() })
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(50*time.Millisecond, cancel)

	result := make(chan error, 1)
	go func() {
		_, err := newPrompter(ctx, r, io.Discard).Ask("q")
		result <- err
	}()
	if err := awaitErr(t, result); !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
}

// awaitErr returns result's error, failing the test if none comes in 5s.
func awaitErr(t *testing.T, result <-chan error) error {
	t.Helper()
	select {
	case err := <-result:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("still waiting after the interrupt")
		return nil
	}
}

// An EOF that beats the interrupt it came from (Windows' Ctrl+C) is still
// reported as the interrupt.
func TestPrompter_EOFBeforeInterrupt(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(eofGrace/5, cancel)

	if _, err := newPrompter(ctx, strings.NewReader(""), io.Discard).Ask("q"); !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
}

// A prompt after the interrupt asks nothing.
func TestPrompter_InterruptBeforeQuestion(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var w strings.Builder
	if _, err := newPrompter(ctx, strings.NewReader("y\n"), &w).Ask("q"); !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
	if w.Len() != 0 {
		t.Errorf("question written as %q after the interrupt", w.String())
	}
}
