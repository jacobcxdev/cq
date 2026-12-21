//go:build !windows

package proxy

import (
	"errors"

	"golang.org/x/sys/unix"
)

func lockLifecycleFile(fd uintptr, mode LifecycleLockMode) error {
	operation := unix.LOCK_SH | unix.LOCK_NB
	if mode == LifecycleExclusive {
		operation = unix.LOCK_EX | unix.LOCK_NB
	}
	err := unix.Flock(int(fd), operation)
	if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
		return ErrLifecycleLockHeld
	}
	return err
}

func downgradeLifecycleFile(fd uintptr) error {
	return unix.Flock(int(fd), unix.LOCK_SH|unix.LOCK_NB)
}

func unlockLifecycleFile(fd uintptr, _ LifecycleLockMode) error {
	return unix.Flock(int(fd), unix.LOCK_UN)
}
