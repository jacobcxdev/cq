//go:build unix

package installer

import (
	"testing"

	"github.com/jacobcxdev/cq/internal/fsutil"
)

func secureInstallerTestRoot(t *testing.T) (fsutil.OSFileSystem, string) {
	t.Helper()
	return fsutil.OSFileSystem{}, t.TempDir()
}
