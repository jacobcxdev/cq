package keyring

import "github.com/jacobcxdev/cq/internal/fsutil"

func writeCredentialsFile(path string, data []byte) error {
	return fsutil.WritePrivateCredentialFile(path, data)
}
