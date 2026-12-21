//go:build !windows

package testutil

import (
	"os"
	"testing"
)

// SetMode applies the fixture's requested permissions.
func SetMode(t testing.TB, path string, mode os.FileMode) {
	t.Helper()
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

// SetPrivateDir applies owner-only directory permissions.
func SetPrivateDir(t testing.TB, path string) {
	t.Helper()
	SetMode(t, path, 0o700)
}
