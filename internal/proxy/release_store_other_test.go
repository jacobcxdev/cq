//go:build !darwin

package proxy

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/testutil"
)

// Exercise store operations on retained, private native handles. This test
// root does not qualify a physical release bundle for Darwin publication.
func openReleaseStoreFixture(t *testing.T, root string) (*releaseCanonicalStoresV1, error) {
	t.Helper()
	fsys := testutil.PrivateFS(t, root)
	first, err := fsys.OpenDurableDirectory(root)
	if err != nil {
		return nil, err
	}
	return retainReleaseStoreV1(fsys, root, first, func(store *releaseCanonicalStoresV1) error {
		store.lockMutationV1 = func() (func() error, error) {
			for {
				lock, err := fsutil.AcquireExclusiveLockInDirectory(fsys, store.root, ".release-canonical-store.lock")
				if err == nil {
					return lock.Close, nil
				}
				if !errors.Is(err, fsutil.ErrExclusiveLockHeld) {
					return nil, err
				}
				select {
				case <-t.Context().Done():
					return nil, t.Context().Err()
				case <-time.After(time.Millisecond):
				}
			}
		}
		return nil
	})
}

// Retain the disposable fixture's files for the same content checks as on
// Darwin. Only Darwin can attest APFS descriptors for publication.
func verifyReleaseFixture(root string, graph ReleaseGraphV1) error {
	dir, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer dir.Close()
	files := make(map[string]*os.File)
	descendants := 0
	err = fs.WalkDir(dir.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		descendants++
		if entry.IsDir() {
			return nil
		}
		f, err := dir.Open(filepath.FromSlash(name))
		if err != nil {
			return err
		}
		files[name] = f
		return nil
	})
	if err != nil {
		for _, f := range files {
			_ = f.Close()
		}
		return err
	}
	return verifyRetainedReleaseFilesV1(graph, releaseBundleEntries(graph), files, descendants)
}
