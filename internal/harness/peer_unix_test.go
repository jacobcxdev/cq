//go:build !windows

package harness

import (
	"errors"
	"syscall"
)

func checkPeerExited(pid int) error {
	err := syscall.Kill(pid, 0)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	if err == nil {
		return errors.New("peer still running")
	}
	return err
}
