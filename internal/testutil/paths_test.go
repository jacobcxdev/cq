package testutil

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/jacobcxdev/cq/internal/fsutil"
)

func TestNativeFixturePaths(t *testing.T) {
	root := PrivateRoot(t)
	fsys := PrivateFS(t, root)
	if err := fsutil.ValidateOwnerControlledDirectory(fsys, root); err != nil {
		t.Fatal(err)
	}
	SetPrivateDir(t, root)
	if err := fsutil.ValidateSecureDirectory(fsys, root); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "entry")
	if err := fsutil.SecureAtomicWrite(fsys, path, []byte("fixture")); err != nil {
		t.Fatal(err)
	}
	SetMode(t, path, 0o644)
	if _, err := fsutil.ReadSecureFile(fsys, path, 256); err == nil {
		t.Fatal("public file accepted as private")
	}
	SetMode(t, path, 0o600)
	if data, err := fsutil.ReadSecureFile(fsys, path, 256); err != nil || string(data) != "fixture" {
		t.Fatalf("private file read: %q, %v", data, err)
	}
}

func TestInMemoryVolumeRoot(t *testing.T) {
	fsys := MemFS()
	path := Abs("/state/file")
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		t.Fatalf("invalid native path %q", path)
	}
	if err := fsutil.SecureAtomicWrite(fsys, path, []byte("fixture")); err != nil {
		t.Fatal(err)
	}
	if info, err := fsys.Stat(path); err != nil || info.Mode().Perm() != os.FileMode(0o600) {
		t.Fatalf("in-memory file: %v, %v", info, err)
	}
}
