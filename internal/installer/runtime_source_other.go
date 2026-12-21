//go:build !windows

package installer

import "os"

const runtimeArtifactMode = 0o500

// Package directories are public. Bind the regular source inode before reading.
func openRuntimeSource(source string) (*os.File, error) {
	before, err := os.Lstat(source)
	if err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() || before.Mode().Perm()&0o022 != 0 {
		return nil, ErrRuntimeArtifact
	}
	file, err := os.Open(source)
	if err != nil {
		return nil, err
	}
	opened, err := file.Stat()
	if err != nil || !os.SameFile(before, opened) {
		file.Close()
		return nil, ErrRuntimeArtifact
	}
	return file, nil
}
