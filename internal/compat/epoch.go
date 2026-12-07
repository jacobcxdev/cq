package compat

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/jacobcxdev/cq/internal/fsutil"
)

const CurrentEpoch = 4

var ErrIncompatibleEpoch = errors.New("CQ binary predates persisted compatibility epoch")

func EnsureEpoch(fs fsutil.FileSystem, path string, binaryEpoch int) error {
	if fs == nil || path == "" || binaryEpoch <= 0 {
		return fmt.Errorf("invalid compatibility epoch configuration")
	}
	data, err := readEpoch(fs, path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read compatibility epoch: %w", err)
	}
	if errors.Is(err, os.ErrNotExist) {
		data = nil
	}
	current, err := epochNeedsAdvance(data, binaryEpoch)
	if err != nil {
		return err
	}
	if current {
		return nil
	}
	if err := fsutil.SecureAtomicWrite(fs, path, []byte(strconv.Itoa(binaryEpoch)+"\n")); err != nil {
		return fmt.Errorf("commit compatibility epoch: %w", err)
	}
	return nil
}

func ensureLegacyEpochMirror(fs fsutil.FileSystem, path string, binaryEpoch int) error {
	if path == "" {
		return nil
	}
	if err := EnsureEpoch(fs, path, binaryEpoch); err != nil {
		if errors.Is(err, fsutil.ErrUnsafeSecurePath) {
			return nil
		}
		return fmt.Errorf("mirror legacy compatibility epoch: %w", err)
	}
	return nil
}

type ownerControlledEpochFileSystem interface {
	fsutil.FileSystem
	fsutil.SecurePathInspector
	IsDirectCQDirectory(string) bool
	OpenOwnerControlledCQDirectory(string) (fsutil.SecureDirectory, error)
}

func ensureOwnerControlledEpoch(fs ownerControlledEpochFileSystem, directoryPath, name string, binaryEpoch int) (result error) {
	if fs == nil || directoryPath == "" || filepath.Base(name) != name || binaryEpoch <= 0 {
		return fmt.Errorf("invalid compatibility epoch configuration")
	}
	directory, err := fs.OpenOwnerControlledCQDirectory(directoryPath)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, directory.Close()) }()
	data, _, err := fsutil.ReadOwnerControlledFileInDirectoryWithIdentity(fs, directory, directoryPath, name, 64)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read compatibility epoch: %w", err)
	}
	if errors.Is(err, os.ErrNotExist) {
		data = nil
	}
	current, err := epochNeedsAdvance(data, binaryEpoch)
	if err != nil {
		return err
	}
	if current {
		return nil
	}
	data = []byte(strconv.Itoa(binaryEpoch) + "\n")
	if err := fsutil.SecureAtomicWriteInOwnerControlledDirectoryChecked(fs, directory, directoryPath, name, data, nil); err != nil {
		return fmt.Errorf("commit compatibility epoch: %w", err)
	}
	return nil
}

func epochNeedsAdvance(data []byte, binaryEpoch int) (bool, error) {
	stored := 0
	if len(data) != 0 {
		var err error
		stored, err = strconv.Atoi(strings.TrimSpace(string(data)))
		if err != nil || stored <= 0 {
			return false, fmt.Errorf("parse compatibility epoch: invalid state")
		}
	}
	if stored > binaryEpoch {
		return false, fmt.Errorf("%w: binary=%d stored=%d", ErrIncompatibleEpoch, binaryEpoch, stored)
	}
	return stored == binaryEpoch, nil
}

func readEpoch(fs fsutil.FileSystem, path string) ([]byte, error) {
	if err := fsutil.EnsureSecureDirectory(fs, filepath.Dir(path)); err != nil {
		return nil, err
	}
	return fsutil.ReadSecureFile(fs, path, 64)
}
