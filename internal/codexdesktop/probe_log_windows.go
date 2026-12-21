//go:build windows

package codexdesktop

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

func openCloudEventLog(path string) (*os.File, error) {
	root := filepath.Dir(path)
	fsys, err := windowsStateFS(root)
	if err != nil {
		return nil, err
	}
	return fsys.OpenPrivateAppendLog(root, filepath.Base(path))
}
