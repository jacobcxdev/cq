package codex

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/jacobcxdev/cq/internal/fsutil"
)

func TestWindowsCodexBarExternalFileIdentity(t *testing.T) {
	anchor := t.TempDir()
	setWindowsManagedTestACL(t, anchor)
	root := filepath.Join(anchor, "source")
	fs, err := fsutil.NewPrivateDestinationFileSystem(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := fsutil.EnsureSecureDirectory(fs, root); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "record.json")
	data := []byte("fixture")
	if err := fsutil.SecureAtomicWrite(fs, path, data); err != nil {
		t.Fatal(err)
	}
	source := NewCodexBarSource(root)
	read := func() validatedExternalRead {
		t.Helper()
		result, err := source.readValidatedFile(path, os.ErrNotExist, ErrExternalUnsafePath)
		if err != nil || string(result.data) != string(data) {
			t.Fatalf("read isolated record: %v", err)
		}
		return result
	}
	first := read()
	if got := read(); got.generation != first.generation {
		t.Fatal("same handle identity did not survive reopening")
	}
	if err := fsutil.SecureAtomicWrite(fs, path, data); err != nil {
		t.Fatal(err)
	}
	second := read()
	if second.generation.identity == first.generation.identity {
		t.Fatal("replacement retained the old identity")
	}
	if f, err := openExternalFileNoFollow(filepath.Join(root, "other"), path); err == nil {
		_ = f.Close()
		t.Fatal("accepted a sibling file")
	}
	if err := os.Link(path, filepath.Join(root, "alias")); err != nil {
		t.Fatal(err)
	}
	if _, err := source.readValidatedFile(path, os.ErrNotExist, ErrExternalUnsafePath); !errors.Is(err, ErrExternalUnsafePath) {
		t.Fatalf("expected hard link rejection, got %v", err)
	}
}
