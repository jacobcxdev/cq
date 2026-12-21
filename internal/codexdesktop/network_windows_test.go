package codexdesktop

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/jacobcxdev/cq/internal/fsutil"
)

func TestWindowsDesktopEgressPinnedPrivateCQRoot(t *testing.T) {
	parent := t.TempDir()
	privateWindowsDotsTestAnchor(t, parent)
	root := filepath.Join(parent, "cq")
	dir := filepath.Join(root, "runtime")
	if err := PrivateDirectory(root); err != nil {
		t.Fatal(err)
	}
	if err := PrivateDirectory(dir); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "fixture.json")
	fs, err := windowsStateFS(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := fsutil.SecureAtomicWrite(fs, path, []byte("fixture")); err != nil {
		t.Fatal(err)
	}
	// An app package can have extra grants at the parent, outside private CQ state.
	windowsDotsTestACL(t, parent, true)
	defer privateWindowsDotsTestAnchor(t, parent)
	pinned, err := desktopEgressFS(dir)
	if err != nil {
		t.Fatal(err)
	}
	if data, err := fsutil.ReadSecureFile(pinned, path, 64); err != nil || string(data) != "fixture" {
		t.Fatalf("private descriptor read: %v", err)
	}
	windowsDotsTestACL(t, path, true)
	if _, err := fsutil.ReadSecureFile(pinned, path, 64); err == nil {
		t.Fatal("accepted writable descriptor")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	windowsDotsTestACL(t, root, true)
	if _, err := desktopEgressFS(dir); err == nil {
		t.Fatal("accepted writable CQ directory")
	}
}
