package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// cbzDir puts a.cbz holding firstPages and b.cbz holding secondPages into one
// directory, returning the directory and the two paths in walk order.
func cbzDir(t *testing.T, firstPages, secondPages []zipEntry) (dir, first, second string) {
	t.Helper()
	dir = t.TempDir()
	first, second = filepath.Join(dir, "a.cbz"), filepath.Join(dir, "b.cbz")
	for path, pages := range map[string][]zipEntry{first: firstPages, second: secondPages} {
		if err := os.Rename(makeCBZ(t, pages), path); err != nil {
			t.Fatal(err)
		}
	}
	return dir, first, second
}

// onePage and twoPages need one and two conversions respectively.
var (
	onePage  = []zipEntry{{"001.webp", fakeNonImage()}, {"002.png", portrait}}
	twoPages = []zipEntry{{"001.webp", fakeNonImage()}, {"002.webp", fakeNonImage()}, {"003.png", portrait}}
)

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func noPrompt(string) (bool, error) { return false, nil }

// cancelOnConvert returns a context and a converter that cancels it on its
// first call, then returns res and err; calls counts its calls.
func cancelOnConvert(t *testing.T, res []byte, err error) (ctx context.Context, calls *int) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	calls = new(int)
	stubConvert(t, func(context.Context, []byte) ([]byte, error) {
		*calls++
		cancel()
		return res, err
	})
	return ctx, calls
}

// An interrupt stops at the next page: the file it is in is left as it was and
// not counted as an error, and no later file is touched.
func TestRun_InterruptStopsBetweenPages(t *testing.T) {
	dir, first, second := cbzDir(t, twoPages, twoPages)
	firstBefore, secondBefore := readFile(t, first), readFile(t, second)
	ctx, calls := cancelOnConvert(t, portrait, nil)

	got, err := run(ctx, dir, options{}, noPrompt)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("run error = %v, want context.Canceled", err)
	}
	if got != (tally{}) {
		t.Errorf("tally = %+v, want zero", got)
	}
	if *calls != 1 {
		t.Errorf("convertImage called %d times, want 1", *calls)
	}
	if !bytes.Equal(readFile(t, first), firstBefore) {
		t.Error("file stopped part-way was rewritten")
	}
	if !bytes.Equal(readFile(t, second), secondBefore) {
		t.Error("file after the interrupt was processed")
	}
}

// An interrupt during a file's last conversion lets that file finish, then
// stops the walk before the next one. The next one needs no conversion, so
// only the walk's own check can stop it.
func TestRun_InterruptStopsBeforeNextFile(t *testing.T) {
	dir, first, second := cbzDir(t, onePage, []zipEntry{{"001.png", portrait}, {"002.png", portrait}})
	firstBefore, secondBefore := readFile(t, first), readFile(t, second)
	ctx, _ := cancelOnConvert(t, portrait, nil)

	got, err := run(ctx, dir, options{}, noPrompt)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("run error = %v, want context.Canceled", err)
	}
	if got != (tally{needsFix: 1}) {
		t.Errorf("tally = %+v, want needsFix 1", got)
	}
	if bytes.Equal(readFile(t, first), firstBefore) {
		t.Error("file in progress at the interrupt was not finished")
	}
	if !bytes.Equal(readFile(t, second), secondBefore) {
		t.Error("file after the interrupt was processed")
	}
}

// An interrupt during the only file still reports the interrupt.
func TestRun_InterruptOnLastFile(t *testing.T) {
	dir := filepath.Dir(makeCBZ(t, onePage))
	ctx, _ := cancelOnConvert(t, portrait, nil)

	got, err := run(ctx, dir, options{}, noPrompt)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("run error = %v, want context.Canceled", err)
	}
	if got != (tally{needsFix: 1}) {
		t.Errorf("tally = %+v, want needsFix 1", got)
	}
}

// A real failure that coincides with the interrupt is still counted.
func TestRun_FailureDuringInterruptIsCounted(t *testing.T) {
	dir, _, second := cbzDir(t, onePage, onePage)
	secondBefore := readFile(t, second)
	ctx, _ := cancelOnConvert(t, nil, errUnrecognisedFormat)

	got, err := run(ctx, dir, options{}, noPrompt)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("run error = %v, want context.Canceled", err)
	}
	if got != (tally{errCount: 1}) {
		t.Errorf("tally = %+v, want errCount 1", got)
	}
	if !bytes.Equal(readFile(t, second), secondBefore) {
		t.Error("file after the interrupt was processed")
	}
}

// A conversion the second Ctrl+C killed fails with the interrupt, wrapped by
// magickToPNG and processCBZ: its comic is left unchanged and not counted.
func TestRun_KilledConversionIsTheInterrupt(t *testing.T) {
	dir, first, second := cbzDir(t, onePage, onePage)
	firstBefore, secondBefore := readFile(t, first), readFile(t, second)
	ctx, _ := cancelOnConvert(t, nil, fmt.Errorf("magick: %w: killed", context.Canceled))

	got, err := run(ctx, dir, options{}, noPrompt)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("run error = %v, want context.Canceled", err)
	}
	if got != (tally{}) {
		t.Errorf("tally = %+v, want zero", got)
	}
	if !bytes.Equal(readFile(t, first), firstBefore) || !bytes.Equal(readFile(t, second), secondBefore) {
		t.Error("a comic was rewritten after the kill")
	}
}

// A context cancelled before the walk processes nothing.
func TestRun_CancelledBeforeStart(t *testing.T) {
	dir, _, _ := cbzDir(t, onePage, onePage)
	forbidConvert(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	got, err := run(ctx, dir, options{}, noPrompt)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("run error = %v, want context.Canceled", err)
	}
	if got != (tally{}) {
		t.Errorf("tally = %+v, want zero", got)
	}
}

// --check and --dry-run count both files without converting or rewriting either.
func TestRun_CheckAndDryRunLeaveFiles(t *testing.T) {
	for name, o := range map[string]options{"check": {check: true}, "dry-run": {dryRun: true}} {
		t.Run(name, func(t *testing.T) {
			dir, first, second := cbzDir(t, onePage, onePage)
			firstBefore, secondBefore := readFile(t, first), readFile(t, second)
			forbidConvert(t)

			got, err := run(t.Context(), dir, o, noPrompt)
			if err != nil {
				t.Fatalf("run: %v", err)
			}
			if got != (tally{needsFix: 2}) {
				t.Errorf("tally = %+v, want needsFix 2", got)
			}
			if !bytes.Equal(readFile(t, first), firstBefore) || !bytes.Equal(readFile(t, second), secondBefore) {
				t.Error("a dry run rewrote a file")
			}
		})
	}
}

// The same run with no interrupt converts both files, so the interrupt tests
// stop because of the cancel and not because of their stubs.
func TestRun_ProcessesEveryFile(t *testing.T) {
	dir, _, _ := cbzDir(t, twoPages, twoPages)
	stubConvert(t, func(context.Context, []byte) ([]byte, error) { return portrait, nil })

	got, err := run(t.Context(), dir, options{}, noPrompt)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if got != (tally{needsFix: 2}) {
		t.Errorf("tally = %+v, want needsFix 2", got)
	}
}

// A .cbz that is really a RAR is renamed to .cbr. --check counts it as renamed
// but leaves it, and an existing .cbr leaves it in place, counted as an error.
func TestRun_RenamesMisnamedArchive(t *testing.T) {
	rar := []byte("Rar!\x1a\x07\x00rest")
	cases := []struct {
		name     string
		o        options
		existing bool
		want     tally
		wantExt  string
	}{
		{"rename", options{}, false, tally{renamed: 1}, ".cbr"},
		{"check", options{check: true}, false, tally{renamed: 1}, ".cbz"},
		{"target exists", options{}, true, tally{errCount: 1}, ".cbz"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "x.cbz"), rar, 0o644); err != nil {
				t.Fatal(err)
			}
			if tc.existing {
				if err := os.WriteFile(filepath.Join(dir, "x.cbr"), nil, 0o644); err != nil {
					t.Fatal(err)
				}
			}

			got, err := run(t.Context(), dir, tc.o, noPrompt)
			if err != nil {
				t.Fatalf("run: %v", err)
			}
			if got != tc.want {
				t.Errorf("tally = %+v, want %+v", got, tc.want)
			}
			if b, err := os.ReadFile(filepath.Join(dir, "x"+tc.wantExt)); err != nil || !bytes.Equal(b, rar) {
				t.Errorf("archive not at x%s: %v", tc.wantExt, err)
			}
		})
	}
}

func TestPrintSummary(t *testing.T) {
	tl := tally{needsFix: 3, renamed: 1, errCount: 2}
	cases := []struct {
		label string
		o     options
		want  string
	}{
		{"Done", options{}, "\nDone — processed: 3  renamed: 1  errors: 2\n"},
		{"Interrupted", options{dryRun: true}, "\nInterrupted — would process: 3  would rename: 1  errors: 2\n"},
		{"Done", options{check: true, dryRun: true}, "\nDone — needs fixing: 3  renamed: 1  errors: 2\n"},
	}
	for _, tc := range cases {
		var b strings.Builder
		printSummary(&b, tc.label, tc.o, tl)
		if b.String() != tc.want {
			t.Errorf("printSummary(%q, %+v) = %q, want %q", tc.label, tc.o, b.String(), tc.want)
		}
	}
}

// An interrupt at --update-cover's prompt leaves that comic as it was and
// prompts for no later one.
func TestRun_InterruptAtCoverPrompt(t *testing.T) {
	// Each comic's cover is 100×200 and cover.jpg is 150×100, so both prompt.
	covered := []zipEntry{{"cover.png", makePNG(100, 200)}, {"p001.png", makePNG(100, 200)}}
	dir, first, second := cbzDir(t, covered, covered)
	if err := os.WriteFile(filepath.Join(dir, "cover.jpg"), makePNG(150, 100), 0o644); err != nil {
		t.Fatal(err)
	}
	firstBefore, secondBefore := readFile(t, first), readFile(t, second)
	prompts := 0
	prompt := func(string) (bool, error) {
		prompts++
		return false, context.Canceled
	}

	got, err := run(t.Context(), dir, options{updateCover: true}, prompt)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("run error = %v, want context.Canceled", err)
	}
	if got != (tally{}) {
		t.Errorf("tally = %+v, want zero", got)
	}
	if prompts != 1 {
		t.Errorf("prompted %d times, want 1", prompts)
	}
	if !bytes.Equal(readFile(t, first), firstBefore) || !bytes.Equal(readFile(t, second), secondBefore) {
		t.Error("a comic was rewritten after the interrupt")
	}
}

func TestFinish(t *testing.T) {
	walkErr := errors.New("boom")
	cases := []struct {
		name      string
		o         options
		counts    tally
		err       error
		wantCode  int
		wantLabel string
	}{
		{"done", options{}, tally{needsFix: 1, errCount: 1}, nil, 0, "Done"},
		{"check clean", options{check: true}, tally{}, nil, 0, "Done"},
		{"check needs fixing", options{check: true}, tally{needsFix: 1}, nil, 1, "Done"},
		{"check renamed", options{check: true}, tally{renamed: 1}, nil, 1, "Done"},
		{"check errors", options{check: true}, tally{errCount: 1}, nil, 1, "Done"},
		{"interrupted", options{}, tally{}, fmt.Errorf("walk: %w", context.Canceled), 130, "Interrupted"},
		{"walk error", options{}, tally{needsFix: 1}, walkErr, 1, "Stopped"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr strings.Builder
			if code := finish(&stdout, &stderr, tc.o, tc.counts, tc.err); code != tc.wantCode {
				t.Errorf("exit code = %d, want %d", code, tc.wantCode)
			}
			if !strings.HasPrefix(stdout.String(), "\n"+tc.wantLabel+" — ") {
				t.Errorf("summary = %q, want it headed %q", stdout.String(), tc.wantLabel)
			}
			if strings.Contains(stderr.String(), "walk error: boom") != (tc.wantLabel == "Stopped") {
				t.Errorf("stderr = %q", stderr.String())
			}
		})
	}
}

func TestNewPrompt_Answers(t *testing.T) {
	cases := []struct {
		input string
		want  bool
	}{{"y\n", true}, {" YES \r\n", true}, {"n\n", false}, {"\n", false}, {"maybe\n", false}}
	for _, tc := range cases {
		var w strings.Builder
		got, err := newPrompt(t.Context(), strings.NewReader(tc.input), &w)("replace? ")
		if err != nil || got != tc.want {
			t.Errorf("answer %q = %v, %v; want %v", tc.input, got, err, tc.want)
		}
		if w.String() != "replace? " {
			t.Errorf("question written as %q", w.String())
		}
	}
}

// EOF with no interrupt is a read error, wrapped so the message says what failed.
func TestNewPrompt_EOF(t *testing.T) {
	_, err := newPrompt(t.Context(), strings.NewReader(""), io.Discard)("q")
	if !errors.Is(err, io.EOF) || !strings.Contains(err.Error(), "read answer from stdin") {
		t.Errorf("error = %v, want a wrapped io.EOF", err)
	}
}

// An interrupt stops a prompt that is waiting for an answer.
func TestNewPrompt_InterruptWhileWaiting(t *testing.T) {
	r, w := io.Pipe()
	t.Cleanup(func() { w.Close() })
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(50*time.Millisecond, cancel)

	if _, err := newPrompt(ctx, r, io.Discard)("q"); !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
}

// An EOF that beats the interrupt it came from (Windows' Ctrl+C) is still
// reported as the interrupt.
func TestNewPrompt_EOFBeforeInterrupt(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(eofGrace/5, cancel)

	if _, err := newPrompt(ctx, strings.NewReader(""), io.Discard)("q"); !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
}

// A prompt after the interrupt asks nothing.
func TestNewPrompt_InterruptBeforeQuestion(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var w strings.Builder
	if _, err := newPrompt(ctx, strings.NewReader("y\n"), &w)("q"); !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
	if w.Len() != 0 {
		t.Errorf("question written as %q after the interrupt", w.String())
	}
}

// Only the first EOF waits for an interrupt: later prompts on a closed stdin
// fail at once.
func TestNewPrompt_OnlyFirstEOFWaits(t *testing.T) {
	prompt := newPrompt(t.Context(), strings.NewReader(""), io.Discard)
	if _, err := prompt("q"); !errors.Is(err, io.EOF) {
		t.Fatalf("first error = %v, want io.EOF", err)
	}
	start := time.Now()
	if _, err := prompt("q"); !errors.Is(err, io.EOF) {
		t.Fatalf("second error = %v, want io.EOF", err)
	}
	if d := time.Since(start); d >= eofGrace {
		t.Errorf("second EOF took %v, want under %v", d, eofGrace)
	}
}

// An answer that arrives after the interrupt is not acted on.
func TestNewPrompt_AnswerAfterInterrupt(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if yes, err := newPrompt(ctx, strings.NewReader("y\n"), io.Discard)("q"); yes || !errors.Is(err, context.Canceled) {
		t.Errorf("got %v, %v; want false, context.Canceled", yes, err)
	}
}

// A walk error is reported as one even after an interrupt.
func TestRun_WalkErrorAfterInterrupt(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := run(ctx, filepath.Join(t.TempDir(), "missing"), options{}, noPrompt); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("run error = %v, want the missing directory's", err)
	}
}
