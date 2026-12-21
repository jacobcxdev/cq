//go:build !unix && !windows

package codex

import (
	"fmt"
	"os"
)

func ownedByCurrentUser(os.FileInfo) bool { return false }

func externalFileIdentity(os.FileInfo) (string, bool) {
	return "", false
}

func openExternalFileNoFollow(string, string) (*os.File, error) {
	return nil, fmt.Errorf("%w: unsupported platform", ErrExternalUnsafePath)
}
