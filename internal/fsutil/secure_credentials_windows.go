package fsutil

import (
	"errors"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// WritePrivateCredentialFile upgrades an owner-controlled credentials directory
// and any legacy inherited file ACL before the first private atomic replacement.
func WritePrivateCredentialFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	fsys := OSFileSystem{}
	parent, err := OpenOwnerControlledDirectory(fsys, filepath.Dir(dir))
	if err != nil {
		return err
	}
	defer parent.Close()
	retained, ok := parent.(*windowsSecureDirectory)
	if !ok {
		return ErrSecureCapabilityUnavailable
	}
	descriptor, err := windowsPrivateSecurityDescriptor()
	if err != nil {
		return err
	}
	opened, err := openWindowsRelative(windows.Handle(retained.file.Fd()), filepath.Base(dir),
		windows.FILE_GENERIC_READ|windows.FILE_GENERIC_WRITE|windows.WRITE_DAC|windows.SYNCHRONIZE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, windows.FILE_OPEN_IF, windows.FILE_DIRECTORY_FILE, descriptor)
	if err != nil {
		return err
	}
	directory := &windowsSecureDirectory{file: opened.file}
	defer directory.Close()
	if err := sealCredentialACL(fsys, opened.file, descriptor); err != nil {
		return err
	}
	if err := ValidateSecureDirectoryHandle(fsys, directory, dir); err != nil {
		return err
	}
	name := filepath.Base(path)
	existing, err := openWindowsRelative(windows.Handle(opened.file.Fd()), name,
		windows.FILE_READ_ATTRIBUTES|windows.READ_CONTROL|windows.WRITE_DAC|windows.SYNCHRONIZE,
		windows.FILE_SHARE_READ, windows.FILE_OPEN, windows.FILE_NON_DIRECTORY_FILE, nil)
	if err == nil {
		if err := errors.Join(sealCredentialACL(fsys, existing.file, descriptor), existing.file.Close()); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return SecureAtomicWriteInDirectoryChecked(fsys, directory, name, data, func() error {
		return ValidateSecureDirectoryHandle(fsys, directory, dir)
	})
}

func sealCredentialACL(fsys OSFileSystem, file *os.File, descriptor *windows.SECURITY_DESCRIPTOR) error {
	handle := windows.Handle(file.Fd())
	info, err := inspectWindowsHandle(handle, file.Name())
	if err != nil {
		return err
	}
	if info.IsDir() {
		err = validateOwnerControlledDirectoryInfo(fsys, info)
	} else {
		err = ValidateExternalCacheFile(fsys, info)
	}
	if err != nil {
		return err
	}
	if info.(windowsSecureFileInfo).security.PrivateDACL {
		return nil
	}
	// Set the DACL on this handle only, without propagating to unrelated children.
	return windows.SetKernelObjectSecurity(handle, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, descriptor)
}
