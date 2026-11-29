package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// cbzDir puts a.cbz and b.cbz, each holding pages, into one directory,
// returning the directory and the two paths in walk order.
func cbzDir(t *testing.T, pages []zipEntry) (dir, first, second string) {
	t.Helper()
	dir = t.TempDir()
	for _, name := range []string{"a.cbz", "b.cbz"} {
		if err := os.Rename(makeCBZ(t, pages), filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	return dir, filepath.Join(dir, "a.cbz"), filepath.Join(dir, "b.cbz")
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

// stubConvert swaps convertImage for the test's duration.
func stubConvert(t *testing.T, f func(context.Context, []byte) ([]byte, error)) {
	t.Helper()
	restore := convertImage
	convertImage = f
	t.Cleanup(func() { convertImage = restore })
}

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
	dir, first, second := cbzDir(t, twoPages)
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
	dir, first, second := cbzDir(t, onePage)
	if err := os.Rename(makeCBZ(t, []zipEntry{{"001.png", portrait}, {"002.png", portrait}}), second); err != nil {
		t.Fatal(err)
	}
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
	dir := t.TempDir()
	if err := os.Rename(makeCBZ(t, onePage), filepath.Join(dir, "a.cbz")); err != nil {
		t.Fatal(err)
	}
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
	dir, _, second := cbzDir(t, onePage)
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

// A context cancelled before the walk processes nothing.
func TestRun_CancelledBeforeStart(t *testing.T) {
	dir, _, _ := cbzDir(t, onePage)
	stubConvert(t, func(context.Context, []byte) ([]byte, error) {
		t.Error("convertImage called after the cancel")
		return portrait, nil
	})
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
			dir, first, second := cbzDir(t, onePage)
			firstBefore, secondBefore := readFile(t, first), readFile(t, second)
			stubConvert(t, func(context.Context, []byte) ([]byte, error) {
				t.Error("convertImage called in a dry run")
				return portrait, nil
			})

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
	dir, _, _ := cbzDir(t, twoPages)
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
	dir, first, second := cbzDir(t, []zipEntry{{"cover.png", makePNG(100, 200)}, {"p001.png", makePNG(100, 200)}})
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
		t         tally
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
			if code := finish(&stdout, &stderr, tc.o, tc.t, tc.err); code != tc.wantCode {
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

// An answer that arrives after the interrupt is not acted on.
func TestNewPrompt_AnswerAfterInterrupt(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if yes, err := newPrompt(ctx, strings.NewReader("y\n"), io.Discard)("q"); yes || !errors.Is(err, context.Canceled) {
		t.Errorf("got %v, %v; want false, context.Canceled", yes, err)
	}
}

// The first interrupt cancels ctx but not its children; the second kills them.
func TestNewInterruptContext(t *testing.T) {
	var w strings.Builder
	ctx, interrupt := newInterruptContext(&w)
	child := childContext(ctx)

	interrupt()
	if ctx.Err() == nil || child.Err() != nil {
		t.Fatalf("after one interrupt: ctx %v, child %v; want ctx cancelled only", ctx.Err(), child.Err())
	}
	if !strings.Contains(w.String(), "stopping after the current page") {
		t.Errorf("first notice = %q", w.String())
	}
	interrupt()
	if child.Err() == nil {
		t.Fatal("second interrupt left the child context running")
	}
	if !strings.Contains(w.String(), "killing the conversion in progress") {
		t.Errorf("second notice = %q", w.String())
	}
}

// Without an interrupt context, children are never cancelled.
func TestChildContext_DefaultNeverCancels(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := childContext(ctx).Err(); err != nil {
		t.Errorf("childContext of a cancelled plain context: %v", err)
	}
}

// magickToPNG lets magick finish after one interrupt, since a killed magick
// leaves its spooled input behind; run stops between pages instead.
func TestMagickToPNG_FinishesAfterInterrupt(t *testing.T) {
	if _, err := exec.LookPath(magickBin); err != nil {
		t.Skip("ImageMagick not installed")
	}
	ctx, interrupt := newInterruptContext(io.Discard)
	interrupt()
	gif := []byte("GIF89a\x01\x00\x01\x00\x80\x00\x00\xff\xff\xff\x00\x00\x00,\x00\x00\x00\x00\x01\x00\x01\x00\x00\x02\x02D\x01\x00;")
	out, err := magickToPNG(ctx, gif)
	if err != nil {
		t.Fatalf("magickToPNG: %v", err)
	}
	if _, err := png.Decode(bytes.NewReader(out)); err != nil {
		t.Errorf("output is not a PNG: %v", err)
	}
}

// TestHelperProcess is the child for the command tests, not a test: it says
// it is ready, then sleeps until killed.
func TestHelperProcess(*testing.T) {
	if os.Getenv("CBZFIX_TEST_HELPER") != "sleep" {
		return
	}
	fmt.Println("ready")
	time.Sleep(time.Minute)
	os.Exit(0)
}

// A child outlives the first interrupt and is killed by the second, which
// runCommand reports as the interrupt.
func TestRunCommand_SecondInterruptKillsChild(t *testing.T) {
	ctx, interrupt := newInterruptContext(io.Discard)
	cmd := command(ctx, os.Args[0], "-test.run=^TestHelperProcess$")
	cmd.Env = append(os.Environ(), "CBZFIX_TEST_HELPER=sleep")
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	cmd.Stdout = w
	done := make(chan error, 1)
	go func() { done <- runCommand(ctx, cmd) }()
	if line, err := bufio.NewReader(r).ReadString('\n'); err != nil || strings.TrimSpace(line) != "ready" {
		t.Fatalf("helper said %q, %v", line, err)
	}
	w.Close()

	interrupt()
	select {
	case err := <-done:
		t.Fatalf("child ended after the first interrupt: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	interrupt()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("runCommand = %v, want context.Canceled", err)
		}
	case <-time.After(childWaitDelay + 5*time.Second):
		t.Fatal("child still running after the second interrupt")
	}
}
