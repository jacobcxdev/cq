//go:build windows

package proxy

import (
	"errors"

	"golang.org/x/sys/windows"
)

// Both modes cover byte zero. Distinct lengths let UnlockFileEx release
// just the exclusive lock after a shared lock has been acquired over it.
func lifecycleLockLength(mode LifecycleLockMode) uint32 {
	if mode == LifecycleExclusive {
		return 2
	}
	return 1
}

func lockLifecycleFile(fd uintptr, mode LifecycleLockMode) error {
	flags := uint32(windows.LOCKFILE_FAIL_IMMEDIATELY)
	if mode == LifecycleExclusive {
		flags |= windows.LOCKFILE_EXCLUSIVE_LOCK
	}
	err := windows.LockFileEx(windows.Handle(fd), flags, 0, lifecycleLockLength(mode), 0, &windows.Overlapped{})
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return ErrLifecycleLockHeld
	}
	return err
}

func downgradeLifecycleFile(fd uintptr) error {
	if err := lockLifecycleFile(fd, LifecycleShared); err != nil {
		return err
	}
	if err := unlockLifecycleFile(fd, LifecycleExclusive); err != nil {
		return errors.Join(err, unlockLifecycleFile(fd, LifecycleShared))
	}
	return nil
}

func unlockLifecycleFile(fd uintptr, mode LifecycleLockMode) error {
	return windows.UnlockFileEx(windows.Handle(fd), 0, lifecycleLockLength(mode), 0, &windows.Overlapped{})
}
