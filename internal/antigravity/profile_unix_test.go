//go:build unix

package antigravity

import (
	"path/filepath"
	"testing"
)

func profileAnchor(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}
