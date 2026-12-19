package gemini

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/jacobcxdev/cq/internal/fsutil"
)

const ConnectionFile = "gemini-account"

// Disconnected reports whether CQ should skip all Antigravity CLI calls.
// An absent setting enables discovery. Invalid or unreadable settings disable it.
func Disconnected(fsys fsutil.FileSystem, dir string) (bool, error) {
	path := filepath.Join(dir, ConnectionFile)
	if _, err := fsys.Stat(path); errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	value, err := fsutil.ReadSecureFile(fsys, path, 32)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	case err != nil:
		return true, fmt.Errorf("read CQ Gemini account setting: %w", err)
	case string(value) == "disconnected\n":
		return true, nil
	case string(value) == "connected\n":
		return false, nil
	default:
		return true, errors.New("invalid CQ Gemini account setting")
	}
}
