package main

import (
	"bytes"
	"context"
	"errors"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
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
// stops the walk before the next one.
func TestRun_InterruptStopsBeforeNextFile(t *testing.T) {
	dir, first, second := cbzDir(t, onePage)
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

// A .cbz that is really a RAR is renamed to .cbr, counted as renamed even in
// --check (which then exits 1), and left alone when the .cbr already exists.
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

// magickToPNG lets magick finish under a cancelled context, since a killed
// magick leaves its spooled input behind; run stops between pages instead.
func TestMagickToPNG_FinishesAfterCancel(t *testing.T) {
	if _, err := exec.LookPath(magickBin); err != nil {
		t.Skip("ImageMagick not installed")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	gif := []byte("GIF89a\x01\x00\x01\x00\x80\x00\x00\xff\xff\xff\x00\x00\x00,\x00\x00\x00\x00\x01\x00\x01\x00\x00\x02\x02D\x01\x00;")
	out, err := magickToPNG(ctx, gif)
	if err != nil {
		t.Fatalf("magickToPNG: %v", err)
	}
	if _, err := png.Decode(bytes.NewReader(out)); err != nil {
		t.Errorf("output is not a PNG: %v", err)
	}
}

// command puts the child in its own process group, so the console's Ctrl+C
// reaches only cbz-fix.
func TestCommand_OwnProcessGroup(t *testing.T) {
	if command(t.Context(), "magick").SysProcAttr == nil {
		t.Error("command left SysProcAttr unset")
	}
}
