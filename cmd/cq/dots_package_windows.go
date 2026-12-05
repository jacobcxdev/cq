//go:build windows

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jacobcxdev/cq/internal/dots"
	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/installer"
	"github.com/jacobcxdev/cq/internal/installstate"
	"github.com/jacobcxdev/cq/internal/userdirs"
)

func init() {
	windowsMSICommitHook = commitWindowsDesktopUpgrade
	reconcileRefreshRuntimeFn = func(ctx context.Context, _ func() error) error {
		if err := reconcileWindowsDesktopUpgrade(ctx); err != nil {
			fmt.Fprintf(os.Stderr, "cq: adopt Windows Desktop upgrade: %v\n", err)
		}
		return nil
	}
}

const desktopUpgradeMarker = "cq-upgrade.json"

type windowsDesktopUpgrade struct {
	Digest  string                      `json:"digest"`
	Pending *dots.WindowsDesktopHandoff `json:"pending,omitempty"`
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
	err := withWindowsDesktopInstallation(ctx, func(root string, lifecycle *serviceLifecycle, record installstate.Record) error {
		platform, ok := lifecycle.Platform.(*windowsTaskServicePlatform)
		if !ok {
			return errors.New("Windows task scheduler unavailable")
		}
		path := filepath.Join(root, desktopUpgradeMarker)
		if err := saveWindowsDesktopUpgrade(path, windowsDesktopUpgrade{Digest: record.BinaryDigest}); err != nil {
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

func reconcileWindowsDesktopUpgrade(ctx context.Context) error {
	return withWindowsDesktopInstallation(ctx, func(root string, lifecycle *serviceLifecycle, record installstate.Record) error {
		marker := filepath.Join(root, desktopUpgradeMarker)
		data, err := fsutil.ReadSecureFile(fsutil.OSFileSystem{}, marker, 1024)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		var upgrade windowsDesktopUpgrade
		if err := json.Unmarshal(data, &upgrade); err != nil {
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
		controller := dots.Controller{
			Root: root, Executable: record.Executable, BaseURL: baseURL,
			Stdout: os.Stdout, Stderr: os.Stderr,
		}
		adopted, err := controller.ReconcileWindowsDesktopUpgrade(ctx, record.BinaryDigest, upgrade.Pending, func(handoff dots.WindowsDesktopHandoff) error {
			upgrade.Pending = &handoff
			return saveWindowsDesktopUpgrade(marker, upgrade)
		})
		if err != nil || !adopted {
			return err
		}
		return os.Remove(marker)
	})
}

func withWindowsDesktopInstallation(ctx context.Context, run func(string, *serviceLifecycle, installstate.Record) error) error {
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
	defer lock.Close()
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
	return run(root, lifecycle, record)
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
