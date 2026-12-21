//go:build !windows

package codexdesktop

import (
	"os"
	"testing"
)

// Unix test homes already have private permissions from t.TempDir.
func privateWindowsDotsTestAnchor(*testing.T, string) {}

func setStagedHelperPermissions(t *testing.T, path string, private bool) {
	t.Helper()
	mode := os.FileMode(0o700)
	if !private {
		mode = 0o600
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}
