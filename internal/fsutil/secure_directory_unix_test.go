//go:build unix

package fsutil

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

type directoryLinkCountChangingFS struct {
	OSFileSystem
	path  string
	child string
	once  sync.Once
	err   error
}

func (fsys *directoryLinkCountChangingFS) Lstat(name string) (os.FileInfo, error) {
	if name == fsys.path {
		fsys.once.Do(func() { fsys.err = os.Mkdir(fsys.child, 0o700) })
		if fsys.err != nil {
			return nil, fsys.err
		}
	}
	return fsys.OSFileSystem.Lstat(name)
}

func TestValidateSecureDirectoryHandleAllowsLinkCountChange(t *testing.T) {
	state := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(state, 0o700); err != nil {
		t.Fatal(err)
	}
	directory, err := (OSFileSystem{}).OpenSecureDirectory(state)
	if err != nil {
		t.Fatal(err)
	}
	defer directory.Close()
	fsys := &directoryLinkCountChangingFS{
		path:  state,
		child: filepath.Join(state, "child"),
	}
	if err := ValidateSecureDirectoryHandle(fsys, directory, state); err != nil {
		t.Fatalf("validate retained directory after child creation: %v", err)
	}
}

func TestValidateRetainedDirectoryPathAllowsLinkCountChange(t *testing.T) {
	state := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(state, 0o700); err != nil {
		t.Fatal(err)
	}
	directory, err := (OSFileSystem{}).OpenDurableDirectory(state)
	if err != nil {
		t.Fatal(err)
	}
	defer directory.Close()
	fsys := &directoryLinkCountChangingFS{
		path:  state,
		child: filepath.Join(state, "child"),
	}
	if err := validateRetainedDirectoryPath(fsys, directory, state, true); err != nil {
		t.Fatalf("validate retained directory after child creation: %v", err)
	}
}

func TestRestoreIdentityQuarantineReportsRetainedNameOnFailure(t *testing.T) {
	state := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(state, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{".cq-quarantine-known": "trusted", "source": "replacement"} {
		if err := os.WriteFile(filepath.Join(state, name), []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	directory, err := (OSFileSystem{}).OpenSecureDirectory(state)
	if err != nil {
		t.Fatal(err)
	}
	defer directory.Close()
	cause := errors.New("injected second rename failure")
	err = restoreIdentityQuarantine(".cq-quarantine-known", "source", cause, directory.RenameNoReplace)
	if !errors.Is(err, ErrCommitIndeterminate) || !strings.Contains(err.Error(), `.cq-quarantine-known`) {
		t.Fatalf("restore error = %v, want indeterminate named quarantine", err)
	}
	assertDirectoryContents(t, state, map[string]string{".cq-quarantine-known": "trusted", "source": "replacement"})
}

func TestUnixValidateExclusiveLockHeldInDirectory(t *testing.T) {
	t.Parallel()
	state := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(state, 0o700); err != nil {
		t.Fatal(err)
	}
	directory, err := (OSFileSystem{}).OpenSecureDirectory(state)
	if err != nil {
		t.Fatal(err)
	}
	defer directory.Close()
	lock, err := AcquireExclusiveLockInDirectory(OSFileSystem{}, directory, "owner.lock")
	if err != nil {
		t.Fatal(err)
	}
	lockInfo, err := lock.Stat()
	if err != nil {
		t.Fatal(err)
	}
	lockIdentity, ok := (OSFileSystem{}).FileIdentity(lockInfo)
	if !ok {
		t.Fatal("lock identity unavailable")
	}
	if err := ValidateExclusiveLockHeldInDirectory(OSFileSystem{}, directory, "owner.lock", lockIdentity); err != nil {
		t.Fatalf("validate held lock: %v", err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if err := ValidateExclusiveLockHeldInDirectory(OSFileSystem{}, directory, "owner.lock", lockIdentity); !errors.Is(err, ErrExclusiveLockNotHeld) {
		t.Fatalf("released lock error = %v, want ErrExclusiveLockNotHeld", err)
	}
}

func TestUnixAcquireNewExclusiveLockNeverOpensExistingFile(t *testing.T) {
	t.Parallel()
	state := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(state, 0o700); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(state, "maintenance.lock")
	if err := os.WriteFile(lockPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	directory, err := (OSFileSystem{}).OpenSecureDirectory(state)
	if err != nil {
		t.Fatal(err)
	}
	defer directory.Close()
	lock, err := AcquireNewExclusiveLockInDirectory(OSFileSystem{}, directory, "maintenance.lock")
	if lock != nil {
		_ = lock.Close()
	}
	if !errors.Is(err, os.ErrExist) {
		t.Fatalf("create error = %v, want already exists", err)
	}
}

func nativeSecureRoot(t *testing.T) (OSFileSystem, string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return OSFileSystem{}, root
}

func setNativePermissions(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func TestSecurePathValidationRejectsSpecialUnixModes(t *testing.T) {
	root := t.TempDir()
	privateFile := filepath.Join(root, "state.json")
	if err := os.WriteFile(privateFile, []byte("state"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Run("directory special mode", func(t *testing.T) {
		path := filepath.Join(root, "sticky-directory")
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0o700|os.ModeSticky); err != nil {
			t.Fatal(err)
		}
		if err := ValidateSecureDirectory(OSFileSystem{}, path); err == nil {
			t.Fatal("ValidateSecureDirectory error = nil")
		}
	})
	t.Run("file special mode", func(t *testing.T) {
		if err := ValidateSecureRegularFile(specialModeFS{OSFileSystem{}}, privateFile); err == nil {
			t.Fatal("ValidateSecureRegularFile error = nil")
		}
	})
}

func TestExclusiveLockHasOneCrossProcessOwner(t *testing.T) {
	if os.Getenv("CQ_TEST_EXCLUSIVE_LOCK_HELPER") != "" {
		lock, err := AcquireExclusiveLock(OSFileSystem{}, os.Getenv("CQ_TEST_EXCLUSIVE_LOCK_PATH"))
		if errors.Is(err, ErrExclusiveLockHeld) {
			os.Exit(3)
		}
		if err != nil {
			os.Exit(4)
		}
		if err := lock.Close(); err != nil {
			os.Exit(5)
		}
		os.Exit(0)
	}

	dir := filepath.Join(t.TempDir(), "state")
	if err := EnsureSecureDirectory(OSFileSystem{}, dir); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "owner.lock")
	first, err := AcquireExclusiveLock(OSFileSystem{}, path)
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command(os.Args[0], "-test.run=^TestExclusiveLockHasOneCrossProcessOwner$")
	command.Env = append(os.Environ(), "CQ_TEST_EXCLUSIVE_LOCK_HELPER=1", "CQ_TEST_EXCLUSIVE_LOCK_PATH="+path)
	if err := command.Run(); err == nil {
		t.Fatal("second process acquired held lock")
	} else if exitErr, ok := err.(*exec.ExitError); !ok || exitErr.ExitCode() != 3 {
		t.Fatalf("second process error = %v, want held-lock exit 3", err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second, err := AcquireExclusiveLock(OSFileSystem{}, path)
	if err != nil {
		t.Fatalf("acquire after release: %v", err)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestExclusiveLockRejectsPathReplacementAfterAcquisition(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "state")
	if err := EnsureSecureDirectory(OSFileSystem{}, dir); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "owner.lock")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	fsys := &replacingLockFS{OSFileSystem: OSFileSystem{}}
	lock, err := AcquireExclusiveLock(fsys, path)
	if lock != nil {
		_ = lock.Close()
	}
	if err == nil {
		t.Fatal("AcquireExclusiveLock error = nil after lock path replacement")
	}
}

type replacingLockFS struct{ OSFileSystem }

func (fsys *replacingLockFS) OpenSecureDirectory(path string) (SecureDirectory, error) {
	directory, err := fsys.OSFileSystem.OpenSecureDirectory(path)
	if err != nil {
		return nil, err
	}
	return &replacingLockPathDirectory{SecureDirectory: directory}, nil
}

func (foreignOwnerFS) FileOwnerUID(os.FileInfo) (uint64, bool) {
	return uint64(os.Geteuid() + 1), true
}

type specialModeFS struct{ OSFileSystem }

func (fsys specialModeFS) Lstat(path string) (os.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	return specialModeFileInfo{FileInfo: info, mode: info.Mode() | os.ModeSetuid}, nil
}

type specialModeFileInfo struct {
	os.FileInfo
	mode os.FileMode
}

func (info specialModeFileInfo) Mode() os.FileMode { return info.mode }
