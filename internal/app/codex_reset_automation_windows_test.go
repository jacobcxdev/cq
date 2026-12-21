//go:build windows

package app

import (
	"path/filepath"
	"testing"

	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/testutil"
)

func resetAutomationTestDir(t *testing.T) (string, fsutil.DurableFileSystem) {
	t.Helper()
	dir := filepath.Join(testutil.PrivateRoot(t), "private")
	fsys := testutil.PrivateFS(t, dir)
	if err := fsutil.EnsureSecureDirectory(fsys, dir); err != nil {
		t.Fatal(err)
	}
	return dir, fsys
}
