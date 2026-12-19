//go:build unix

package agentfiles

import (
	"os"
	"syscall"
)

// A replaced FIFO must not stall the turn between Lstat and OpenFile.
const readFlags = os.O_RDONLY | syscall.O_NONBLOCK | syscall.O_NOFOLLOW

func singleLink(_ *os.File, info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Nlink == 1
}
