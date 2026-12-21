//go:build !windows

package main

import (
	"errors"
	"path/filepath"

	"github.com/jacobcxdev/cq/internal/codexdesktop"
)

func dotsDefaultRoot(home string) (string, error) {
	return filepath.Join(home, ".local", "share", "cq", "dots"), nil
}

func refreshDotsShortcutAfterServiceInstall(string) error { return nil }

func resolveDotsInstallApp() (codexdesktop.Settings, string, error) {
	return codexdesktop.Settings{}, "", errors.New("Windows Dots package resolver unavailable")
}

func dotsInstallApp(options *CodexDotsInstallCmd, _ func() (codexdesktop.Settings, string, error)) error {
	if options.App == "" {
		options.App = "/Applications/ChatGPT.app"
	}
	return nil
}
