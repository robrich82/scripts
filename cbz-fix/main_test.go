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

// An interrupt during a conversion stops the run: the file it cut short is
// left as it was and not counted as an error, and no later file is touched.
func TestRun_InterruptStopsAfterCurrentFile(t *testing.T) {
	dir, first, second := cbzDir(t)
	firstBefore, secondBefore := readFile(t, first), readFile(t, second)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	restore := convertImage
	var calls int
	convertImage = func(ctx context.Context, _ []byte) ([]byte, error) {
		calls++
		cancel()
		return nil, ctx.Err()
	}
	defer func() { convertImage = restore }()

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

// The same run with no interrupt converts both files, so the test above
// stops because of the cancel and not because of its stub.
func TestRun_ProcessesEveryFile(t *testing.T) {
	dir, _, _ := cbzDir(t)
	restore := convertImage
	convertImage = func(context.Context, []byte) ([]byte, error) { return portrait, nil }
	defer func() { convertImage = restore }()

	got, err := run(t.Context(), dir, options{}, noPrompt)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if got != (tally{needsFix: 2}) {
		t.Errorf("tally = %+v, want needsFix 2", got)
	}
}

// A real magick run under a cancelled context reports the cancel, which run
// relies on to tell an interrupt from a failed conversion.
func TestMagickToPNG_Cancelled(t *testing.T) {
	if _, err := exec.LookPath(magickBin); err != nil {
		t.Skip("ImageMagick not installed")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	gif := []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;")
	if _, err := magickToPNG(ctx, gif); !errors.Is(err, context.Canceled) {
		t.Fatalf("magickToPNG error = %v, want context.Canceled", err)
	}
}
