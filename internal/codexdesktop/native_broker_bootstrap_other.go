//go:build !darwin

package codexdesktop

import (
	"context"
	"errors"
	"os"
)

func spawnDesktopBroker(_ context.Context, s *Settings, args, env []string) error {
	_, err := SpawnHelper(s, helperExecutable(s), "native-broker", args, env)
	return err
}

func startStagedDesktopBroker(*Settings, []string, func(*Settings, string, string, []string, []string) (*os.Process, error)) error {
	return errors.New("interactive desktop runtime bootstrap requires macOS")
}
