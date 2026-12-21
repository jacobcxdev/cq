//go:build windows

package fsutil

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"
)

// SealOwnedExternalCacheFileInDirectory repairs a user-owned, mutation-safe
// file to the private ACL after its exact bytes and retained identity are proved.
func SealOwnedExternalCacheFileInDirectory(fsys OSFileSystem, directory SecureDirectory, dirPath, name string, expectedIdentity SecureFileIdentity, expected []byte) error {
	return sealWindowsCacheFile(fsys, directory, dirPath, name, expectedIdentity, expected, nil)
}

// SealLegacyRoutingJournal handles the default group owner used by old
// elevated Windows writers. Only this journal may migrate from that owner.
func SealLegacyRoutingJournal(fsys OSFileSystem, directory SecureDirectory, dirPath string, info os.FileInfo, expected []byte) error {
	const name = "codex-routing-mode.json"
	id, ok := fsys.FileIdentity(info)
	if !ok {
		return ErrUnsafeSecurePath
	}
	if err := ValidateExternalCacheFile(fsys, info); err == nil {
		return SealOwnedExternalCacheFileInDirectory(fsys, directory, dirPath, name, id, expected)
	}
	if err := ValidateRetainedExternalImportFile(fsys, info); err != nil {
		return err
	}
	// TOKEN_OWNER contains a pointer into the SID storage that follows it.
	var token struct {
		Owner *windows.SID
		Data  [len(SecurePrincipal{}.SID)]byte
	}
	var size uint32
	if err := windows.GetTokenInformation(windows.GetCurrentProcessToken(), windows.TokenOwner,
		(*byte)(unsafe.Pointer(&token)), uint32(unsafe.Sizeof(token)), &size); err != nil {
		return err
	}
	owner, ok := windowsPrincipal(token.Owner)
	fileOwner, known := fsys.FileOwnerPrincipal(info)
	if !ok || !known || owner != fileOwner || !token.Owner.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
		return ErrUnsafeSecurePath
	}
	return sealWindowsCacheFile(fsys, directory, dirPath, name, id, expected, &owner)
}

func sealWindowsCacheFile(fsys OSFileSystem, directory SecureDirectory, dirPath, name string, expectedIdentity SecureFileIdentity, expected []byte, legacyOwner *SecurePrincipal) (resultErr error) {
	retained, ok := directory.(*windowsSecureDirectory)
	if !ok {
		return ErrSecureCapabilityUnavailable
	}
	if err := validateSecureEntryName(name); err != nil {
		return err
	}
	if err := ValidateOwnerControlledDirectoryHandle(fsys, directory, dirPath); err != nil {
		return err
	}
	access := uint32(windows.FILE_GENERIC_READ | windows.WRITE_DAC | windows.READ_CONTROL | windows.SYNCHRONIZE)
	if legacyOwner != nil {
		access |= windows.WRITE_OWNER
	}
	opened, err := openWindowsRelative(
		windows.Handle(retained.file.Fd()), name,
		access,
		windows.FILE_SHARE_READ, windows.FILE_OPEN, windows.FILE_NON_DIRECTORY_FILE, nil,
	)
	if err != nil {
		return err
	}
	file := opened.file
	defer func() { resultErr = errors.Join(resultErr, file.Close()) }()
	if opened.information != windowsFileOpened {
		return fmt.Errorf("%w: unexpected Windows credential open result", ErrUnsafeSecurePath)
	}
	info, err := inspectWindowsHandle(windows.Handle(file.Fd()), name)
	if err != nil {
		return err
	}
	if legacyOwner != nil {
		if err := ValidateRetainedExternalImportFile(fsys, info); err != nil {
			return err
		}
		if owner, known := fsys.FileOwnerPrincipal(info); !known || owner != *legacyOwner {
			return ErrUnsafeSecurePath
		}
	} else if err := ValidateExternalCacheFile(fsys, info); err != nil {
		return err
	}
	identity, ok := fsys.FileIdentity(info)
	if !ok || !SameSecureObject(identity, expectedIdentity) {
		return fmt.Errorf("%w: managed credential identity", ErrUnsafeSecurePath)
	}
	data, err := io.ReadAll(io.LimitReader(file, int64(len(expected))+1))
	if err != nil || !bytes.Equal(data, expected) {
		return errors.Join(fmt.Errorf("%w: managed credential bytes changed", ErrUnsafeSecurePath), err)
	}
	path := filepath.Join(dirPath, name)
	if err := ValidateOwnerControlledDirectoryHandle(fsys, directory, dirPath); err != nil {
		return err
	}
	pathInfo, err := fsys.Lstat(path)
	if err != nil {
		return err
	}
	pathIdentity, ok := fsys.FileIdentity(pathInfo)
	if !ok || !SameSecureObject(pathIdentity, identity) {
		return fmt.Errorf("%w: managed credential path identity", ErrUnsafeSecurePath)
	}
	descriptor, err := windowsPrivateSecurityDescriptor()
	if err != nil {
		return err
	}
	dacl, _, err := descriptor.DACL()
	if err != nil {
		return err
	}
	flags := windows.SECURITY_INFORMATION(windows.DACL_SECURITY_INFORMATION | windows.PROTECTED_DACL_SECURITY_INFORMATION)
	var owner *windows.SID
	if legacyOwner != nil {
		owner, _, err = descriptor.Owner()
		if err != nil {
			return err
		}
		flags |= windows.OWNER_SECURITY_INFORMATION
	}
	if err := windows.SetSecurityInfo(windows.Handle(file.Fd()), windows.SE_FILE_OBJECT, flags, owner, nil, dacl, nil); err != nil {
		return err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("%w: reread repaired credential: %v", ErrCommitIndeterminate, err)
	}
	data, err = io.ReadAll(io.LimitReader(file, int64(len(expected))+1))
	if err != nil || !bytes.Equal(data, expected) {
		return errors.Join(fmt.Errorf("%w: repaired credential bytes changed", ErrCommitIndeterminate), err)
	}
	info, err = inspectWindowsHandle(windows.Handle(file.Fd()), name)
	if err != nil {
		return fmt.Errorf("%w: inspect repaired credential: %v", ErrCommitIndeterminate, err)
	}
	if info.Mode().Perm() != 0o600 {
		return fmt.Errorf("%w: repaired credential is not private", ErrCommitIndeterminate)
	}
	pathInfo, err = fsys.Lstat(path)
	if err != nil {
		return fmt.Errorf("%w: inspect repaired credential path: %v", ErrCommitIndeterminate, err)
	}
	pathIdentity, ok = fsys.FileIdentity(pathInfo)
	if !ok || !SameSecureObject(pathIdentity, identity) || pathInfo.Mode().Perm() != 0o600 {
		return fmt.Errorf("%w: repaired credential path changed", ErrCommitIndeterminate)
	}
	if err := ValidateOwnerControlledDirectoryHandle(fsys, directory, dirPath); err != nil {
		return fmt.Errorf("%w: repaired credential parent changed: %v", ErrCommitIndeterminate, err)
	}
	return nil
}
