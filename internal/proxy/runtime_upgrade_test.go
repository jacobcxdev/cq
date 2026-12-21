package proxy

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/installer"
	"github.com/jacobcxdev/cq/internal/testutil"
	"github.com/jacobcxdev/cq/internal/userdirs"
)

type receiptReadReplacementFS struct {
	fsutil.OSFileSystem
	opens    int
	replace  func() error
	replaced bool
	oldLinks uint64
	openErr  error
}

func (fsys *receiptReadReplacementFS) OpenSecureDirectory(path string) (fsutil.SecureDirectory, error) {
	fsys.opens++
	if fsys.openErr != nil {
		return nil, fsys.openErr
	}
	directory, err := fsys.OSFileSystem.OpenSecureDirectory(path)
	if err != nil {
		return nil, err
	}
	return receiptReadReplacementDirectory{SecureDirectory: directory, fsys: fsys}, nil
}

type receiptReadReplacementDirectory struct {
	fsutil.SecureDirectory
	fsys *receiptReadReplacementFS
}

func (directory receiptReadReplacementDirectory) OpenNoFollow(name string) (fsutil.SecureReadFile, error) {
	file, err := directory.SecureDirectory.OpenNoFollow(name)
	if err != nil {
		return nil, err
	}
	return receiptReadReplacementFile{SecureReadFile: file, fsys: directory.fsys}, nil
}

type receiptReadReplacementFile struct {
	fsutil.SecureReadFile
	fsys *receiptReadReplacementFS
}

func (file receiptReadReplacementFile) Read(data []byte) (int, error) {
	if file.fsys.replace != nil && !file.fsys.replaced {
		file.fsys.replaced = true
		if err := file.fsys.replace(); err != nil {
			return 0, err
		}
		info, err := file.SecureReadFile.Stat()
		if err != nil {
			return 0, err
		}
		identity, _ := file.fsys.FileIdentity(info)
		file.fsys.oldLinks = identity.Links
	}
	return file.SecureReadFile.Read(data)
}

func TestRuntimeUpgradeReceiptRetriesAtomicReplacement(t *testing.T) {
	store, receipt := upgradeReceiptFixture(t)
	for _, phase := range []string{"prepared", "waiting"} {
		receipt.Phase = phase
		if err := store.Save(receipt); err != nil {
			t.Fatal(err)
		}
	}
	base := store
	fsys := &receiptReadReplacementFS{OSFileSystem: store.FS.(fsutil.OSFileSystem), replace: func() error {
		receipt.Phase = "deferred"
		receipt.ErrorCode = "quiet_deadline"
		return base.Save(receipt)
	}}
	store.FS = fsys
	loaded, err := store.Load()
	if runtime.GOOS == "windows" {
		// NT rejects replacement while a handle to the destination is open.
		// The failed commit must leave the previous receipt fully readable.
		var status interface{ Errno() syscall.Errno }
		if !errors.As(err, &status) || !errors.Is(status.Errno(), os.ErrPermission) || fsys.opens != 1 || !fsys.replaced {
			t.Fatalf("replacement while open: opens=%d err=%v", fsys.opens, err)
		}
		if previous, err := base.Load(); err != nil || previous.Phase != "waiting" {
			t.Fatalf("previous receipt after blocked replacement: phase=%s err=%v", previous.Phase, err)
		}
		if err := base.Save(receipt); err != nil {
			t.Fatalf("publish after reader closed: %v", err)
		}
		loaded, err = store.Load()
	}
	if err != nil || loaded.Phase != "deferred" || fsys.oldLinks != 0 || fsys.opens != 2 {
		t.Fatalf("receipt replacement did not reopen strictly: phase=%s old_links=%d opens=%d err=%v", loaded.Phase, fsys.oldLinks, fsys.opens, err)
	}
}

func TestRuntimeUpgradeReceiptRejectsPermanentUnsafeFiles(t *testing.T) {
	for _, kind := range []string{"mode", "symlink", "hardlink"} {
		t.Run(kind, func(t *testing.T) {
			store, receipt := upgradeReceiptFixture(t)
			if err := store.Save(receipt); err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "mode":
				testutil.SetMode(t, store.Path(), 0o644)
			case "hardlink":
				if err := os.Link(store.Path(), store.Path()+".link"); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				if err := os.Rename(store.Path(), store.Path()+".target"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(store.Path()+".target", store.Path()); err != nil {
					t.Fatal(err)
				}
			}
			fsys := &receiptReadReplacementFS{OSFileSystem: store.FS.(fsutil.OSFileSystem)}
			store.FS = fsys
			if _, err := store.Load(); err == nil {
				t.Fatal("permanently unsafe receipt was accepted")
			}
			if fsys.opens > 3 || (kind != "symlink" && fsys.opens != 3) {
				t.Fatalf("unsafe receipt retry count=%d", fsys.opens)
			}
		})
	}
}

func TestRuntimeUpgradeReceiptDoesNotRetryOtherFailures(t *testing.T) {
	for _, kind := range []string{"io", "json", "schema"} {
		t.Run(kind, func(t *testing.T) {
			store, receipt := upgradeReceiptFixture(t)
			if err := store.Save(receipt); err != nil {
				t.Fatal(err)
			}
			fsys := &receiptReadReplacementFS{OSFileSystem: store.FS.(fsutil.OSFileSystem)}
			if kind == "io" {
				fsys.openErr = io.ErrUnexpectedEOF
			} else {
				data := []byte("invalid JSON")
				if kind == "schema" {
					data = []byte(`{"schema_version":0}`)
				}
				if err := os.WriteFile(store.Path(), data, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			store.FS = fsys
			_, err := store.Load()
			if err == nil || fsys.opens != 1 || (kind == "io" && !errors.Is(err, io.ErrUnexpectedEOF)) {
				t.Fatalf("unrelated failure retried: opens=%d err=%v", fsys.opens, err)
			}
		})
	}
}

func upgradeReceiptFixture(t *testing.T) (RuntimeUpgradeStore, RuntimeUpgradeReceiptV1) {
	t.Helper()
	roots := userdirs.Roots{State: filepath.Join(testutil.PrivateRoot(t), "state")}
	artifact := installer.RuntimeArtifact{Path: filepath.Join(roots.State, "runtime-artifacts", strings.Repeat("a", 64), "cq"), SHA256: strings.Repeat("a", 64), Version: "0.34.0", ProtocolVersion: installer.RuntimeUpgradeProtocolVersion}
	return RuntimeUpgradeStore{FS: testutil.PrivateFS(t, roots.State), Roots: roots}, RuntimeUpgradeReceiptV1{SchemaVersion: 1, TransactionID: "test-upgrade", Generation: 1, Phase: "prepared", Previous: artifact, Candidate: artifact, ListenerIdentity: "tcp:127.0.0.1:12345", SupervisorPID: os.Getpid()}
}
func TestRuntimeUpgradeReceiptRejectsInvalidTransitions(t *testing.T) {
	store, receipt := upgradeReceiptFixture(t)
	if err := store.Save(receipt); err != nil {
		t.Fatal(err)
	}
	receipt.Phase = "committed"
	if err := store.Save(receipt); err == nil {
		t.Fatal("prepared skipped handoff and verification")
	}
	receipt.Phase = "waiting"
	if err := store.Save(receipt); err != nil {
		t.Fatal(err)
	}
	receipt.Generation = 0
	if err := store.Save(receipt); err == nil {
		t.Fatal("generation regressed")
	}
	receipt.Generation = 1
	receipt.TransactionID = "competing"
	if err := store.Save(receipt); err == nil {
		t.Fatal("competing transaction replaced pending receipt")
	}
}
func TestRuntimeUpgradeReceiptRejectsUnsupportedProtocol(t *testing.T) {
	store, receipt := upgradeReceiptFixture(t)
	receipt.Candidate.ProtocolVersion++
	if err := store.Save(receipt); err == nil {
		t.Fatal("unsupported protocol accepted")
	}
	if _, err := os.Stat(store.Path()); !os.IsNotExist(err) {
		t.Fatalf("invalid receipt mutated disk: %v", err)
	}
}

func TestRuntimeUpgradeReceiptInterruptedWriteKeepsPrevious(t *testing.T) {
	store, receipt := upgradeReceiptFixture(t)
	if err := store.Save(receipt); err != nil {
		t.Fatal(err)
	}
	store.FS = upgradeReceiptFailRenameFS{store.FS.(fsutil.OSFileSystem)}
	receipt.Phase = "waiting"
	if err := store.Save(receipt); err == nil {
		t.Fatal("failed rename reported success")
	}
	loaded, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Phase != "prepared" {
		t.Fatal("interrupted write replaced canonical receipt")
	}
}

type upgradeReceiptFailRenameFS struct{ fsutil.OSFileSystem }

func (fs upgradeReceiptFailRenameFS) OpenSecureDirectory(path string) (fsutil.SecureDirectory, error) {
	dir, err := fs.OSFileSystem.OpenSecureDirectory(path)
	if err != nil {
		return nil, err
	}
	return upgradeReceiptFailRenameDirectory{dir}, nil
}

type upgradeReceiptFailRenameDirectory struct{ fsutil.SecureDirectory }

func (upgradeReceiptFailRenameDirectory) Rename(string, string) error { return os.ErrPermission }

func TestRuntimeUpgradeReceiptRetainsLegacyProtocol(t *testing.T) {
	store, receipt := upgradeReceiptFixture(t)
	receipt.Previous.ProtocolVersion = 1
	receipt.Candidate.ProtocolVersion = 1
	if err := store.Save(receipt); err != nil {
		t.Fatal(err)
	}
	got, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if got != receipt {
		t.Fatal("legacy receipt changed during inspection")
	}
}
