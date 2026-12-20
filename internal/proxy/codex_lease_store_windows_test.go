//go:build windows

package proxy

import (
	"path/filepath"
	"testing"

	"github.com/jacobcxdev/cq/internal/fsutil"
)

func leaseJournalPrivateTestDir(t *testing.T) (string, fsutil.OSFileSystem) {
	t.Helper()
	root := t.TempDir()
	protectProxyConfigTestRoot(t, root)
	dir := filepath.Join(root, "private")
	fsys, err := fsutil.NewPrivateDestinationFileSystem(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := fsutil.EnsureSecureDirectory(fsys, dir); err != nil {
		t.Fatal(err)
	}
	return dir, fsys
}
