//go:build windows

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/jacobcxdev/cq/internal/codexdesktop"
	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/installer"
	"github.com/jacobcxdev/cq/internal/installstate"
	"github.com/jacobcxdev/cq/internal/userdirs"
)

func init() {
	windowsMSICommitHook = commitWindowsDesktopUpgrade
	reconcileDesktopUpgradeFn = reconcileWindowsDesktopUpgrade
	reconcileRefreshRuntimeFn = func(ctx context.Context, _ func() error) error {
		if err := reconcileWindowsDesktopUpgrade(ctx); err != nil && !errors.Is(err, codexdesktop.ErrDesktopUpgradePending) {
			fmt.Fprintf(os.Stderr, "cq: adopt Windows Desktop upgrade: %v\n", err)
		}
		return nil
	}
}

const desktopUpgradeMarker = "cq-upgrade.json"

type windowsDesktopUpgrade struct {
	Digest  string                              `json:"digest"`
	Pending *codexdesktop.WindowsDesktopHandoff `json:"pending,omitempty"`
}

func saveWindowsDesktopUpgrade(path string, upgrade windowsDesktopUpgrade) error {
	data, err := json.Marshal(upgrade)
	if err != nil {
		return err
	}
	return fsutil.SecureAtomicWrite(fsutil.OSFileSystem{}, path, data)
}

func commitWindowsDesktopUpgrade() error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var scheduler *windowsTaskServicePlatform
	err := withWindowsDesktopInstallation(ctx, func(root string, lifecycle *serviceLifecycle, record installstate.Record, _ func()) error {
		platform, ok := lifecycle.Platform.(*windowsTaskServicePlatform)
		if !ok {
			return errors.New("Windows task scheduler unavailable")
		}
		path := filepath.Join(root, desktopUpgradeMarker)
		upgrade, err := loadWindowsDesktopUpgrade(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		// A newer MSI may stop Refresh during the final relaunch. Retain the
		// bounded shutdown intent and let the newly installed build finish it.
		upgrade.Digest = record.BinaryDigest
		if err := saveWindowsDesktopUpgrade(path, upgrade); err != nil {
			return err
		}
		scheduler = platform
		return nil
	})
	if err != nil || scheduler == nil {
		return err
	}
	return scheduler.runTask(ctx, windowsRefreshTaskPath)
}

func loadWindowsDesktopUpgrade(path string) (windowsDesktopUpgrade, error) {
	var upgrade windowsDesktopUpgrade
	data, err := fsutil.ReadSecureFile(fsutil.OSFileSystem{}, path, 1024)
	if err != nil {
		return upgrade, err
	}
	err = json.Unmarshal(data, &upgrade)
	return upgrade, err
}

func reconcileWindowsDesktopUpgrade(ctx context.Context) error {
	// The worker checks once a minute. Avoid locking the installation, hashing
	// executables and querying Task Scheduler when nothing needs adopting.
	root, err := dotsDefaultRoot("")
	if err != nil {
		return err
	}
	if _, err := os.Lstat(filepath.Join(root, desktopUpgradeMarker)); errors.Is(err, os.ErrNotExist) {
		stale, err := (codexdesktop.Controller{Root: root}).DesktopCatalogueStale()
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil || !stale {
			return err
		}
	} else if err != nil {
		return err
	}
	var completed []byte
	err = withWindowsDesktopInstallation(ctx, func(root string, lifecycle *serviceLifecycle, record installstate.Record, release func()) error {
		marker := filepath.Join(root, desktopUpgradeMarker)
		upgrade, err := loadWindowsDesktopUpgrade(marker)
		if errors.Is(err, os.ErrNotExist) {
			// A catalogue change can happen outside an MSI transaction. Only
			// persist a handoff once we have verified ownership and idle state.
			stale, err := (codexdesktop.Controller{Root: root}).DesktopCatalogueStale()
			if err != nil || !stale {
				return err
			}
			upgrade = windowsDesktopUpgrade{Digest: record.BinaryDigest}
		} else if err != nil {
			return err
		}
		if upgrade.Digest != record.BinaryDigest {
			return nil
		}
		status, err := lifecycle.Status(ctx)
		if err != nil || !status.proxyHealthyFor(record.Executable) {
			return err
		}
		baseURL, err := defaultDotsRunner().baseURL()
		if err != nil {
			return err
		}
		controller := codexdesktop.Controller{
			Root: root, Executable: record.Executable, BaseURL: baseURL,
			Stdout: os.Stdout, Stderr: os.Stderr,
		}
		adopted, err := controller.ReconcileWindowsDesktopUpgrade(ctx, record.BinaryDigest, upgrade.Pending, release, func(handoff *codexdesktop.WindowsDesktopHandoff) error {
			upgrade.Pending = handoff
			return saveWindowsDesktopUpgrade(marker, upgrade)
		})
		if err != nil || !adopted {
			return err
		}
		completed, err = json.Marshal(upgrade)
		return err
	})
	if err != nil || completed == nil {
		return err
	}
	return withWindowsDesktopInstallation(ctx, func(root string, _ *serviceLifecycle, _ installstate.Record, _ func()) error {
		marker := filepath.Join(root, desktopUpgradeMarker)
		current, err := fsutil.ReadSecureFile(fsutil.OSFileSystem{}, marker, 1024)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil || !bytes.Equal(current, completed) {
			return err
		}
		return os.Remove(marker)
	})
}

func withWindowsDesktopInstallation(ctx context.Context, run func(string, *serviceLifecycle, installstate.Record, func()) error) error {
	root, err := dotsDefaultRoot("")
	if err != nil {
		return err
	}
	if _, err = os.Lstat(filepath.Join(root, "settings.json")); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	lifecycle, err := serviceLifecycleFactory("")
	if err != nil {
		return err
	}
	lock, err := lifecycle.MutationLocker.Acquire()
	if errors.Is(err, installer.ErrInstallationInProgress) {
		return nil
	}
	if err != nil {
		return err
	}
	release := sync.OnceFunc(func() { _ = lock.Close() })
	defer release()
	if err = ctx.Err(); err != nil {
		return err
	}
	record, err := lifecycle.Store.Load()
	if errors.Is(err, installstate.ErrNotInstalled) {
		return nil
	}
	if err != nil {
		return err
	}
	if record.Owner != installstate.OwnerWinGet || record.Version != version ||
		!sameServiceExecutable(lifecycle.Executable, record.Executable) {
		return nil
	}
	digest, err := installstate.DigestFile(lifecycle.Executable)
	if err != nil || digest != record.BinaryDigest {
		return err
	}
	return run(root, lifecycle, record, release)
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
	return codexdesktop.RefreshWindowsDotsLauncher(root, "", executable)
}

func resolveDotsInstallApp() (codexdesktop.Settings, string, error) { return resolveWindowsDotsApp() }

func dotsInstallApp(options *CodexDotsInstallCmd, resolve func() (codexdesktop.Settings, string, error)) error {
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
func resolveWindowsDotsApp() (codexdesktop.Settings, string, error) {
	return codexdesktop.ResolveRegisteredWindowsApp()
}
