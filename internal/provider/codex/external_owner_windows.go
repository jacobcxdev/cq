package codex

import (
	"encoding/binary"
	"os"

	"github.com/jacobcxdev/cq/internal/fsutil"
)

func ownedByCurrentUser(info os.FileInfo) bool {
	fs := fsutil.OSFileSystem{}
	if fsutil.ValidateSecureOwner(fs, info) != nil {
		return false
	}
	if info.IsDir() {
		return fs.ValidateExternalCredentialDirectoryInfo(info) == nil
	}
	return fsutil.ValidateExternalCredentialFile(fs, info) == nil
}

func externalFileIdentity(info os.FileInfo) (string, bool) {
	fs := fsutil.OSFileSystem{}
	id, ok := fs.FileIdentity(info)
	owner, owned := fs.FileOwnerPrincipal(info)
	if !ok || !owned || id.Links != 1 {
		return "", false
	}
	// Include the entire volume, 128-bit file ID and owner SID.
	key := binary.LittleEndian.AppendUint64(nil, id.Device)
	key = append(key, id.FileID[:]...)
	key = append(key, owner.SID[:owner.SIDLength]...)
	return string(key), true
}

func openExternalFileNoFollow(root, path string) (codexBarReadFile, error) {
	if !pathContained(root, path) {
		return nil, ErrExternalUnsafePath
	}
	return fsutil.OSFileSystem{}.OpenRetainedRegularFileNoFollow(path, fsutil.RetainedRegularFileReadOnly)
}
