//go:build !windows

package codexdesktop

import "os"

func createLauncherTemp(dir string) (*os.File, error) {
	return os.CreateTemp(dir, ".cq-launcher-")
}

func mkdirLauncher(path string) error { return os.Mkdir(path, 0o700) }
