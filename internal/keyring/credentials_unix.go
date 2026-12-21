//go:build !windows

package keyring

import (
	"fmt"
	"os"
	"path/filepath"
)

func writeCredentialsFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create credential dir: %w", err)
	}
	// Enforce permissions even if directory pre-exists with wrong mode.
	if err := os.Chmod(dir, 0o700); err != nil {
		return fmt.Errorf("chmod credential dir: %w", err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}
