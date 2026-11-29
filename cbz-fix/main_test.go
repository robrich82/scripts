package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// cbzDir puts two CBZs that each need a page converted into one directory,
// returning the directory and the two paths in walk order.
func cbzDir(t *testing.T) (dir, first, second string) {
	t.Helper()
	dir = t.TempDir()
	for _, name := range []string{"a.cbz", "b.cbz"} {
		src := makeCBZ(t, []zipEntry{{"001.webp", fakeNonImage()}, {"002.png", portrait}})
		if err := os.Rename(src, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	return dir, filepath.Join(dir, "a.cbz"), filepath.Join(dir, "b.cbz")
}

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

// An interrupt during a conversion abandons that file, leaving it as it was
// and not counting it as an error, and touches no later file.
func TestRun_InterruptAbandonsCurrentFile(t *testing.T) {
	dir, first, second := cbzDir(t)
	firstBefore, secondBefore := readFile(t, first), readFile(t, second)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var calls int
	stubConvert(t, func(ctx context.Context, _ []byte) ([]byte, error) {
		calls++
		cancel()
		return nil, ctx.Err()
	})

	got, err := run(ctx, dir, options{}, noPrompt)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("run error = %v, want context.Canceled", err)
	}
	if got != (tally{}) {
		t.Errorf("tally = %+v, want zero", got)
	}
	if calls != 1 {
		t.Errorf("convertImage called %d times, want 1", calls)
	}
	if !bytes.Equal(readFile(t, first), firstBefore) {
		t.Error("interrupted file was rewritten")
	}
	if !bytes.Equal(readFile(t, second), secondBefore) {
		t.Error("file after the interrupt was processed")
	}
}

// An interrupt that lands after the current file's last conversion lets that
// file finish, then stops the walk before the next one.
func TestRun_InterruptStopsBeforeNextFile(t *testing.T) {
	dir, first, second := cbzDir(t)
	firstBefore, secondBefore := readFile(t, first), readFile(t, second)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stubConvert(t, func(context.Context, []byte) ([]byte, error) {
		cancel()
		return portrait, nil
	})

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

// A context cancelled before the walk processes nothing.
func TestRun_CancelledBeforeStart(t *testing.T) {
	dir, _, _ := cbzDir(t)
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
			dir, first, second := cbzDir(t)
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
	dir, _, _ := cbzDir(t)
	stubConvert(t, func(context.Context, []byte) ([]byte, error) { return portrait, nil })

	got, err := run(t.Context(), dir, options{}, noPrompt)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if got != (tally{needsFix: 2}) {
		t.Errorf("tally = %+v, want needsFix 2", got)
	}
}

// magickToPNG runs magick under ctx: an already-cancelled one starts nothing
// and reports the cancel, where exec.Command would run magick.
func TestMagickToPNG_Cancelled(t *testing.T) {
	if _, err := exec.LookPath(magickBin); err != nil {
		t.Skip("ImageMagick not installed")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	// A valid 1x1 GIF, which magick would convert if it ran.
	gif := []byte("GIF89a\x01\x00\x01\x00\x80\x00\x00\xff\xff\xff\x00\x00\x00,\x00\x00\x00\x00\x01\x00\x01\x00\x00\x02\x02D\x01\x00;")
	if _, err := magickToPNG(ctx, gif); !errors.Is(err, context.Canceled) {
		t.Fatalf("magickToPNG error = %v, want context.Canceled", err)
	}
}
