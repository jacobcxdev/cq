//go:build !darwin && !linux && !windows

package dots

import "os"

func openProbeLog(path string) (*os.File, error) {
	return openDotsPrivateLog(path)
}
