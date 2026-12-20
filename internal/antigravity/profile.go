package antigravity

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"

	"github.com/jacobcxdev/cq/internal/fsutil"
)

// Keep this profile static. Per-turn instructions and tools are supplied
// over ACP and must never be saved in a workspace customisation.
const codexAgent = `---
name: cq-codex
description: Coding agent for Codex Desktop via CQ
mainAgent: true
subagent: false
excludeDefaultComponents: true
tools: []
---
Follow the supplied Codex instructions and use only the authorised CQ tools.
`

// Only the caller's existing private thread workspace may host the profile.
// Keep directory handles while descending so links cannot redirect writes.
func ensureCodexProfile(workspace string) error {
	if !fsutil.IsCleanAbsoluteNonRootPath(workspace) {
		return fsutil.ErrUnsafeSecurePath
	}
	// On Windows the private destination boundary already opens each
	// component without following reparse points, including ancestors.
	if runtime.GOOS != "windows" {
		resolved, err := filepath.EvalSymlinks(workspace)
		if err != nil || resolved != workspace {
			return fsutil.ErrUnsafeSecurePath
		}
	}
	fsys, err := fsutil.NewPrivateDestinationFileSystem(workspace)
	if err != nil {
		return err
	}
	dir, err := fsys.OpenSecureDirectory(workspace)
	if err != nil {
		return err
	}
	defer dir.Close()
	for _, name := range []string{".agents", "agents"} {
		parent, ok := dir.(fsutil.DurableDirectory)
		if !ok {
			return fsutil.ErrSecureCapabilityUnavailable
		}
		child, err := parent.OpenDirectory(name)
		if errors.Is(err, os.ErrNotExist) {
			if err := parent.Mkdir(name, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
				return err
			}
			child, err = parent.OpenDirectory(name)
		}
		if err != nil {
			return err
		}
		defer child.Close()
		dir, ok = child.(fsutil.SecureDirectory)
		if !ok {
			return fsutil.ErrSecureCapabilityUnavailable
		}
		workspace = filepath.Join(workspace, name)
		if err := fsutil.ValidateSecureDirectoryHandle(fsys, dir, workspace); err != nil {
			return err
		}
	}
	const name = "cq-codex.md"
	const limit = int64(len(codexAgent))
	data, err := fsutil.ReadSecureFileInDirectory(fsys, dir, name, limit)
	if errors.Is(err, os.ErrNotExist) {
		if err := fsutil.SecureAtomicCreateInDirectory(fsys, dir, name, []byte(codexAgent)); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		data, err = fsutil.ReadSecureFileInDirectory(fsys, dir, name, limit)
	}
	if err != nil {
		return err
	}
	if string(data) != codexAgent {
		return fsutil.ErrUnsafeSecurePath
	}
	return nil
}
