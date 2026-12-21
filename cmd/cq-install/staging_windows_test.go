//go:build windows

package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/installer"
	"github.com/jacobcxdev/cq/internal/testutil"
	"github.com/jacobcxdev/cq/internal/userdirs"
)

func TestWindowsInstallerStagingBypassesLegacyCacheRoot(t *testing.T) {
	base := filepath.Join(testutil.PrivateRoot(t), "cq")
	fsys := testutil.PrivateFS(t, base)
	if err := fsutil.EnsureSecureDirectory(fsys, base); err != nil {
		t.Fatal(err)
	}
	legacy := filepath.Join(base, "cache", "installer")
	if err := os.MkdirAll(legacy, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := fsutil.ValidateSecureDirectory(fsys, legacy); err == nil {
		t.Fatal("legacy cache fixture is unexpectedly private")
	}

	roots := userdirs.Roots{
		Cache: filepath.Join(base, "cache"),
		State: filepath.Join(base, "state"),
	}
	temporary := installer.OSTemporaryDirectories{FS: fsys, Root: installerTemporaryRoot(roots)}
	directory, err := temporary.Create()
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(directory) != filepath.Join(roots.State, "installer") {
		t.Fatalf("staging parent = %q, want private state root", filepath.Dir(directory))
	}
	if err := temporary.Remove(directory); err != nil {
		t.Fatal(err)
	}
}
