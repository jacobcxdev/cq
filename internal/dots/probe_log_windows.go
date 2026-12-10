//go:build windows

package dots

import (
	"os"
	"path/filepath"
)

func openProbeLog(path string) (*os.File, error) {
	root := filepath.Dir(path)
	fsys, err := windowsStateFS(root)
	if err != nil {
		return nil, err
	}
	return fsys.OpenPrivateDiagnosticFile(root, filepath.Base(path))
}
