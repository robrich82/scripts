//go:build !windows

package main

import (
	"context"
	"fmt"
)

// detectFileVersion is not implemented on non-Windows platforms.
func detectFileVersion(_ context.Context, path, field string) (string, error) {
	return "", fmt.Errorf("file-version detection not supported on this platform")
}
