// Package testutil provides native filesystem fixtures for CQ tests.
package testutil

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/jacobcxdev/cq/internal/fsutil"
)

// Abs maps a slash-rooted fixture literal to the host's temporary volume.
func Abs(path string) string {
	return filepath.VolumeName(os.TempDir()) + filepath.FromSlash(path)
}

// PrivateRoot returns an empty private directory underneath an isolated
// owner-controlled anchor, so tests can also replace the directory itself.
func PrivateRoot(t testing.TB) string {
	t.Helper()
	parent := t.TempDir()
	SetMode(t, parent, 0o700)
	root := filepath.Join(parent, "root")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	SetMode(t, root, 0o700)
	return root
}

// PrivateFS pins the filesystem to the existing parent of path.
func PrivateFS(t testing.TB, path string) fsutil.OSFileSystem {
	t.Helper()
	fsys, err := fsutil.NewPrivateDestinationFileSystem(path)
	if err != nil {
		t.Fatal(err)
	}
	return fsys
}

// MemFS provides the same volume root as Abs for secure path walks.
func MemFS() *fsutil.MemFS {
	fsys := fsutil.NewMemFS()
	if root := Abs("/"); root != "/" {
		if err := fsys.MkdirAll(root, 0o755); err != nil {
			panic(err)
		}
	}
	return fsys
}
