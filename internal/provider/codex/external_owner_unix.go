//go:build unix

package codex

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

func ownedByCurrentUser(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && uint64(stat.Uid) == uint64(os.Getuid())
}

func externalFileIdentity(info os.FileInfo) (string, bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", false
	}
	// Preserve the original Unix revision encoding byte for byte.
	var id [3 * 8]byte
	binary.LittleEndian.PutUint64(id[0:8], uint64(stat.Dev))
	binary.LittleEndian.PutUint64(id[8:16], uint64(stat.Ino))
	binary.LittleEndian.PutUint64(id[16:24], uint64(stat.Uid))
	return string(id[:]), true
}

func openExternalFileNoFollow(root, path string) (*os.File, error) {
	relative, err := filepath.Rel(root, path)
	if err != nil || relative == "." || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return nil, fmt.Errorf("%w: file containment", ErrExternalUnsafePath)
	}
	parts := strings.Split(relative, string(filepath.Separator))
	directoryFD, err := unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	for index, part := range parts {
		flags := unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NOFOLLOW
		if index < len(parts)-1 {
			flags |= unix.O_DIRECTORY
		} else {
			flags |= unix.O_NONBLOCK
		}
		nextFD, openErr := unix.Openat(directoryFD, part, flags, 0)
		closeErr := unix.Close(directoryFD)
		if openErr != nil {
			return nil, openErr
		}
		if closeErr != nil {
			unix.Close(nextFD)
			return nil, closeErr
		}
		if index == len(parts)-1 {
			file := os.NewFile(uintptr(nextFD), path)
			if file == nil {
				unix.Close(nextFD)
				return nil, fmt.Errorf("%w: file descriptor", ErrExternalUnsafePath)
			}
			return file, nil
		}
		directoryFD = nextFD
	}
	return nil, fmt.Errorf("%w: file containment", ErrExternalUnsafePath)
}
