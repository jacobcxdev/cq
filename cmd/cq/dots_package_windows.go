//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jacobcxdev/cq/internal/dots"
	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/installstate"
	"github.com/jacobcxdev/cq/internal/userdirs"
)

func init() {
	reconcileRefreshRuntimeFn = reconcileWindowsRefreshRuntime
}

func reconcileWindowsRefreshRuntime(ctx context.Context, _ func() error) error {
	roots, err := userdirs.Default()
	if err != nil {
		return err
	}
	root := filepath.Join(roots.State, "dots")
	if _, err := os.Lstat(filepath.Join(root, "settings.json")); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	store := installstate.Store{FS: fsutil.OSFileSystem{}, Roots: roots}
	record, err := store.Load()
	// The scheduler can run Refresh before the MSI service hook saves its receipt.
	receiptCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for errors.Is(err, installstate.ErrNotInstalled) {
		if waitForServicePoll(receiptCtx, 100*time.Millisecond) != nil {
			return nil
		}
		record, err = store.Load()
	}
	if err != nil {
		return err
	}
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	if record.Owner != installstate.OwnerWinGet || record.Version != version ||
		!strings.EqualFold(filepath.Clean(executable), record.Executable) {
		return nil
	}
	digest, err := installstate.DigestFile(executable)
	if err != nil {
		return err
	}
	if digest != record.BinaryDigest {
		return nil
	}
	lifecycle, err := serviceLifecycleFactory(executable)
	if err != nil {
		return err
	}
	status, err := lifecycle.Status(ctx)
	if err != nil || !status.Proxy.Healthy {
		return err
	}
	return dots.ReconcileWindowsDesktopUpgrade(ctx, root, record.BinaryDigest, func(ctx context.Context) error {
		return defaultDotsRunner().launch(ctx, root, os.Stdout, os.Stderr)
	})
}

func dotsDefaultRoot(string) (string, error) {
	roots, err := userdirs.Default()
	if err != nil {
		return "", err
	}
	return filepath.Join(roots.State, "dots"), nil
}

func refreshDotsShortcutAfterServiceInstall(executable string) error {
	root, err := dotsDefaultRoot("")
	if err != nil {
		return err
	}
	return dots.RefreshWindowsDotsLauncher(root, "", executable)
}

func resolveDotsInstallApp() (dots.Settings, string, error) { return resolveWindowsDotsApp() }

func dotsInstallApp(options *CodexDotsInstallCmd, resolve func() (dots.Settings, string, error)) error {
	if options.Mode == "isolated" {
		return errors.New("Isolated Windows Dots runtime is unavailable")
	}
	if resolve == nil {
		return errors.New("Windows Dots package resolver unavailable")
	}
	pin, _, err := resolve()
	if err != nil {
		return err
	}
	if options.App != "" && !strings.EqualFold(filepath.Clean(options.App), pin.AppPath) {
		return fmt.Errorf("Windows Dots app must be the registered official package")
	}
	options.App = pin.AppPath
	return nil
}

// resolveWindowsDotsApp qualifies the registered official package and renderer.
func resolveWindowsDotsApp() (dots.Settings, string, error) {
	return dots.ResolveRegisteredWindowsApp()
}
