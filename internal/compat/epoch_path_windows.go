//go:build windows

package compat

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/userdirs"
)

func DefaultEpochPath(fs fsutil.FileSystem, getenv func(string) string) (string, error) {
	roots, err := userdirs.Default()
	if err != nil {
		return "", fmt.Errorf("resolve Windows compatibility root: %w", err)
	}
	return filepath.Join(roots.Config, "compatibility_epoch"), nil
}

func EnsureDefaultEpoch(fs fsutil.FileSystem, getenv func(string) string, binaryEpoch int) error {
	roots, err := userdirs.Default()
	if err != nil {
		return fmt.Errorf("resolve Windows compatibility root: %w", err)
	}
	authority := filepath.Join(roots.Config, "compatibility_epoch")
	if direct, ok := fs.(ownerControlledEpochFileSystem); ok && direct.IsDirectCQDirectory(roots.Config) {
		if err := ensureOwnerControlledEpoch(direct, roots.Config, filepath.Base(authority), binaryEpoch); err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("ensure compatibility authority: %w", err)
			}
			if err := EnsureEpoch(fs, authority, binaryEpoch); err != nil {
				return fmt.Errorf("ensure compatibility authority: %w", err)
			}
		}
	} else if err := EnsureEpoch(fs, authority, binaryEpoch); err != nil {
		return fmt.Errorf("ensure compatibility authority: %w", err)
	}
	legacy := filepath.Join(roots.State, "compatibility_epoch")
	return ensureLegacyEpochMirror(fs, legacy, binaryEpoch)
}
