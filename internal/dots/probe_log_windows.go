//go:build windows

package dots

import (
	"os"
	"path/filepath"
)

func openProbeLog(path string) (*os.File, error) {
	fsys, err := windowsStateFS(path)
	if err != nil {
		return nil, err
	}
	return fsys.OpenPrivateDiagnosticFile(filepath.Dir(path), filepath.Base(path))
}
