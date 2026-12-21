//go:build !windows

package proxy

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"

	"github.com/jacobcxdev/cq/internal/fsutil"
	"golang.org/x/sys/unix"
)

func openReleaseCanonicalStoresV1(root string) (*releaseCanonicalStoresV1, error) {
	if !filepath.IsAbs(root) || filepath.Clean(root) != root {
		return nil, fmt.Errorf("release canonical store root must be exact absolute path")
	}
	rootFD, err := unix.Open(root, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, fmt.Errorf("open release canonical store root: %w", err)
	}
	if err := validateLocalReleaseFilesystem(rootFD); err != nil {
		_ = unix.Close(rootFD)
		return nil, err
	}
	rootFile := os.NewFile(uintptr(rootFD), root)
	if rootFile == nil {
		_ = unix.Close(rootFD)
		return nil, fsutil.ErrSecureCapabilityUnavailable
	}
	return retainReleaseStoreV1(fsutil.OSFileSystem{}, root, rootFile, func(store *releaseCanonicalStoresV1) error {
		opener := fsutil.OSFileSystem{}
		lockFD, err := unix.Openat(int(rootFile.Fd()), ".release-canonical-store.lock", unix.O_RDWR|unix.O_CREAT|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0o600)
		if err != nil {
			return fmt.Errorf("open release canonical mutation lock: %w", err)
		}
		store.mutationFD = os.NewFile(uintptr(lockFD), ".release-canonical-store.lock")
		if store.mutationFD == nil {
			_ = unix.Close(lockFD)
			return fsutil.ErrSecureCapabilityUnavailable
		}
		lockInfo, err := store.mutationFD.Stat()
		if err != nil {
			return err
		}
		lockIdentity, lockIdentityOK := opener.FileIdentity(lockInfo)
		lockOwner, lockOwnerOK := opener.FileOwnerUID(lockInfo)
		if !lockInfo.Mode().IsRegular() || lockInfo.Mode().Perm() != 0o600 || !lockIdentityOK || lockIdentity.Device != store.device || lockIdentity.Links != 1 || !lockOwnerOK || lockOwner != uint64(os.Geteuid()) {
			return fmt.Errorf("release canonical mutation lock has unsafe metadata")
		}
		store.lockMutationV1 = store.lockReleaseFileV1
		return nil
	})
}

func (store *releaseCanonicalStoresV1) lockReleaseFileV1() (func() error, error) {
	store.mutationMu.Lock()
	for {
		err := unix.Flock(int(store.mutationFD.Fd()), unix.LOCK_EX)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			store.mutationMu.Unlock()
			return nil, fmt.Errorf("lock release canonical mutation: %w", err)
		}
		break
	}
	return func() error {
		err := unix.Flock(int(store.mutationFD.Fd()), unix.LOCK_UN)
		store.mutationMu.Unlock()
		return err
	}, nil
}

func VerifyReleaseBundleDirectoryAgainstApprovedAuthorityV1(root string, graph ReleaseGraphV1, expected ReleaseAuthorityPinV1, evidence ReleaseVerificationEvidenceV1) (resultErr error) {
	if err := VerifyReleaseGraphAgainstApprovedAuthorityV1(graph, expected, evidence); err != nil {
		return err
	}
	return verifyReleaseBundleDirectoryStructureV1(root, graph)
}

func verifyReleaseBundleDirectoryStructureV1(root string, graph ReleaseGraphV1) error {
	expectedFiles := releaseBundleEntries(graph)
	files, descendants, err := openReleaseBundleTree(root, expectedFiles)
	if err != nil {
		return err
	}
	return verifyRetainedReleaseFilesV1(graph, expectedFiles, files, descendants)
}

func openReleaseBundleTree(root string, expectedFiles map[string]ReleaseBundleEntryV1) (map[string]*os.File, int, error) {
	rootFD, err := unix.Open(root, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, 0, fmt.Errorf("open release bundle root without following links: %w", err)
	}
	rootFile := os.NewFile(uintptr(rootFD), "release-bundle-root")
	defer rootFile.Close()
	var rootStat unix.Stat_t
	if err := unix.Fstat(rootFD, &rootStat); err != nil {
		return nil, 0, err
	}
	if err := validateReleaseDescriptor(rootStat, int64(rootStat.Dev), true, "bundle root"); err != nil {
		return nil, 0, err
	}
	if err := validateLocalReleaseFilesystem(rootFD); err != nil {
		return nil, 0, err
	}
	expectedDirectories := map[string]bool{"manifests": true, "payloads": true, "reports": true}
	files := make(map[string]*os.File, len(expectedFiles)+1)
	closeFiles := func() {
		for _, file := range files {
			_ = file.Close()
		}
	}
	descendants := 0
	var aggregateBytes uint64
	for {
		rootEntries, readErr := rootFile.ReadDir(1)
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			closeFiles()
			return nil, 0, readErr
		}
		entry := rootEntries[0]
		name := entry.Name()
		fd, err := unix.Openat(rootFD, name, releaseDescendantOpenFlagsV1(), 0)
		if err != nil {
			closeFiles()
			return nil, 0, fmt.Errorf("open release descendant %q: %w", name, err)
		}
		var stat unix.Stat_t
		if err := unix.Fstat(fd, &stat); err != nil {
			_ = unix.Close(fd)
			closeFiles()
			return nil, 0, err
		}
		isDirectory := stat.Mode&unix.S_IFMT == unix.S_IFDIR
		if err := validateReleaseDescriptor(stat, int64(rootStat.Dev), isDirectory, name); err != nil {
			_ = unix.Close(fd)
			closeFiles()
			return nil, 0, err
		}
		descendants++
		if descendants > 17 {
			_ = unix.Close(fd)
			closeFiles()
			return nil, 0, fmt.Errorf("release bundle exceeds 17 descendants")
		}
		if isDirectory {
			if !expectedDirectories[name] {
				_ = unix.Close(fd)
				closeFiles()
				return nil, 0, fmt.Errorf("release bundle contains unknown directory %q", name)
			}
			directory := os.NewFile(uintptr(fd), name)
			for {
				entries, childReadErr := directory.ReadDir(1)
				if errors.Is(childReadErr, io.EOF) {
					break
				}
				if childReadErr != nil {
					_ = directory.Close()
					closeFiles()
					return nil, 0, childReadErr
				}
				child := entries[0]
				if descendants == 17 {
					_ = directory.Close()
					closeFiles()
					return nil, 0, fmt.Errorf("release bundle exceeds 17 descendants")
				}
				relative := name + "/" + child.Name()
				childFD, openErr := unix.Openat(fd, child.Name(), releaseDescendantOpenFlagsV1(), 0)
				if openErr != nil {
					_ = directory.Close()
					closeFiles()
					return nil, 0, fmt.Errorf("open release descendant %q: %w", relative, openErr)
				}
				var childStat unix.Stat_t
				if statErr := unix.Fstat(childFD, &childStat); statErr != nil {
					_ = unix.Close(childFD)
					_ = directory.Close()
					closeFiles()
					return nil, 0, statErr
				}
				if err := validateReleaseDescriptor(childStat, int64(rootStat.Dev), false, relative); err != nil {
					_ = unix.Close(childFD)
					_ = directory.Close()
					closeFiles()
					return nil, 0, err
				}
				if _, ok := expectedFiles[relative]; !ok {
					_ = unix.Close(childFD)
					_ = directory.Close()
					closeFiles()
					return nil, 0, fmt.Errorf("release bundle contains unknown file %q", relative)
				}
				descendants++
				aggregateBytes += uint64(childStat.Size)
				if aggregateBytes > 1<<30 {
					_ = unix.Close(childFD)
					_ = directory.Close()
					closeFiles()
					return nil, 0, fmt.Errorf("release bundle exceeds 1 GiB")
				}
				files[relative] = os.NewFile(uintptr(childFD), relative)
			}
			_ = directory.Close()
			continue
		}
		if name != "bundle.json" {
			if _, ok := expectedFiles[name]; !ok {
				_ = unix.Close(fd)
				closeFiles()
				return nil, 0, fmt.Errorf("release bundle contains unknown file %q", name)
			}
		}
		aggregateBytes += uint64(stat.Size)
		files[name] = os.NewFile(uintptr(fd), name)
	}
	if descendants > 17 || aggregateBytes > 1<<30 {
		closeFiles()
		return nil, 0, fmt.Errorf("release bundle exceeds physical capacity")
	}
	return files, descendants, nil
}

func releaseDescendantOpenFlagsV1() int {
	return unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_NONBLOCK
}

func validateReleaseDescriptor(stat unix.Stat_t, rootDevice int64, directory bool, name string) error {
	wantType := uint32(unix.S_IFREG)
	if directory {
		wantType = unix.S_IFDIR
	}
	if uint32(stat.Mode)&unix.S_IFMT != wantType {
		return fmt.Errorf("release bundle descendant %q has invalid type", name)
	}
	if int64(stat.Dev) != rootDevice {
		return fmt.Errorf("release bundle descendant %q crosses a mount", name)
	}
	if stat.Uid != uint32(os.Geteuid()) || stat.Mode&0o077 != 0 {
		return fmt.Errorf("release bundle descendant %q is not owner-only", name)
	}
	if !directory && stat.Nlink != 1 {
		return fmt.Errorf("release bundle descendant %q has %d hard links, want one", name, stat.Nlink)
	}
	if stat.Size < 0 {
		return fmt.Errorf("release bundle descendant %q has invalid size", name)
	}
	return nil
}

func validateLocalReleaseFilesystem(fd int) error {
	if runtime.GOOS != "darwin" {
		return fmt.Errorf("release bundle verification is unsupported outside Darwin APFS")
	}
	var stat unix.Statfs_t
	if err := unix.Fstatfs(fd, &stat); err != nil {
		return err
	}
	field := reflect.ValueOf(stat).FieldByName("Fstypename")
	var filesystem strings.Builder
	for index := 0; field.IsValid() && index < field.Len(); index++ {
		member := field.Index(index)
		var value byte
		if member.Kind() >= reflect.Int && member.Kind() <= reflect.Int64 {
			value = byte(member.Int())
		} else {
			value = byte(member.Uint())
		}
		if value == 0 {
			break
		}
		filesystem.WriteByte(value)
	}
	if filesystem.String() != "apfs" {
		return fmt.Errorf("release bundle must reside on local APFS")
	}
	return nil
}
