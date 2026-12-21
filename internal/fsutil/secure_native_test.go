//go:build unix || windows

package fsutil

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
)

func TestSecurePathValidationRejectsUnsafeObjects(t *testing.T) {
	t.Parallel()
	disk, root := nativeSecureRoot(t)
	privateDir := filepath.Join(root, "private")
	if err := EnsureSecureDirectory(disk, privateDir); err != nil {
		t.Fatal(err)
	}
	privateFile := filepath.Join(privateDir, "state.json")
	if err := SecureAtomicWrite(disk, privateFile, []byte("state")); err != nil {
		t.Fatal(err)
	}

	if err := ValidateSecureDirectory(disk, privateDir); err != nil {
		t.Fatal(err)
	}
	if err := ValidateSecureRegularFile(disk, privateFile); err != nil {
		t.Fatal(err)
	}
	t.Run("directory symlink", func(t *testing.T) {
		path := filepath.Join(root, "directory-link")
		if err := os.Symlink(privateDir, path); err != nil {
			t.Fatal(err)
		}
		if err := ValidateSecureDirectory(disk, path); err == nil {
			t.Fatal("ValidateSecureDirectory error = nil")
		}
	})
	t.Run("directory type", func(t *testing.T) {
		if err := ValidateSecureDirectory(disk, privateFile); err == nil {
			t.Fatal("ValidateSecureDirectory error = nil")
		}
	})
	t.Run("directory mode", func(t *testing.T) {
		path := filepath.Join(root, "permissive-directory")
		if err := os.Mkdir(path, 0o755); err != nil {
			t.Fatal(err)
		}
		setNativePermissions(t, path, 0o755)
		if err := ValidateSecureDirectory(disk, path); err == nil {
			t.Fatal("ValidateSecureDirectory error = nil")
		}
	})
	t.Run("directory owner", func(t *testing.T) {
		if err := ValidateSecureDirectory(foreignOwnerFS{disk}, privateDir); err == nil {
			t.Fatal("ValidateSecureDirectory error = nil")
		}
	})
	t.Run("file symlink", func(t *testing.T) {
		path := filepath.Join(privateDir, "file-link")
		if err := os.Symlink(privateFile, path); err != nil {
			t.Fatal(err)
		}
		if err := ValidateSecureRegularFile(disk, path); err == nil {
			t.Fatal("ValidateSecureRegularFile error = nil")
		}
	})
	t.Run("file type", func(t *testing.T) {
		if err := ValidateSecureRegularFile(disk, privateDir); err == nil {
			t.Fatal("ValidateSecureRegularFile error = nil")
		}
	})
	t.Run("file mode", func(t *testing.T) {
		path := filepath.Join(privateDir, "permissive-file")
		if err := os.WriteFile(path, []byte("state"), 0o644); err != nil {
			t.Fatal(err)
		}
		setNativePermissions(t, path, 0o644)
		if err := ValidateSecureRegularFile(disk, path); err == nil {
			t.Fatal("ValidateSecureRegularFile error = nil")
		}
	})
	t.Run("file owner", func(t *testing.T) {
		if err := ValidateSecureRegularFile(foreignOwnerFS{disk}, privateFile); err == nil {
			t.Fatal("ValidateSecureRegularFile error = nil")
		}
	})
}

func TestReadSecureFileUsesNoFollowHandleInsteadOfReadFile(t *testing.T) {
	t.Parallel()
	disk, root := nativeSecureRoot(t)
	dir := filepath.Join(root, "state")
	if err := EnsureSecureDirectory(disk, dir); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "sidecar.json")
	if err := SecureAtomicWrite(disk, path, []byte("trusted")); err != nil {
		t.Fatal(err)
	}
	fsys := &readTrapFS{OSFileSystem: disk}
	got, err := ReadSecureFile(fsys, path, 64)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "trusted" {
		t.Fatalf("content = %q, want trusted", got)
	}
	if fsys.readFileCalled {
		t.Fatal("ReadSecureFile called path-following ReadFile")
	}
}

func TestReadSecureFileRejectsSymlinkAndOversizeContent(t *testing.T) {
	t.Parallel()
	disk, root := nativeSecureRoot(t)
	dir := filepath.Join(root, "state")
	if err := EnsureSecureDirectory(disk, dir); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "sidecar.json")
	if err := SecureAtomicWrite(disk, path, []byte("12345")); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadSecureFile(disk, path, 4); !errors.Is(err, ErrSecureFileTooLarge) {
		t.Fatalf("oversize error = %v, want ErrSecureFileTooLarge", err)
	}
	link := filepath.Join(dir, "sidecar-link.json")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadSecureFile(disk, link, 64); err == nil {
		t.Fatal("symlink read error = nil")
	}
}

func TestEnsureSecureDirectoryRejectsSymlinkParentAndAcceptsCanonicalPath(t *testing.T) {
	t.Parallel()
	disk, root := nativeSecureRoot(t)
	actualParent := filepath.Join(root, "actual")
	if err := os.Mkdir(actualParent, 0o755); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		setNativePermissions(t, actualParent, 0o700)
	}
	state := filepath.Join(actualParent, "state")
	if err := EnsureSecureDirectory(disk, state); err != nil {
		t.Fatal(err)
	}
	parentLink := filepath.Join(root, "parent-link")
	if err := os.Symlink(actualParent, parentLink); err != nil {
		t.Fatal(err)
	}
	linkedState := filepath.Join(parentLink, "state")
	if err := EnsureSecureDirectory(disk, linkedState); !errors.Is(err, ErrUnsafeSecurePath) {
		t.Fatalf("symlink-parent error = %v, want ErrUnsafeSecurePath", err)
	}
	canonicalParent, err := filepath.EvalSymlinks(parentLink)
	if err != nil {
		t.Fatal(err)
	}
	if err := EnsureSecureDirectory(disk, filepath.Join(canonicalParent, "state")); err != nil {
		t.Fatalf("canonical secure directory: %v", err)
	}
}

func TestExclusiveLockRejectsMultiplyLinkedPath(t *testing.T) {
	t.Parallel()
	disk, root := nativeSecureRoot(t)
	dir := filepath.Join(root, "state")
	if err := EnsureSecureDirectory(disk, dir); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "owner.lock")
	if err := SecureAtomicWrite(disk, path, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(path, filepath.Join(dir, "other-link")); err != nil {
		t.Fatal(err)
	}
	lock, err := AcquireExclusiveLock(disk, path)
	if lock != nil {
		_ = lock.Close()
	}
	if !errors.Is(err, ErrUnsafeSecurePath) {
		t.Fatalf("multiply linked lock error = %v, want unsafe path", err)
	}
}

func TestExclusiveLockRejectsDirectoryReplacementDuringAcquisition(t *testing.T) {
	t.Parallel()
	disk, root := nativeSecureRoot(t)
	dir := filepath.Join(root, "state")
	if err := EnsureSecureDirectory(disk, dir); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "owner.lock")
	fsys := &replacingLockDirectoryFS{OSFileSystem: disk}
	lock, err := AcquireExclusiveLock(fsys, path)
	if lock != nil {
		_ = lock.Close()
	}
	if !errors.Is(err, ErrUnsafeSecurePath) {
		t.Fatalf("directory replacement error = %v, want unsafe path", err)
	}
	if _, err := os.Stat(filepath.Join(dir+".held", "owner.lock")); err != nil {
		t.Fatalf("lock missing from original directory: %v", err)
	}
}

type foreignOwnerFS struct{ OSFileSystem }

type readTrapFS struct {
	OSFileSystem
	readFileCalled bool
}

func (fsys *readTrapFS) ReadFile(string) ([]byte, error) {
	fsys.readFileCalled = true
	return []byte("untrusted"), nil
}

type replacingLockDirectoryFS struct{ OSFileSystem }

func (fsys *replacingLockDirectoryFS) OpenSecureDirectory(path string) (SecureDirectory, error) {
	directory, err := fsys.OSFileSystem.OpenSecureDirectory(path)
	if err != nil {
		return nil, err
	}
	return &replacingLockNamespaceDirectory{SecureDirectory: directory, path: path, disk: fsys.OSFileSystem}, nil
}

type replacingLockNamespaceDirectory struct {
	disk OSFileSystem
	SecureDirectory
	path string
}

func (directory *replacingLockNamespaceDirectory) OpenExclusiveLock(name string, mode os.FileMode) (ExclusiveLock, error) {
	if err := os.Rename(directory.path, directory.path+".held"); err != nil {
		return nil, err
	}
	if err := EnsureSecureDirectory(directory.disk, directory.path); err != nil {
		return nil, err
	}
	return directory.SecureDirectory.OpenExclusiveLock(name, mode)
}

func TestOwnerControlledAtomicWritePreservesDirectoryAndFencesPublication(t *testing.T) {
	for _, mode := range []os.FileMode{0o700, 0o755} {
		t.Run(mode.String(), func(t *testing.T) {
			fsys, root := nativeSecureRoot(t)
			setNativePermissions(t, root, mode)
			directory, err := OpenOwnerControlledDirectory(fsys, root)
			if err != nil {
				t.Fatal(err)
			}
			defer directory.Close()
			path := filepath.Join(root, "auth.json")
			if err := SecureAtomicCreateInOwnerControlledDirectory(fsys, directory, root, "auth.json", []byte("old")); err != nil {
				t.Fatal(err)
			}
			blocked := errors.New("owner generation changed")
			if err := SecureAtomicWriteInOwnerControlledDirectoryChecked(fsys, directory, root, "auth.json", []byte("new"), func() error { return blocked }); !errors.Is(err, blocked) {
				t.Fatalf("precondition=%v", err)
			}
			data, _ := os.ReadFile(path)
			if string(data) != "old" {
				t.Fatal("failed fence published")
			}
			if err := SecureAtomicWriteInOwnerControlledDirectoryChecked(fsys, directory, root, "auth.json", []byte("new"), nil); err != nil {
				t.Fatal(err)
			}
			dirInfo, err := fsys.Lstat(root)
			if err != nil {
				t.Fatal(err)
			}
			fileInfo, err := fsys.Lstat(path)
			if err != nil {
				t.Fatal(err)
			}
			if dirInfo.Mode().Perm() != mode || fileInfo.Mode().Perm() != 0o600 {
				t.Fatal("owner permissions changed")
			}
		})
	}
}
func TestMatchSecureFileNativeRejectsUnsafeEntries(t *testing.T) {
	fsy, parent := nativeSecureRoot(t)
	root := filepath.Join(parent, "state")
	if err := EnsureSecureDirectory(fsy, root); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "value")
	want := bytes.Repeat([]byte("x"), 65537)
	if err := SecureAtomicWrite(fsy, path, want); err != nil {
		t.Fatal(err)
	}
	directory, err := fsy.OpenSecureDirectory(root)
	if err != nil {
		t.Fatal(err)
	}
	defer directory.Close()
	info, err := fsy.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	identity, ok := fsy.FileIdentity(info)
	if !ok {
		t.Fatal("file identity unavailable")
	}
	if err := MatchSecureFileInDirectoryWithIdentity(fsy, directory, "value", want, identity); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path, filepath.Join(root, "alias")); err != nil {
		t.Fatal(err)
	}
	if err := MatchSecureFileInDirectoryWithIdentity(fsy, directory, "alias", want, identity); err == nil {
		t.Fatal("matched symlink")
	}
	if err := os.Link(path, filepath.Join(root, "hardlink")); err != nil {
		t.Fatal(err)
	}
	if err := MatchSecureFileInDirectoryWithIdentity(fsy, directory, "value", want, identity); !errors.Is(err, ErrUnsafeSecurePath) {
		t.Fatalf("matched multiply-linked file: %v", err)
	}
}

func TestNativeSecureDirectoryRenameNoReplaceHasOneWinner(t *testing.T) {
	t.Parallel()
	disk, root := nativeSecureRoot(t)
	state := filepath.Join(root, "state")
	if err := EnsureSecureDirectory(disk, state); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{"first": "one", "second": "two"} {
		if err := SecureAtomicWrite(disk, filepath.Join(state, name), []byte(value)); err != nil {
			t.Fatal(err)
		}
	}
	directory, err := disk.OpenSecureDirectory(state)
	if err != nil {
		t.Fatal(err)
	}
	defer directory.Close()

	var wait sync.WaitGroup
	errorsBySource := make([]error, 2)
	for index, source := range []string{"first", "second"} {
		wait.Add(1)
		go func() {
			defer wait.Done()
			errorsBySource[index] = directory.RenameNoReplace(source, "canonical")
		}()
	}
	wait.Wait()
	winners := 0
	losers := 0
	for _, err := range errorsBySource {
		switch {
		case err == nil:
			winners++
		case errors.Is(err, os.ErrExist):
			losers++
		case runtime.GOOS != "windows" && errors.Is(err, ErrSecureCapabilityUnavailable):
			t.Skip("kernel no-replace rename is unavailable")
		default:
			t.Fatalf("rename error = %v", err)
		}
	}
	if winners != 1 || losers != 1 {
		t.Fatalf("rename winners/losers = %d/%d, want 1/1", winners, losers)
	}
	got, err := os.ReadFile(filepath.Join(state, "canonical"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "one" && string(got) != "two" {
		t.Fatalf("canonical content = %q", got)
	}
}

func TestNativeSecureDirectoryRetainsOpenedIdentity(t *testing.T) {
	t.Parallel()
	disk, root := nativeSecureRoot(t)
	state := filepath.Join(root, "state")
	held := filepath.Join(root, "held")
	if err := EnsureSecureDirectory(disk, state); err != nil {
		t.Fatal(err)
	}
	directory, err := disk.OpenSecureDirectory(state)
	if err != nil {
		t.Fatal(err)
	}
	defer directory.Close()
	if err := os.Rename(state, held); err != nil {
		t.Fatal(err)
	}
	if err := EnsureSecureDirectory(disk, state); err != nil {
		t.Fatal(err)
	}

	file, err := directory.CreateExclusive("value", 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write([]byte("opened")); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(state, "value")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("replacement directory file error = %v, want not exist", err)
	}
	if got, err := os.ReadFile(filepath.Join(held, "value")); err != nil || string(got) != "opened" {
		t.Fatalf("opened directory content = %q, %v; want opened", got, err)
	}
}

func TestNativeRenameNoReplaceCheckedRestoresSourceWhenDestinationExists(t *testing.T) {
	disk, root := nativeSecureRoot(t)
	state := filepath.Join(root, "state")
	if err := EnsureSecureDirectory(disk, state); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{"source": "source", "destination": "destination"} {
		if err := SecureAtomicWrite(disk, filepath.Join(state, name), []byte(value)); err != nil {
			t.Fatal(err)
		}
	}
	directory, err := disk.OpenSecureDirectory(state)
	if err != nil {
		t.Fatal(err)
	}
	defer directory.Close()
	identity := nativeFileIdentity(t, filepath.Join(state, "source"))
	err = directory.(IdentityBoundRenamer).RenameNoReplaceChecked("source", "destination", identity)
	if runtime.GOOS != "windows" && errors.Is(err, ErrSecureCapabilityUnavailable) {
		t.Skip("kernel no-replace rename is unavailable")
	}
	if !errors.Is(err, os.ErrExist) || errors.Is(err, ErrCommitIndeterminate) {
		t.Fatalf("rename error = %v, want existing destination with source retained", err)
	}
	assertDirectoryContents(t, state, map[string]string{"source": "source", "destination": "destination"})
}

func TestNativeIdentityBoundOperationsRestoreMismatchedSource(t *testing.T) {
	for _, test := range []struct {
		name string
		run  func(SecureDirectory, SecureFileIdentity) error
	}{
		{name: "rename", run: func(directory SecureDirectory, identity SecureFileIdentity) error {
			return directory.(IdentityBoundRenamer).RenameChecked("source", "destination", identity)
		}},
		{name: "remove", run: func(directory SecureDirectory, identity SecureFileIdentity) error {
			return directory.(IdentityBoundRemover).RemoveChecked("source", identity)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			disk, root := nativeSecureRoot(t)
			state := filepath.Join(root, "state")
			if err := EnsureSecureDirectory(disk, state); err != nil {
				t.Fatal(err)
			}
			if err := SecureAtomicWrite(disk, filepath.Join(state, "source"), []byte("source")); err != nil {
				t.Fatal(err)
			}
			directory, err := disk.OpenSecureDirectory(state)
			if err != nil {
				t.Fatal(err)
			}
			defer directory.Close()
			identity := nativeFileIdentity(t, filepath.Join(state, "source"))
			identity.Inode++
			err = test.run(directory, identity)
			if !errors.Is(err, ErrUnsafeSecurePath) || errors.Is(err, ErrCommitIndeterminate) {
				t.Fatalf("operation error = %v, want unsafe path with source retained", err)
			}
			assertDirectoryContents(t, state, map[string]string{"source": "source"})
		})
	}
}

func nativeFileIdentity(t *testing.T, path string) SecureFileIdentity {
	t.Helper()
	info, err := (OSFileSystem{}).Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	identity, ok := (OSFileSystem{}).FileIdentity(info)
	if !ok {
		t.Fatal("file identity unavailable")
	}
	return identity
}

func assertDirectoryContents(t *testing.T, state string, expected map[string]string) {
	t.Helper()
	entries, err := os.ReadDir(state)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != len(expected) {
		t.Fatalf("entries = %v, want %v", entries, expected)
	}
	for _, entry := range entries {
		value, ok := expected[entry.Name()]
		if !ok {
			t.Fatalf("unexpected entry %q (expected %v)", entry.Name(), expected)
		}
		body, err := os.ReadFile(filepath.Join(state, entry.Name()))
		if err != nil || string(body) != value {
			t.Fatalf("entry %q = %q, %v; want %q", entry.Name(), body, err, value)
		}
	}
}

func TestSecureAtomicWriteInDirectoryStaysInOpenedNamespace(t *testing.T) {
	t.Parallel()
	disk, root := nativeSecureRoot(t)
	state := filepath.Join(root, "state")
	held := filepath.Join(root, "held")
	if err := EnsureSecureDirectory(disk, state); err != nil {
		t.Fatal(err)
	}
	directory, err := disk.OpenSecureDirectory(state)
	if err != nil {
		t.Fatal(err)
	}
	defer directory.Close()
	if err := os.Rename(state, held); err != nil {
		t.Fatal(err)
	}
	if err := EnsureSecureDirectory(disk, state); err != nil {
		t.Fatal(err)
	}

	if err := SecureAtomicWriteInDirectory(disk, directory, "value", []byte("trusted")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(state, "value")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("replacement directory file error = %v, want not exist", err)
	}
	if got, err := os.ReadFile(filepath.Join(held, "value")); err != nil || string(got) != "trusted" {
		t.Fatalf("opened directory content = %q, %v; want trusted", got, err)
	}
}

func TestReadSecureFileInDirectoryStaysInOpenedNamespace(t *testing.T) {
	t.Parallel()
	disk, root := nativeSecureRoot(t)
	state := filepath.Join(root, "state")
	held := filepath.Join(root, "held")
	if err := EnsureSecureDirectory(disk, state); err != nil {
		t.Fatal(err)
	}
	if err := SecureAtomicWrite(disk, filepath.Join(state, "value"), []byte("trusted")); err != nil {
		t.Fatal(err)
	}
	directory, err := disk.OpenSecureDirectory(state)
	if err != nil {
		t.Fatal(err)
	}
	defer directory.Close()
	if err := os.Rename(state, held); err != nil {
		t.Fatal(err)
	}
	if err := EnsureSecureDirectory(disk, state); err != nil {
		t.Fatal(err)
	}
	if err := SecureAtomicWrite(disk, filepath.Join(state, "value"), []byte("replacement")); err != nil {
		t.Fatal(err)
	}

	got, err := ReadSecureFileInDirectory(disk, directory, "value", 64)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "trusted" {
		t.Fatalf("content = %q, want trusted", got)
	}
}

func TestAcquireExclusiveLockInDirectoryStaysInOpenedNamespace(t *testing.T) {
	t.Parallel()
	disk, root := nativeSecureRoot(t)
	state := filepath.Join(root, "state")
	held := filepath.Join(root, "held")
	if err := EnsureSecureDirectory(disk, state); err != nil {
		t.Fatal(err)
	}
	directory, err := disk.OpenSecureDirectory(state)
	if err != nil {
		t.Fatal(err)
	}
	defer directory.Close()
	if err := os.Rename(state, held); err != nil {
		t.Fatal(err)
	}
	if err := EnsureSecureDirectory(disk, state); err != nil {
		t.Fatal(err)
	}

	lock, err := AcquireExclusiveLockInDirectory(disk, directory, "owner.lock")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if _, err := os.Stat(filepath.Join(state, "owner.lock")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("replacement directory lock error = %v, want not exist", err)
	}
	if info, err := os.Stat(filepath.Join(held, "owner.lock")); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("opened directory lock = %#v, %v", info, err)
	}
	second, err := AcquireExclusiveLockInDirectory(disk, directory, "owner.lock")
	if second != nil {
		_ = second.Close()
	}
	if !errors.Is(err, ErrExclusiveLockHeld) {
		t.Fatalf("second lock error = %v, want ErrExclusiveLockHeld", err)
	}
}
