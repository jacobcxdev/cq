//go:build !windows

package dots

import "testing"

// Unix test homes already have private permissions from t.TempDir.
func privateWindowsDotsTestAnchor(*testing.T, string) {}
