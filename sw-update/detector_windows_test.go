//go:build windows

package main

import (
	"context"
	"errors"
	"os"
	"testing"
)

// The file-version detector's PowerShell runs through command, so the kill
// ends it and it reports the kill.
func TestDetectFileVersion_Killed(t *testing.T) {
	ctx, stop, kill := newInterruptContext()
	stop()
	kill()
	if _, err := detectFileVersion(ctx, os.Args[0], ""); !errors.Is(err, context.Canceled) {
		t.Errorf("detectFileVersion = %v, want context.Canceled", err)
	}
}
