//go:build windows

package installer

import (
	"bytes"
	"path/filepath"
	"testing"

	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/testutil"
)

func TestWindowsInstallerTemporaryDirectoryIsPrivate(t *testing.T) {
	fsys, root := secureInstallerTestRoot(t)
	temporary := OSTemporaryDirectories{FS: fsys, Root: filepath.Join(root, "cache", "installer")}
	directory, err := temporary.Create()
	if err != nil {
		t.Fatal(err)
	}
	if err := fsutil.ValidateSecureDirectory(fsys, directory); err != nil {
		t.Fatalf("staging directory is not private: %v", err)
	}
	if err := temporary.Remove(directory); err != nil {
		t.Fatal(err)
	}
}

func TestWindowsStagedExecutableIsPrivate(t *testing.T) {
	fsys, directory := secureInstallerTestRoot(t)
	staged, err := writeStagedExecutable(fsys, directory, "cq.exe", bytes.NewReader([]byte("cq")), 2)
	if err != nil {
		t.Fatal(err)
	}
	if err := fsutil.ValidateSecureRegularFile(fsys, staged.Path); err != nil {
		t.Fatalf("staged executable is not private: %v", err)
	}
}

func secureInstallerTestRoot(t *testing.T) (fsutil.OSFileSystem, string) {
	t.Helper()
	root := filepath.Join(testutil.PrivateRoot(t), "staging")
	fsys := testutil.PrivateFS(t, root)
	if err := fsutil.EnsureSecureDirectory(fsys, root); err != nil {
		t.Fatal(err)
	}
	return fsys, root
}
