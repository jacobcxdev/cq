package main

import (
	"context"
	"errors"
	"os"

	"github.com/jacobcxdev/cq/internal/codexdesktop"
	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/installstate"
	"github.com/jacobcxdev/cq/internal/proxy"
	"github.com/jacobcxdev/cq/internal/userdirs"
)

func init() {
	reconcileDesktopUpgradeFn = reconcileDarwinDesktopUpgrade
}

func reconcileDarwinDesktopUpgrade(ctx context.Context) error {
	roots, err := userdirs.Default()
	if err != nil {
		return err
	}
	fsys := fsutil.OSFileSystem{}
	receipt, err := (proxy.RuntimeUpgradeStore{FS: fsys, Roots: roots}).Load()
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	if !sameServiceExecutable(executable, receipt.Candidate.Path) {
		return nil
	}
	record, err := (installstate.Store{FS: fsys, Roots: roots}).Load()
	if errors.Is(err, installstate.ErrNotInstalled) {
		return nil
	}
	if err != nil {
		return err
	}
	if record.Owner != installstate.OwnerHomebrew || !darwinDesktopUpgradeEligible(receipt, record.BinaryDigest) {
		return nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	root, err := dotsDefaultRoot(home)
	if err != nil {
		return err
	}
	controller := codexdesktop.Controller{Root: root, Executable: record.Executable}
	return controller.ReconcileDarwinDesktopUpgrade(ctx, receipt.Candidate.SHA256)
}

// The controller also checks the installed executable digest, app ownership,
// drafts and idle state before requesting a graceful quit. An idle Desktop
// holding an old connection must not have to wait for that connection to drain.
func darwinDesktopUpgradeEligible(receipt proxy.RuntimeUpgradeReceiptV1, ownerDigest string) bool {
	return receipt.Phase == "committed" && ownerDigest == receipt.Candidate.SHA256 ||
		receipt.Phase == "deferred" && receipt.ErrorCode == "quiet_deadline" && ownerDigest == receipt.Previous.SHA256
}
