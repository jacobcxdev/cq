package proxy

import (
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/jacobcxdev/cq/internal/fsutil"
)

// Old Windows writers used os.WriteFile with 0600, leaving an inherited
// DACL. Upgrade only the active journal on startup. Status reads and the
// legacy import location must never change permissions.
func loadActiveCodexRoutingJournal(dir string) (codexRoutingJournal, bool, error) {
	const name = "codex-routing-mode.json"
	fs := fsutil.OSFileSystem{}
	path := filepath.Join(dir, name)
	f, err := fs.OpenRetainedRegularFileNoFollow(path, fsutil.RetainedRegularFileReadOnly)
	if errors.Is(err, os.ErrNotExist) {
		return parseCodexRoutingJournal(nil, err)
	}
	if err != nil {
		return codexRoutingJournal{}, false, err
	}
	info, err := f.Stat()
	if err == nil {
		err = fsutil.ValidateExternalCacheFile(fs, info)
	}
	if err != nil {
		return codexRoutingJournal{}, false, errors.Join(err, f.Close())
	}
	data, readErr := io.ReadAll(io.LimitReader(f, info.Size()+1))
	if err := errors.Join(readErr, f.Close()); err != nil {
		return codexRoutingJournal{}, false, err
	}
	if int64(len(data)) != info.Size() {
		return codexRoutingJournal{}, false, fsutil.ErrUnsafeSecurePath
	}
	journal, exists, err := parseCodexRoutingJournal(data, nil)
	if err != nil || info.Mode().Perm() == 0o600 {
		return journal, exists, err
	}
	id, ok := fs.FileIdentity(info)
	if !ok {
		return codexRoutingJournal{}, false, fsutil.ErrUnsafeSecurePath
	}
	parent, err := fsutil.OpenOwnerControlledDirectory(fs, dir)
	if err != nil {
		return codexRoutingJournal{}, false, err
	}
	defer parent.Close()
	if err := fsutil.SealOwnedExternalCacheFileInDirectory(fs, parent, dir, name, id, data); err != nil {
		return codexRoutingJournal{}, false, err
	}
	return journal, true, nil
}
