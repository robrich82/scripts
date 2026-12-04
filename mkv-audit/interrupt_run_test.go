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
	// mkvmerge stands in for mkvmerge: it answers --identify with one video
	// track, and otherwise says it's ready and sleeps until killed.
	helperModes["mkvmerge"] = func() {
		if slices.Contains(os.Args, "--identify") {
			fmt.Println(`{"tracks":[{"id":0,"type":"video"}]}`)
			return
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
	if p.asked != 1 || strings.Contains(out, "no input") {
		t.Errorf("asked %d times; want 1, with no 'no input' line:\n%s", p.asked, out)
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
	old := filepath.Join(dir, "old.mkv")
	if err := saveFailedCache(stateDir, []string{old}); err != nil {
		t.Fatal(err)
	}
	ctx, stop, kill := newInterruptContext()
	t.Cleanup(kill)
	// Call 1 is the und pass; call 2 is the main pass.
	ident := &interruptingIdentifier{info: cleanAudio, at: 2, stop: stop, kill: kill}

	var stats Stats
	var err error
	captureStdout(t, func() {
		stats, err = RunAll(ctx, dir, stateDir, nil, ident, &fakeEditor{}, &fakePrompter{answer: "n"}, nil, nil, nil, time.Time{})
	})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	if stats.Failed != 0 || stats.Scanned != 0 {
		t.Errorf("Failed = %d, Scanned = %d; want 0 and 0", stats.Failed, stats.Scanned)
	}
	if got := loadFailedCache(stateDir); !slices.Equal(got, []string{old}) {
		t.Errorf("failure list = %v, want the untried %v", got, []string{old})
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

	stats, err := RunAll(ctx, dir, t.TempDir(), nil, ident, editor, &fakePrompter{}, nil, nil, nil, time.Time{})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	if len(editor.calls) != 0 || stats.Scanned != 0 {
		t.Errorf("applied %v, scanned %d; want no edit and no scan", editor.calls, stats.Scanned)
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
}

func (r *interruptingRemuxer) Remux(context.Context, string, *TrimPlan, MKVInfo) error {
	r.calls++
	if r.calls > 1 {
		return nil
	}
	r.stop()
	if r.kill != nil {
		r.kill()
		return fmt.Errorf("mkvmerge: %w", context.Canceled)
	}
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
		out = convertAll(ctx, []string{"a.mp4", "b.mp4", "c.mkv"}, conv, &stats)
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
func waitReady[T any](t *testing.T, readyFile string, result <-chan T) {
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
	assertNoTempFiles(t, dir)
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
	if _, err := os.Stat(src); err != nil {
		t.Errorf("source gone: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "a.mkv")); !os.IsNotExist(err) {
		t.Errorf("a.mkv exists after the kill (%v)", err)
	}
	assertNoTempFiles(t, dir)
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

	resp, err := c.getTMDB(ctx, srv.URL+"/3/tv/1?api_key=secret")
	if err == nil {
		resp.Body.Close()
	}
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

// EOF with no answer and no interrupt is an error, as it was.
func TestPrompter_EOF(t *testing.T) {
	if _, err := newPrompter(t.Context(), strings.NewReader(""), io.Discard).Ask("q"); !errors.Is(err, io.EOF) {
		t.Errorf("error = %v, want io.EOF", err)
	}
}

// An interrupt stops a prompt that is waiting for an answer.
func TestPrompter_InterruptWhileWaiting(t *testing.T) {
	r, w := io.Pipe()
	t.Cleanup(func() { w.Close() })
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(50*time.Millisecond, cancel)

	if _, err := newPrompter(ctx, r, io.Discard).Ask("q"); !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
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
