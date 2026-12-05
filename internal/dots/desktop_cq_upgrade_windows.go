//go:build windows

package dots

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/windows"
)

//go:embed desktop_cq_upgrade.js
var desktopCQUpgradeScript string

// ReconcileWindowsDesktopUpgrade adopts the installed CQ executable in an
// already-open, idle Desktop owned by this Dots installation.
func ReconcileWindowsDesktopUpgrade(ctx context.Context, root, installedDigest string, launch func(context.Context) error) error {
	controller := Controller{Root: root}
	if _, err := os.Lstat(filepath.Join(root, "settings.json")); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	settings, err := controller.settings()
	if err != nil || settings.IntegrationMode != "native" {
		return err
	}
	lock, err := acquireDotsLock(filepath.Join(settings.RuntimeRoot, "desktop-cq-upgrade.lock"))
	if err != nil {
		return err
	}
	defer lock.Close()
	path := helperExecutable(settings)
	fsys, err := dotsFileSystem(path)
	if err != nil {
		return err
	}
	staged, err := fsys.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := windowsValidatePrivateFile(path); err != nil {
		return err
	}
	if staged.Size() < 1 || staged.Size() > 512<<20 {
		return errors.New("invalid staged Dots executable size")
	}
	digest, err := hex.DecodeString(installedDigest)
	if err != nil || len(digest) != sha256.Size {
		return errors.New("invalid installed CQ executable digest")
	}
	directory, err := fsys.OpenSecureDirectory(settings.RuntimeRoot)
	if err != nil {
		return err
	}
	current, err := stagedExecutableMatches(fsys, directory, path, staged, digest)
	if err = errors.Join(err, directory.Close()); err != nil {
		return err
	}
	return adoptDesktopRuntimeAfterUpgrade(ctx, current, func(ctx context.Context) (bool, error) {
		pin, err := controller.registeredAppPin()
		if err != nil || !dotsSamePath(pin.AppPath, settings.AppPath) {
			// Store updates have their own handoff. Keep the running session
			// when the registered package cannot be qualified for this build.
			return false, nil
		}
		return stopIdleWindowsDesktopForCQUpgrade(ctx, settings)
	}, launch)
}

func stopIdleWindowsDesktopForCQUpgrade(ctx context.Context, settings *Settings) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	pid, err := nativeProcessPID(ctx, settings, 0)
	if err != nil {
		// A closed or ordinary ChatGPT session has no CQ broker.
		return false, nil
	}
	process, err := windowsOwnedProcess(pid, windows.SYNCHRONIZE)
	if err != nil {
		return false, nil
	}
	defer windows.CloseHandle(process)

	values, err := NewNativeEvaluator(settings).EvaluateAll(ctx, strings.ReplaceAll(desktopCQUpgradeScript, "CQ_UPGRADE_QUIT", "false"))
	if err != nil || len(values) == 0 {
		return false, nil
	}
	for _, value := range values {
		if value != true {
			return false, nil
		}
	}
	response, err := nativeRequest(ctx, settings, map[string]any{
		"operation": "evaluate", "app_pid": pid,
		"expression": strings.ReplaceAll(desktopCQUpgradeScript, "CQ_UPGRADE_QUIT", "true"),
	})
	if err != nil || response["value"] != true {
		return false, nil
	}
	status, err := windows.WaitForSingleObject(process, 10000)
	if err != nil {
		return false, err
	}
	return status == windows.WAIT_OBJECT_0, nil
}
