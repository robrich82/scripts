//go:build windows

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The file-version detector's PowerShell runs through command: the first
// Ctrl+C lets it run on, and the kill ends it and is reported as the kill.
func TestDetectFileVersion_Killed(t *testing.T) {
	readyFile := filepath.Join(t.TempDir(), "ready")
	t.Setenv(helperEnv, "sleep")
	t.Setenv(readyEnv, readyFile)
	prev := powershellBin
	powershellBin = os.Args[0]
	t.Cleanup(func() { powershellBin = prev })
	ctx, stop, kill := newInterruptContext()
	defer kill()
	result := make(chan error, 1)
	go func() {
		_, err := detectFileVersion(ctx, os.Args[0], "")
		result <- err
	}()
	waitForFile(t, readyFile)

	stop()
	select {
	case err := <-result:
		t.Fatalf("detectFileVersion ended on the first Ctrl+C: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	kill()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("detectFileVersion = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("detectFileVersion still running after the kill")
	}
}
