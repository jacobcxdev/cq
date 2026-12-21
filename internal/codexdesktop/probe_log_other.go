//go:build !windows

package codexdesktop

import "os"

func openProbeLog(path string) (*os.File, error) {
	return openDotsPrivateLog(path)
}

func openCloudEventLog(path string) (*os.File, error) {
	return openDotsPrivateLog(path)
}
