package antigravity

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"

	"github.com/jacobcxdev/cq/internal/fsutil"
)

// Keep this profile static. Per-turn instructions and tools are supplied
// over ACP and must never be saved in a workspace customisation.
const legacyCodexAgent = `---
name: cq-codex
description: Coding agent for Codex Desktop via CQ
mainAgent: true
subagent: false
excludeDefaultComponents: true
tools: []
---
Follow the supplied Codex instructions and use only the authorised CQ tools.
`

const codexAgent = `---
name: cq-codex
description: Coding agent for Codex Desktop via CQ
mainAgent: true
subagent: false
excludeDefaultComponents: true
tools: [write_file, edit_file]
---
Follow the supplied Codex instructions. Use write_file and edit_file only for Antigravity artefacts in this conversation's artefact directory. Use the authorised CQ tools for project operations.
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
		if name == ".agents" {
			action, err := hookAction("artifact")
			if err != nil {
				return err
			}
			hooks, err := json.Marshal(fields{"cq-artifacts": fields{"PreToolUse": artifactMatchers(action)}})
			if err != nil {
				return err
			}
			if err := ensureProfileFile(fsys, dir, "hooks.json", hooks); err != nil {
				return err
			}
		}
	}
	return ensureProfileFile(fsys, dir, "cq-codex.md", []byte(codexAgent))
}

func ensureProfileFile(fsys fsutil.SecurePathInspector, dir fsutil.SecureDirectory, name string, want []byte) error {
	const limit = 64 << 10
	data, err := fsutil.ReadSecureFileInDirectory(fsys, dir, name, limit)
	if errors.Is(err, os.ErrNotExist) {
		if err := fsutil.SecureAtomicCreateInDirectory(fsys, dir, name, want); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		data, err = fsutil.ReadSecureFileInDirectory(fsys, dir, name, limit)
	}
	if err != nil {
		return err
	}
	if bytes.Equal(data, want) {
		return nil
	}
	// Upgrade CQ's own previous profile, including the command path when
	// the executable moved. Do not overwrite unrelated customisations.
	var hooks map[string]json.RawMessage
	if name == "cq-codex.md" && string(data) == legacyCodexAgent ||
		name == "hooks.json" && json.Unmarshal(data, &hooks) == nil && len(hooks) == 1 && hooks["cq-artifacts"] != nil {
		return fsutil.SecureAtomicWriteInDirectory(fsys, dir, name, want)
	}
	return fsutil.ErrUnsafeSecurePath
}
