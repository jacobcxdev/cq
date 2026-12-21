//go:build !windows

package codexdesktop

func currentDesktopAppPath(s *Settings) (string, error) { return s.AppPath, nil }

func prepareDesktopComputerUseGuidance(*Settings) error { return nil }
