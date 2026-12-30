package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/installer"
	"github.com/jacobcxdev/cq/internal/installstate"
	"github.com/jacobcxdev/cq/internal/proxy"
	"github.com/jacobcxdev/cq/internal/testutil"
)

type serviceUpgradeArtifacts map[string]installer.RuntimeArtifact

func (artifacts serviceUpgradeArtifacts) Stage(_ context.Context, path string) (installer.RuntimeArtifact, error) {
	artifact, ok := artifacts[path]
	if !ok {
		return artifact, proxy.ErrRuntimeUpgradeUnsupported
	}
	return artifact, nil
}
func (artifacts serviceUpgradeArtifacts) Verify(_ context.Context, artifact installer.RuntimeArtifact) error {
	for _, value := range artifacts {
		if value == artifact {
			return nil
		}
	}
	return proxy.ErrRuntimeUpgradeReceipt
}

type retainedServicePlatform struct {
	*fakeServicePlatform
	configured, live, refresh string
}

func (platform *retainedServicePlatform) Preflight(context.Context, string) error { return nil }
func (platform *retainedServicePlatform) InstallProxy(ctx context.Context, path string) error {
	platform.configured = path
	platform.live = path
	return platform.fakeServicePlatform.InstallProxy(ctx, path)
}
func (platform *retainedServicePlatform) InstallRefresh(ctx context.Context, path string) error {
	if err := platform.fakeServicePlatform.InstallRefresh(ctx, path); err != nil {
		return err
	}
	platform.refresh = path
	return nil
}
func (platform *retainedServicePlatform) Inspect(ctx context.Context) (serviceStatus, error) {
	status, err := platform.fakeServicePlatform.Inspect(ctx)
	status.Proxy.ConfiguredExecutable = platform.configured
	status.Proxy.LiveExecutable = platform.live
	status.Refresh.ConfiguredExecutable = platform.refresh
	return status, err
}

func homebrewUpgradeServiceFixture(t *testing.T) (*serviceLifecycle, *retainedServicePlatform, installstate.Store, installer.RuntimeArtifact, installer.RuntimeArtifact) {
	t.Helper()
	lifecycle, original, store := newServiceHarness(t)
	platform := &retainedServicePlatform{fakeServicePlatform: original}
	lifecycle.Platform = platform
	previous := installer.RuntimeArtifact{Path: filepath.Join(t.TempDir(), "retained-previous", "cq"), SHA256: strings.Repeat("a", 64), Version: "0.34.0", ProtocolVersion: installer.RuntimeUpgradeProtocolVersion}
	candidate := installer.RuntimeArtifact{Path: filepath.Join(t.TempDir(), "retained-candidate", "cq"), SHA256: strings.Repeat("b", 64), Version: "0.34.1", ProtocolVersion: installer.RuntimeUpgradeProtocolVersion}
	lifecycle.RuntimeArtifacts = serviceUpgradeArtifacts{lifecycle.Executable: previous, previous.Path: previous, candidate.Path: candidate}
	lifecycle.RuntimePreflight = func(context.Context, installstate.Record) error { return nil }
	lifecycle.RuntimeApply = func(_ context.Context, artifact installer.RuntimeArtifact, _ time.Duration) (proxy.RuntimeUpgradeReceiptV1, error) {
		platform.calls = append(platform.calls, "runtime-upgrade")
		before, _ := lifecycle.RuntimeArtifacts.Stage(context.Background(), platform.live)
		platform.live = artifact.Path
		return proxy.RuntimeUpgradeReceiptV1{SchemaVersion: 1, TransactionID: "fixture", Generation: 1, Phase: "committed", Previous: before, Candidate: artifact, ListenerIdentity: "tcp|127.0.0.1:12345", SupervisorPID: 41}, nil
	}
	lifecycle.RuntimeRestoreRefresh = func(_ context.Context, _ servicePlatformSnapshot) error {
		platform.calls = append(platform.calls, "restore-refresh")
		platform.refresh = previous.Path
		return nil
	}
	lifecycle.RuntimeCleanup = func(context.Context) error { platform.calls = append(platform.calls, "clean-runtime"); return nil }
	if err := lifecycle.Install(context.Background(), installstate.OwnerHomebrew); err != nil {
		t.Fatal(err)
	}
	platform.calls = nil
	return lifecycle, platform, store, previous, candidate
}

func TestHomebrewUpgradeKeepsJobsAndUsesRetainedRuntime(t *testing.T) {
	lifecycle, platform, store, previous, candidate := homebrewUpgradeServiceFixture(t)
	receipt, err := lifecycle.Upgrade(context.Background(), installstate.OwnerHomebrew, candidate.Path)
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Phase != "committed" || platform.live != candidate.Path || platform.configured != previous.Path || platform.refresh != candidate.Path {
		t.Fatalf("wrong runtime selection: %+v %+v", receipt, platform)
	}
	for _, call := range platform.calls {
		if call == "install-proxy" || call == "remove-proxy" || call == "restart-proxy" || call == "restore" {
			t.Fatalf("upgrade changed proxy job: %v", platform.calls)
		}
	}
	record, err := store.Load()
	if err != nil || record.Executable != lifecycle.Executable || record.BinaryDigest != candidate.SHA256 || record.Version != candidate.Version {
		t.Fatalf("ownership selection: %+v %v", record, err)
	}
}

func TestHomebrewInstallBoundsRuntimeDrain(t *testing.T) {
	lifecycle, platform, _, _, candidate := homebrewUpgradeServiceFixture(t)
	lifecycle.RuntimeArtifacts.(serviceUpgradeArtifacts)[lifecycle.Executable] = candidate
	apply := lifecycle.RuntimeApply
	var waits []time.Duration
	lifecycle.RuntimeApply = func(ctx context.Context, artifact installer.RuntimeArtifact, wait time.Duration) (proxy.RuntimeUpgradeReceiptV1, error) {
		waits = append(waits, wait)
		return apply(ctx, artifact, wait)
	}
	if err := lifecycle.Install(context.Background(), installstate.OwnerHomebrew); err != nil {
		t.Fatal(err)
	}
	if len(waits) != 1 || waits[0] != time.Second {
		t.Fatalf("package install drain waits = %v, want [1s]", waits)
	}
	if platform.live != candidate.Path || platform.refresh != candidate.Path {
		t.Fatal("quiet package upgrade did not select the candidate")
	}
}

func TestHomebrewInstallKeepsPendingPackageUntilAutomaticActivation(t *testing.T) {
	testHomebrewPendingActivation(t, false)
}

func TestHomebrewPendingUpgradeUnderContinuousTraffic(t *testing.T) {
	testHomebrewPendingActivation(t, true)
}

func testHomebrewPendingActivation(t *testing.T, continuous bool) {
	lifecycle, platform, store, previous, candidate := homebrewUpgradeServiceFixture(t)
	lifecycle.RuntimeArtifacts.(serviceUpgradeArtifacts)[lifecycle.Executable] = candidate
	lifecycle.DigestExecutable = func(string) (string, error) { return candidate.SHA256, nil }
	receipt := proxy.RuntimeUpgradeReceiptV1{SchemaVersion: 1, TransactionID: "pending-answer", Generation: 1, Phase: "deferred", Previous: previous, Candidate: candidate, ListenerIdentity: "tcp|127.0.0.1:12345", SupervisorPID: 41, ErrorCode: "quiet_deadline"}
	receipts := proxy.RuntimeUpgradeStore{FS: store.FS, Roots: store.Roots}
	for _, phase := range []string{"prepared", "waiting", "deferred"} {
		receipt.Phase = phase
		if err := receipts.Save(receipt); err != nil {
			t.Fatal(err)
		}
	}
	lifecycle.RuntimeReceipt = receipts.Load
	active := true
	apply := lifecycle.RuntimeApply
	var attempts int
	lifecycle.RuntimeApply = func(ctx context.Context, artifact installer.RuntimeArtifact, wait time.Duration) (proxy.RuntimeUpgradeReceiptV1, error) {
		attempts++
		if wait <= 0 || wait > 30*time.Second || attempts == 1 && wait != time.Second {
			t.Fatalf("invalid drain budget %s at attempt %d", wait, attempts)
		}
		// Each new batch overlaps the last. Every request already admitted
		// can finish in six seconds, but the service is never naturally idle.
		if continuous {
			if attempts > 6 {
				t.Fatal("pending activation starved under continuous traffic")
			}
			active = wait < 6*time.Second
		}
		if active {
			if platform.live != previous.Path {
				t.Fatal("active answer lost its runtime")
			}
			return receipt, nil
		}
		var err error
		receipt, err = apply(ctx, artifact, wait)
		if err == nil {
			receipt.Generation = 2
			for _, phase := range []string{"prepared", "waiting", "handoff", "verifying", "committed"} {
				receipt.Phase = phase
				if err = receipts.Save(receipt); err != nil {
					break
				}
			}
		}
		return receipt, err
	}
	if err := lifecycle.Install(context.Background(), installstate.OwnerHomebrew); err != nil {
		t.Fatalf("active answer rolled back package installation: %v", err)
	}
	record, err := store.Load()
	if err != nil || record.BinaryDigest != previous.SHA256 || platform.live != previous.Path || platform.refresh != candidate.Path {
		t.Fatalf("pending selection lost previous runtime or retry executable: %+v %v", record, err)
	}
	refreshRuns := platform.refreshRuns
	// A new refresh process reconstructs the pending target from durable state;
	// its first long-running invocation has no successful exit status yet.
	restarted := *lifecycle
	restarted.RuntimeReceipt = (proxy.RuntimeUpgradeStore{FS: store.FS, Roots: store.Roots}).Load
	platform.refreshHealthy = false
	var desktopChecks int
	restarted.reconcileIdleDesktop = func(ctx context.Context) error {
		desktopChecks++
		lock, err := lifecycle.MutationLocker.Acquire()
		if err != nil {
			t.Fatalf("idle probe under installer lock: %v", err)
		}
		return lock.Close()
	}
	restarted.Wait = func(ctx context.Context, _ time.Duration) error {
		lock, err := lifecycle.MutationLocker.Acquire()
		if err != nil {
			t.Fatalf("retry retained installer lock during backoff: %v", err)
		}
		if err := lock.Close(); err != nil {
			t.Fatal(err)
		}
		active = continuous // Another batch arrives before the next probe.
		return ctx.Err()
	}
	if err := restarted.reconcilePendingUpgrade(context.Background(), candidate, nil); err != nil {
		t.Fatal(err)
	}
	if desktopChecks != attempts-2 {
		t.Fatalf("got %d idle probes for %d deferred background attempts", desktopChecks, attempts-2)
	}
	record, err = store.Load()
	if err != nil || record.BinaryDigest != candidate.SHA256 || platform.live != candidate.Path || receipt.Phase != "committed" || (!continuous && attempts != 3) {
		t.Fatalf("pending activation did not retry through answer completion: receipt=%+v record=%+v attempts=%d err=%v", receipt, record, attempts, err)
	}
	if platform.refreshRuns != refreshRuns {
		t.Fatal("retry replaced its own refresh job")
	}
	for _, call := range platform.calls {
		if call == "restart-proxy" || call == "remove-proxy" || call == "install-proxy" || call == "restore" {
			t.Fatalf("pending activation restarted a service: %v", platform.calls)
		}
	}
}

func TestPendingUpgradeStopsWhenInstallationChanges(t *testing.T) {
	for _, change := range []string{"new candidate", "package changed", "uninstalled", "ownership changed"} {
		t.Run(change, func(t *testing.T) {
			lifecycle, platform, store, previous, candidate := homebrewUpgradeServiceFixture(t)
			receipt := proxy.RuntimeUpgradeReceiptV1{SchemaVersion: 1, TransactionID: "pending", Generation: 1, Phase: "deferred", Previous: previous, Candidate: candidate, ListenerIdentity: "tcp|127.0.0.1:12345", SupervisorPID: 41, ErrorCode: "quiet_deadline"}
			lifecycle.RuntimeReceipt = func() (proxy.RuntimeUpgradeReceiptV1, error) { return receipt, nil }
			installedDigest := candidate.SHA256
			lifecycle.DigestExecutable = func(string) (string, error) { return installedDigest, nil }
			attempts := 0
			lifecycle.RuntimeApply = func(context.Context, installer.RuntimeArtifact, time.Duration) (proxy.RuntimeUpgradeReceiptV1, error) {
				attempts++
				return receipt, nil
			}
			lifecycle.Wait = func(context.Context, time.Duration) error {
				switch change {
				case "new candidate":
					receipt.Candidate.SHA256 = strings.Repeat("c", 64)
				case "package changed":
					installedDigest = strings.Repeat("c", 64)
				case "uninstalled":
					if err := store.Remove(); err != nil {
						t.Fatal(err)
					}
				case "ownership changed":
					record, err := store.Load()
					if err != nil {
						t.Fatal(err)
					}
					record.Owner = installstate.OwnerManual
					if err := store.Save(record); err != nil {
						t.Fatal(err)
					}
				}
				return nil
			}
			if err := lifecycle.reconcilePendingUpgrade(context.Background(), candidate, nil); err != nil {
				t.Fatal(err)
			}
			if attempts != 1 || platform.live != previous.Path {
				t.Fatalf("superseded retry still activated: attempts=%d live=%s", attempts, platform.live)
			}
		})
	}
}

func TestPendingUpgradePreservesRefreshFailureAndCancellation(t *testing.T) {
	for _, scenario := range []string{"refresh bootstrap failed", "cancelled"} {
		t.Run(scenario, func(t *testing.T) {
			lifecycle, platform, store, previous, candidate := homebrewUpgradeServiceFixture(t)
			receipt := proxy.RuntimeUpgradeReceiptV1{SchemaVersion: 1, TransactionID: "pending", Generation: 1, Phase: "deferred", Previous: previous, Candidate: candidate, ListenerIdentity: "tcp|127.0.0.1:12345", SupervisorPID: 41, ErrorCode: "quiet_deadline"}
			lifecycle.RuntimeReceipt = func() (proxy.RuntimeUpgradeReceiptV1, error) { return receipt, nil }
			lifecycle.RuntimeApply = func(context.Context, installer.RuntimeArtifact, time.Duration) (proxy.RuntimeUpgradeReceiptV1, error) {
				return receipt, nil
			}
			lifecycle.DigestExecutable = func(string) (string, error) { return candidate.SHA256, nil }
			if scenario == "refresh bootstrap failed" {
				failure := errors.New("refresh bootstrap failed")
				platform.installRefreshErr = failure
				if _, err := lifecycle.Upgrade(context.Background(), installstate.OwnerHomebrew, candidate.Path); !errors.Is(err, failure) {
					t.Fatalf("genuine bootstrap failure was treated as pending success: %v", err)
				}
			} else {
				ctx, cancel := context.WithCancel(context.Background())
				lifecycle.Wait = func(context.Context, time.Duration) error { cancel(); return ctx.Err() }
				if err := lifecycle.reconcilePendingUpgrade(ctx, candidate, nil); !errors.Is(err, context.Canceled) {
					t.Fatalf("cancelled invocation kept retrying: %v", err)
				}
			}
			record, err := store.Load()
			if err != nil || record.BinaryDigest != previous.SHA256 || platform.live != previous.Path {
				t.Fatalf("failure discarded active runtime ownership: %+v %v", record, err)
			}
		})
	}
}

func TestPendingUpgradeResumesOnlyRecoverableSupervisorRestart(t *testing.T) {
	for _, code := range []string{"supervisor_restarted_before_handoff", "candidate_release_unproven", "recovery_release_unproven", "worker_not_quiescent"} {
		t.Run(code, func(t *testing.T) {
			lifecycle, platform, store, previous, candidate := homebrewUpgradeServiceFixture(t)
			receipts := proxy.RuntimeUpgradeStore{FS: store.FS, Roots: store.Roots}
			receipt := proxy.RuntimeUpgradeReceiptV1{SchemaVersion: 1, TransactionID: "restart", Generation: 1, Previous: previous, Candidate: candidate, ListenerIdentity: "tcp|127.0.0.1:12345", SupervisorPID: 41}
			for _, phase := range []string{"prepared", "waiting", "deferred"} {
				receipt.Phase = phase
				if phase == "deferred" {
					receipt.ErrorCode = code
				}
				if err := receipts.Save(receipt); err != nil {
					t.Fatal(err)
				}
			}
			// Reconstruct the entry after the normal-start recovery has durably
			// marked its interrupted pre-handoff transaction as deferred.
			lifecycle.RuntimeReceipt = (proxy.RuntimeUpgradeStore{FS: store.FS, Roots: store.Roots}).Load
			lifecycle.DigestExecutable = func(string) (string, error) { return candidate.SHA256, nil }
			apply := lifecycle.RuntimeApply
			attempts := 0
			lifecycle.RuntimeApply = func(ctx context.Context, artifact installer.RuntimeArtifact, wait time.Duration) (proxy.RuntimeUpgradeReceiptV1, error) {
				attempts++
				return apply(ctx, artifact, wait)
			}
			err := lifecycle.reconcilePendingUpgrade(context.Background(), candidate, nil)
			if code == "supervisor_restarted_before_handoff" {
				if err != nil || attempts != 1 || platform.live != candidate.Path {
					t.Fatalf("safe restart recovery was abandoned: attempts=%d err=%v", attempts, err)
				}
			} else if err == nil || attempts != 0 || platform.live != previous.Path {
				t.Fatalf("genuine failure retried: attempts=%d live=%s err=%v", attempts, platform.live, err)
			}
		})
	}
}

func TestPendingUpgradeWaitsForRecoveredProxyReadiness(t *testing.T) {
	for _, scenario := range []string{"starting", "transport race", "healthy transport failure", "authentication failure", "superseded during race"} {
		t.Run(scenario, func(t *testing.T) {
			lifecycle, platform, _, previous, candidate := homebrewUpgradeServiceFixture(t)
			receipt := proxy.RuntimeUpgradeReceiptV1{SchemaVersion: 1, TransactionID: "restarted", Generation: 1, Phase: "deferred", Previous: previous, Candidate: candidate, ListenerIdentity: "tcp|127.0.0.1:12345", SupervisorPID: 41, ErrorCode: "supervisor_restarted_before_handoff"}
			lifecycle.RuntimeReceipt = func() (proxy.RuntimeUpgradeReceiptV1, error) { return receipt, nil }
			lifecycle.DigestExecutable = func(string) (string, error) { return candidate.SHA256, nil }
			platform.refresh = candidate.Path
			if scenario == "starting" {
				platform.proxyHealthy = false
			}
			apply := lifecycle.RuntimeApply
			transportErr := &url.Error{Op: "Post", URL: "http://127.0.0.1:12345", Err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("fixture connection refused")}}
			authErr := errors.New("runtime upgrade request rejected: HTTP 401")
			attempts, waits := 0, 0
			lifecycle.RuntimeApply = func(ctx context.Context, artifact installer.RuntimeArtifact, timeout time.Duration) (proxy.RuntimeUpgradeReceiptV1, error) {
				attempts++
				if scenario == "starting" && !platform.proxyHealthy {
					t.Fatal("submitted handoff before recovered proxy was ready")
				}
				if attempts == 1 {
					switch scenario {
					case "transport race", "superseded during race":
						platform.proxyHealthy = false
						if scenario == "superseded during race" {
							receipt.Candidate.SHA256 = strings.Repeat("c", 64)
						}
						return proxy.RuntimeUpgradeReceiptV1{}, transportErr
					case "healthy transport failure":
						return proxy.RuntimeUpgradeReceiptV1{}, transportErr
					case "authentication failure":
						platform.proxyHealthy = false
						return proxy.RuntimeUpgradeReceiptV1{}, authErr
					}
				}
				return apply(ctx, artifact, timeout)
			}
			lifecycle.Wait = func(context.Context, time.Duration) error {
				waits++
				if waits > 1 {
					t.Fatal("ready proxy remained pending")
				}
				lock, err := lifecycle.MutationLocker.Acquire()
				if err != nil {
					t.Fatalf("startup wait held installer lock: %v", err)
				}
				if err := lock.Close(); err != nil {
					t.Fatal(err)
				}
				platform.proxyHealthy = true
				return nil
			}
			err := lifecycle.reconcilePendingUpgrade(context.Background(), candidate, nil)
			switch scenario {
			case "starting", "transport race":
				wantAttempts := 1
				if scenario == "transport race" {
					wantAttempts = 2
				}
				if err != nil || waits != 1 || attempts != wantAttempts || platform.live != candidate.Path {
					t.Fatalf("recovered proxy did not activate automatically: attempts=%d waits=%d err=%v", attempts, waits, err)
				}
			case "superseded during race":
				if err != nil || attempts != 1 || waits != 0 || platform.live != previous.Path {
					t.Fatalf("superseded race retried: attempts=%d waits=%d err=%v", attempts, waits, err)
				}
			default:
				if err == nil || attempts != 1 || waits != 0 || platform.live != previous.Path {
					t.Fatalf("genuine RPC failure was hidden: attempts=%d waits=%d err=%v", attempts, waits, err)
				}
			}
		})
	}
}

func TestPendingUpgradeKeepsExecutingRefreshAfterDeferredHealthRace(t *testing.T) {
	for _, scenario := range []string{"proxy recovering", "proxy missing", "proxy changed", "refresh missing", "refresh changed", "foreground proxy recovering"} {
		t.Run(scenario, func(t *testing.T) {
			lifecycle, platform, store, previous, candidate := homebrewUpgradeServiceFixture(t)
			receipt := proxy.RuntimeUpgradeReceiptV1{SchemaVersion: 1, TransactionID: "deferred-health-race", Generation: 1, Phase: "deferred", Previous: previous, Candidate: candidate, ListenerIdentity: "tcp|127.0.0.1:12345", SupervisorPID: 41, ErrorCode: "quiet_deadline"}
			lifecycle.RuntimeReceipt = func() (proxy.RuntimeUpgradeReceiptV1, error) { return receipt, nil }
			lifecycle.DigestExecutable = func(string) (string, error) { return candidate.SHA256, nil }
			lifecycle.RuntimeExecutable = previous.Path
			platform.refresh = candidate.Path
			platform.refreshHealthy = scenario == "foreground proxy recovering" // An executing retry has not exited yet.
			apply := lifecycle.RuntimeApply
			attempts, waits, restores := 0, 0, 0
			lifecycle.RuntimeApply = func(ctx context.Context, artifact installer.RuntimeArtifact, timeout time.Duration) (proxy.RuntimeUpgradeReceiptV1, error) {
				attempts++
				if attempts == 1 {
					// Readiness passed before submission; the post-deferral
					// observation is the first to see this state change.
					switch scenario {
					case "proxy recovering", "foreground proxy recovering":
						platform.proxyRunning, platform.proxyHealthy = false, false
					case "proxy missing":
						platform.proxyRegistered = false
					case "proxy changed":
						platform.live = candidate.Path
					case "refresh missing":
						platform.refreshRegistered = false
					case "refresh changed":
						platform.refresh = previous.Path
					}
					return receipt, nil
				}
				var err error
				receipt, err = apply(ctx, artifact, timeout)
				return receipt, err
			}
			restore := lifecycle.RuntimeRestoreRefresh
			lifecycle.RuntimeRestoreRefresh = func(ctx context.Context, snapshot servicePlatformSnapshot) error {
				restores++
				return restore(ctx, snapshot)
			}
			lifecycle.Wait = func(context.Context, time.Duration) error {
				waits++
				if waits > 1 {
					t.Fatal("recovered proxy remained pending")
				}
				if restores != 0 || !platform.refreshRegistered || platform.refresh != candidate.Path {
					t.Fatalf("retry removed its executing candidate refresh: restores=%d refresh=%s calls=%v", restores, platform.refresh, platform.calls)
				}
				record, err := store.Load()
				if err != nil || record.BinaryDigest != previous.SHA256 {
					t.Fatalf("deferred retry changed predecessor ownership: %+v %v", record, err)
				}
				lock, err := lifecycle.MutationLocker.Acquire()
				if err != nil {
					t.Fatalf("pending retry held installer lock during recovery: %v", err)
				}
				if err := lock.Close(); err != nil {
					t.Fatal(err)
				}
				platform.proxyRunning, platform.proxyHealthy = true, true
				return nil
			}
			var err error
			if scenario == "foreground proxy recovering" {
				_, err = lifecycle.Upgrade(context.Background(), installstate.OwnerHomebrew, candidate.Path)
			} else {
				err = lifecycle.reconcilePendingUpgrade(context.Background(), candidate, nil)
			}
			if scenario != "proxy recovering" {
				if !errors.Is(err, ErrServiceUnhealthy) || attempts != 1 || waits != 0 || restores != 1 {
					t.Fatalf("invalid service job was accepted: attempts=%d waits=%d restores=%d err=%v", attempts, waits, restores, err)
				}
				return
			}
			if err != nil || attempts != 2 || waits != 1 || restores != 0 || platform.live != candidate.Path || platform.refresh != candidate.Path {
				t.Fatalf("transient post-deferral readiness removed the executing refresh instead of retrying: attempts=%d waits=%d restores=%d live=%s refresh=%s err=%v calls=%v", attempts, waits, restores, platform.live, platform.refresh, err, platform.calls)
			}
			record, err := store.Load()
			if err != nil || record.BinaryDigest != candidate.SHA256 {
				t.Fatalf("recovered candidate ownership was not committed: %+v %v", record, err)
			}
		})
	}
}

func TestCommittedRefreshYieldsToForegroundInstaller(t *testing.T) {
	lifecycle, platform, store, previous, candidate := homebrewUpgradeServiceFixture(t)
	receipt := proxy.RuntimeUpgradeReceiptV1{SchemaVersion: 1, TransactionID: "foreground", Generation: 1, Phase: "committed", Previous: previous, Candidate: candidate, ListenerIdentity: "tcp|127.0.0.1:12345", SupervisorPID: 41}
	lifecycle.RuntimeReceipt = func() (proxy.RuntimeUpgradeReceiptV1, error) { return receipt, nil }
	lifecycle.DigestExecutable = func(string) (string, error) { return candidate.SHA256, nil }
	platform.live, platform.refresh = candidate.Path, candidate.Path
	lifecycle.RuntimeApply = func(context.Context, installer.RuntimeArtifact, time.Duration) (proxy.RuntimeUpgradeReceiptV1, error) {
		t.Fatal("foreground-owned commit submitted another handoff")
		return receipt, nil
	}
	lock, err := lifecycle.MutationLocker.Acquire()
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	lifecycle.Wait = func(context.Context, time.Duration) error {
		return errors.New("foreground installer is waiting for refresh exit")
	}
	if err := lifecycle.reconcilePendingUpgrade(context.Background(), candidate, nil); err != nil {
		t.Fatalf("committed refresh waited for installer that needs its successful exit: %v", err)
	}
	record, err := store.Load()
	if err != nil || record.BinaryDigest != previous.SHA256 {
		t.Fatalf("refresh stole foreground ownership reconciliation: %+v %v", record, err)
	}
}

type foregroundUpgradeRefreshPlatform struct {
	*retainedServicePlatform
	refreshEntry func() error
}

func (platform foregroundUpgradeRefreshPlatform) InstallRefresh(ctx context.Context, path string) error {
	if err := platform.retainedServicePlatform.InstallRefresh(ctx, path); err != nil {
		return err
	}
	return platform.refreshEntry()
}

func TestHomebrewQuietUpgradeRefreshCompletesBeforeOwnershipSave(t *testing.T) {
	lifecycle, platform, store, previous, candidate := homebrewUpgradeServiceFixture(t)
	lifecycle.DigestExecutable = func(string) (string, error) { return candidate.SHA256, nil }
	var receipt proxy.RuntimeUpgradeReceiptV1
	lifecycle.RuntimeReceipt = func() (proxy.RuntimeUpgradeReceiptV1, error) { return receipt, nil }
	apply := lifecycle.RuntimeApply
	lifecycle.RuntimeApply = func(ctx context.Context, artifact installer.RuntimeArtifact, wait time.Duration) (proxy.RuntimeUpgradeReceiptV1, error) {
		var err error
		receipt, err = apply(ctx, artifact, wait)
		return receipt, err
	}
	refreshExited := false
	lifecycle.Platform = foregroundUpgradeRefreshPlatform{retainedServicePlatform: platform, refreshEntry: func() error {
		record, err := store.Load()
		if err != nil || record.BinaryDigest != previous.SHA256 || receipt.Phase != "committed" {
			t.Fatalf("refresh fixture missed foreground commit window: %+v %+v %v", receipt, record, err)
		}
		refresh := *lifecycle
		refresh.Wait = func(context.Context, time.Duration) error {
			return errors.New("refresh deadlocked on foreground installer lock")
		}
		if err := refresh.reconcilePendingUpgrade(context.Background(), candidate, nil); err != nil {
			return err
		}
		refreshExited = true
		return nil
	}}
	if err := runServiceWithLifecycle([]string{"upgrade", "--owner=homebrew", "--candidate-executable=" + candidate.Path}, lifecycle, io.Discard); err != nil {
		t.Fatal(err)
	}
	record, err := store.Load()
	if err != nil || !refreshExited || record.BinaryDigest != candidate.SHA256 || platform.live != candidate.Path {
		t.Fatalf("quiet foreground upgrade did not settle: exited=%t record=%+v err=%v", refreshExited, record, err)
	}
}

func TestCommittedRefreshReconcilesAbandonedOwnership(t *testing.T) {
	lifecycle, platform, store, previous, candidate := homebrewUpgradeServiceFixture(t)
	receipt := proxy.RuntimeUpgradeReceiptV1{SchemaVersion: 1, TransactionID: "abandoned", Generation: 1, Phase: "committed", Previous: previous, Candidate: candidate, ListenerIdentity: "tcp|127.0.0.1:12345", SupervisorPID: 41}
	lifecycle.RuntimeReceipt = func() (proxy.RuntimeUpgradeReceiptV1, error) { return receipt, nil }
	lifecycle.DigestExecutable = func(string) (string, error) { return candidate.SHA256, nil }
	platform.live, platform.refresh = candidate.Path, candidate.Path
	lifecycle.RuntimeApply = func(context.Context, installer.RuntimeArtifact, time.Duration) (proxy.RuntimeUpgradeReceiptV1, error) {
		t.Fatal("abandoned committed ownership submitted another handoff")
		return receipt, nil
	}
	if err := lifecycle.reconcilePendingUpgrade(context.Background(), candidate, nil); err != nil {
		t.Fatal(err)
	}
	record, err := store.Load()
	if err != nil || record.BinaryDigest != candidate.SHA256 {
		t.Fatalf("abandoned committed ownership was not reconciled: %+v %v", record, err)
	}
}

func TestDeferredRefreshKeepsTryingAfterInstallerLockRelease(t *testing.T) {
	lifecycle, platform, _, previous, candidate := homebrewUpgradeServiceFixture(t)
	receipt := proxy.RuntimeUpgradeReceiptV1{SchemaVersion: 1, TransactionID: "deferred", Generation: 1, Phase: "deferred", Previous: previous, Candidate: candidate, ListenerIdentity: "tcp|127.0.0.1:12345", SupervisorPID: 41, ErrorCode: "quiet_deadline"}
	lifecycle.RuntimeReceipt = func() (proxy.RuntimeUpgradeReceiptV1, error) { return receipt, nil }
	lifecycle.DigestExecutable = func(string) (string, error) { return candidate.SHA256, nil }
	platform.refresh = candidate.Path
	lock, err := lifecycle.MutationLocker.Acquire()
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	waits := 0
	lifecycle.Wait = func(context.Context, time.Duration) error {
		waits++
		if waits != 1 {
			t.Fatal("deferred retry did not resume after installer released lock")
		}
		if platform.live != previous.Path {
			t.Fatal("held installer lock admitted a handoff")
		}
		return lock.Close()
	}
	if err := lifecycle.reconcilePendingUpgrade(context.Background(), candidate, nil); err != nil {
		t.Fatal(err)
	}
	if waits != 1 || platform.live != candidate.Path {
		t.Fatalf("deferred refresh stopped when installer held lock: waits=%d live=%s", waits, platform.live)
	}
}

func TestHomebrewInstallWaitsForOlderPendingRetry(t *testing.T) {
	lifecycle, platform, store, previous, pending := homebrewUpgradeServiceFixture(t)
	newer := installer.RuntimeArtifact{Path: filepath.Join(t.TempDir(), "retained-newer", "cq"), SHA256: strings.Repeat("c", 64), Version: "0.34.2", ProtocolVersion: installer.RuntimeUpgradeProtocolVersion}
	artifacts := lifecycle.RuntimeArtifacts.(serviceUpgradeArtifacts)
	artifacts[lifecycle.Executable], artifacts[newer.Path] = newer, newer
	var installed atomic.Value
	installed.Store(pending.SHA256)
	lifecycle.DigestExecutable = func(string) (string, error) { return installed.Load().(string), nil }
	receipt := proxy.RuntimeUpgradeReceiptV1{SchemaVersion: 1, TransactionID: "older-pending", Generation: 1, Phase: "deferred", Previous: previous, Candidate: pending, ListenerIdentity: "tcp|127.0.0.1:12345", SupervisorPID: 41, ErrorCode: "quiet_deadline"}
	lifecycle.RuntimeReceipt = func() (proxy.RuntimeUpgradeReceiptV1, error) { return receipt, nil }
	platform.refresh = pending.Path
	background := *lifecycle
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	background.RuntimeApply = func(context.Context, installer.RuntimeArtifact, time.Duration) (proxy.RuntimeUpgradeReceiptV1, error) {
		close(entered) // The real shared installer lock and digest guard passed.
		<-release
		return receipt, nil
	}
	background.Wait = func(context.Context, time.Duration) error { return nil }
	backgroundDone := make(chan error, 1)
	go func() { backgroundDone <- background.reconcilePendingUpgrade(context.Background(), pending, nil) }()
	drained := false
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(release) })
		if !drained {
			select {
			case <-backgroundDone:
			case <-time.After(time.Second):
				t.Error("pending retry did not stop")
			}
		}
	})
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("pending retry did not acquire lock")
	}
	installed.Store(newer.SHA256) // Homebrew publishes its newer package link.
	waits := 0
	lifecycle.Wait = func(ctx context.Context, interval time.Duration) error {
		waits++
		if waits != 1 || interval != 100*time.Millisecond {
			t.Fatalf("foreground lock polling: waits=%d interval=%s", waits, interval)
		}
		releaseOnce.Do(func() { close(release) })
		select {
		case err := <-backgroundDone:
			drained = true
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if err := runServiceWithLifecycle([]string{"install", "--owner=homebrew"}, lifecycle, io.Discard); err != nil {
		t.Fatalf("newer package was rejected by older pending retry: %v", err)
	}
	record, err := store.Load()
	if err != nil || waits != 1 || record.BinaryDigest != newer.SHA256 || platform.live != newer.Path {
		t.Fatalf("newer package did not supersede pending runtime: waits=%d record=%+v err=%v", waits, record, err)
	}
}

func TestServiceUpgradeAcceptsBoundedWaitTimeout(t *testing.T) {
	for _, tc := range []struct {
		flags []string
		want  time.Duration
	}{{nil, 0}, {[]string{"--wait-timeout=15s"}, 15 * time.Second}, {[]string{"--wait-timeout", "30s"}, 30 * time.Second}, {[]string{"--wait-timeout=1s"}, time.Second}, {[]string{"--wait-timeout=15000ms"}, 15 * time.Second}, {[]string{"--wait-timeout=0"}, 0}} {
		args := append([]string{"upgrade", "--owner=homebrew", "--candidate-executable=" + testutil.Abs("/tmp/cq")}, tc.flags...)
		if command, err := parseServiceCommand(args); err != nil || command.WaitTimeout != tc.want {
			t.Errorf("bounded wait %v: got %v, %v", tc.flags, command.WaitTimeout, err)
		}
	}
}

func TestServiceUpgradeRejectsInvalidWaitTimeoutBeforeMutation(t *testing.T) {
	for _, flags := range [][]string{{"--wait-timeout"}, {"--wait-timeout="}, {"--wait-timeout=bad"}, {"--wait-timeout=-1s"}, {"--wait-timeout=31s"}, {"--wait-timeout=500ms"}, {"--wait-timeout=1.5s"}, {"--wait-timeout=0", "--wait-timeout=15s"}} {
		lifecycle, platform, _ := newServiceHarness(t)
		args := append([]string{"upgrade", "--owner=homebrew", "--candidate-executable=" + testutil.Abs("/tmp/cq")}, flags...)
		if err := runServiceWithLifecycle(args, lifecycle, io.Discard); err == nil || !strings.Contains(err.Error(), "--wait-timeout") {
			t.Errorf("invalid wait accepted: %v: %v", flags, err)
		}
		if len(platform.calls) != 0 {
			t.Fatalf("invalid wait mutated platform: %v", platform.calls)
		}
	}
	for _, action := range []string{"status", "restart", "install"} {
		if _, err := parseServiceCommand([]string{action, "--wait-timeout=0"}); err == nil || !strings.Contains(err.Error(), "only valid with upgrade") {
			t.Errorf("wait accepted with %s: %v", action, err)
		}
	}
	for _, invalid := range []time.Duration{-time.Second, time.Millisecond, 31 * time.Second} {
		lifecycle, platform, _, _, candidate := homebrewUpgradeServiceFixture(t)
		if _, err := lifecycle.upgradeWithWaitTimeout(context.Background(), installstate.OwnerHomebrew, candidate.Path, invalid); err == nil || len(platform.calls) != 0 {
			t.Errorf("invalid lifecycle wait reached platform: %v: %v", invalid, err)
		}
	}
}

func TestServiceUpgradeForwardsWaitTimeoutIncludingRollback(t *testing.T) {
	for _, tc := range []struct {
		name     string
		flags    []string
		want     time.Duration
		rollback bool
	}{{"default", nil, 0, false}, {"explicit zero", []string{"--wait-timeout=0"}, 0, false}, {"bounded", []string{"--wait-timeout=15s"}, 15 * time.Second, false}, {"bounded rollback", []string{"--wait-timeout=15s"}, 15 * time.Second, true}} {
		t.Run(tc.name, func(t *testing.T) {
			lifecycle, platform, _, previous, candidate := homebrewUpgradeServiceFixture(t)
			apply := lifecycle.RuntimeApply
			var waits []time.Duration
			lifecycle.RuntimeApply = func(ctx context.Context, artifact installer.RuntimeArtifact, wait time.Duration) (proxy.RuntimeUpgradeReceiptV1, error) {
				waits = append(waits, wait)
				return apply(ctx, artifact, wait)
			}
			if tc.rollback {
				platform.installRefreshErr = errors.New("refresh failed")
			}
			args := append([]string{"upgrade", "--owner=homebrew", "--candidate-executable=" + candidate.Path}, tc.flags...)
			err := runServiceWithLifecycle(args, lifecycle, io.Discard)
			wantCalls := 1
			if tc.rollback {
				wantCalls = 2
				if platform.live != previous.Path {
					t.Fatal("bounded rollback did not retain previous runtime")
				}
			}
			if (err != nil) != tc.rollback || len(waits) != wantCalls {
				t.Fatalf("wait propagation: %v, %v", waits, err)
			}
			for _, wait := range waits {
				if wait != tc.want {
					t.Fatalf("runtime wait = %v, want %v", wait, tc.want)
				}
			}
		})
	}
}

func TestHomebrewUpgradeReconcilesVerifiedSelectedRuntimeWithoutHandoff(t *testing.T) {
	for _, phase := range []string{"committed", "deferred", "rolled_back"} {
		t.Run(phase, func(t *testing.T) {
			lifecycle, platform, store, previous, candidate := homebrewUpgradeServiceFixture(t)
			selected := previous
			if phase == "committed" {
				if _, err := lifecycle.Upgrade(context.Background(), installstate.OwnerHomebrew, candidate.Path); err != nil {
					t.Fatal(err)
				}
				selected = candidate
			}
			receipt := proxy.RuntimeUpgradeReceiptV1{SchemaVersion: 1, TransactionID: "prior-attempt", Generation: 2, Phase: phase, Previous: previous, Candidate: candidate, ListenerIdentity: "tcp|127.0.0.1:12345", SupervisorPID: 41}
			lifecycle.RuntimeReceipt = func() (proxy.RuntimeUpgradeReceiptV1, error) { return receipt, nil }
			platform.calls = nil
			lifecycle.RuntimeApply = func(context.Context, installer.RuntimeArtifact, time.Duration) (proxy.RuntimeUpgradeReceiptV1, error) {
				t.Fatal("verified live artifact unnecessarily handed off")
				return proxy.RuntimeUpgradeReceiptV1{}, nil
			}
			lifecycle.RuntimePrune = func(context.Context) error { t.Fatal("package reconciliation pruned rollback artifacts"); return nil }
			refreshRuns := platform.refreshRuns
			got, err := lifecycle.Upgrade(context.Background(), installstate.OwnerHomebrew, selected.Path)
			if err != nil || got != receipt || platform.live != selected.Path || platform.refresh != selected.Path {
				t.Fatalf("same-runtime reconciliation=%+v err=%v", got, err)
			}
			record, err := store.Load()
			if err != nil || record.BinaryDigest != selected.SHA256 || record.Version != selected.Version {
				t.Fatalf("reconciled ownership=%+v err=%v", record, err)
			}
			if platform.refreshRuns != refreshRuns {
				t.Fatalf("healthy selected refresh was restarted: %v", platform.calls)
			}
		})
	}
}

func TestHomebrewSameRuntimeReconcilesUnhealthyOrDifferentRefresh(t *testing.T) {
	for _, condition := range []string{"unhealthy", "unregistered", "wrong target"} {
		t.Run(condition, func(t *testing.T) {
			lifecycle, platform, _, previous, candidate := homebrewUpgradeServiceFixture(t)
			if _, err := lifecycle.Upgrade(context.Background(), installstate.OwnerHomebrew, candidate.Path); err != nil {
				t.Fatal(err)
			}
			receipt := proxy.RuntimeUpgradeReceiptV1{SchemaVersion: 1, TransactionID: "prior-attempt", Generation: 2, Phase: "committed", Previous: previous, Candidate: candidate, ListenerIdentity: "tcp|127.0.0.1:12345", SupervisorPID: 41}
			lifecycle.RuntimeReceipt = func() (proxy.RuntimeUpgradeReceiptV1, error) { return receipt, nil }
			lifecycle.RuntimeApply = func(context.Context, installer.RuntimeArtifact, time.Duration) (proxy.RuntimeUpgradeReceiptV1, error) {
				t.Fatal("refresh reconciliation changed the runtime")
				return proxy.RuntimeUpgradeReceiptV1{}, nil
			}
			switch condition {
			case "unhealthy":
				platform.refreshHealthy = false
			case "unregistered":
				platform.refreshRegistered = false
			case "wrong target":
				platform.refresh = previous.Path
			}
			platform.calls = nil
			refreshRuns := platform.refreshRuns
			got, err := lifecycle.Upgrade(context.Background(), installstate.OwnerHomebrew, candidate.Path)
			if condition == "unhealthy" {
				if !errors.Is(err, ErrServiceUnhealthy) || platform.refreshHealthy {
					t.Fatalf("unhealthy refresh was falsely accepted: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if got != receipt || platform.live != candidate.Path || platform.refreshRuns != refreshRuns+1 {
				t.Fatalf("refresh reconciliation changed runtime or skipped repair: receipt=%+v calls=%v err=%v", got, platform.calls, err)
			}
		})
	}
}

func TestHomebrewUpgradeDoesNotReconcileUnprovenLiveArtifact(t *testing.T) {
	for _, scenario := range []string{"unhealthy", "not registered", "not running", "same version different digest", "receipt selects another artifact", "active receipt", "ownership mismatch"} {
		t.Run(scenario, func(t *testing.T) {
			lifecycle, platform, store, previous, candidate := homebrewUpgradeServiceFixture(t)
			receipt := proxy.RuntimeUpgradeReceiptV1{SchemaVersion: 1, TransactionID: "prior-attempt", Generation: 2, Phase: "deferred", Previous: previous, Candidate: candidate, ListenerIdentity: "tcp|127.0.0.1:12345", SupervisorPID: 41}
			path := previous.Path
			switch scenario {
			case "unhealthy":
				platform.proxyHealthy = false
			case "not registered":
				platform.proxyRegistered = false
			case "not running":
				platform.proxyRunning = false
			case "same version different digest":
				candidate.Version = previous.Version
				lifecycle.RuntimeArtifacts.(serviceUpgradeArtifacts)[candidate.Path] = candidate
				path = candidate.Path
			case "receipt selects another artifact":
				receipt.Phase = "committed"
			case "active receipt":
				receipt.Phase = "waiting"
			case "ownership mismatch":
				record, err := store.Load()
				if err != nil {
					t.Fatal(err)
				}
				record.BinaryDigest = strings.Repeat("c", 64)
				if err := store.Save(record); err != nil {
					t.Fatal(err)
				}
			}
			lifecycle.RuntimeReceipt = func() (proxy.RuntimeUpgradeReceiptV1, error) { return receipt, nil }
			barrierErr := errors.New("runtime handoff barrier retained")
			called := false
			lifecycle.RuntimeApply = func(context.Context, installer.RuntimeArtifact, time.Duration) (proxy.RuntimeUpgradeReceiptV1, error) {
				called = true
				return proxy.RuntimeUpgradeReceiptV1{}, barrierErr
			}
			_, err := lifecycle.Upgrade(context.Background(), installstate.OwnerHomebrew, path)
			if !called || !errors.Is(err, barrierErr) {
				t.Fatalf("unproven selection bypassed handoff: called=%v err=%v", called, err)
			}
		})
	}
}

func TestHomebrewSameRuntimeReconciliationRestoresMetadataOnFailure(t *testing.T) {
	for _, failure := range []string{"refresh", "ownership"} {
		t.Run(failure, func(t *testing.T) {
			lifecycle, platform, store, previous, candidate := homebrewUpgradeServiceFixture(t)
			receipt := proxy.RuntimeUpgradeReceiptV1{SchemaVersion: 1, TransactionID: "prior-attempt", Generation: 2, Phase: "deferred", Previous: previous, Candidate: candidate, ListenerIdentity: "tcp|127.0.0.1:12345", SupervisorPID: 41}
			lifecycle.RuntimeReceipt = func() (proxy.RuntimeUpgradeReceiptV1, error) { return receipt, nil }
			lifecycle.RuntimeApply = func(context.Context, installer.RuntimeArtifact, time.Duration) (proxy.RuntimeUpgradeReceiptV1, error) {
				t.Fatal("metadata rollback switched unchanged runtime")
				return receipt, nil
			}
			if failure == "refresh" {
				platform.refreshHealthy = false
				platform.installRefreshErr = errors.New("refresh failed")
			} else {
				lifecycle.Store = &failCandidateOwnershipStore{serviceStateStore: store, candidate: previous.SHA256}
			}
			got, err := lifecycle.Upgrade(context.Background(), installstate.OwnerHomebrew, previous.Path)
			if err == nil || got != receipt || platform.live != previous.Path || platform.refresh != previous.Path {
				t.Fatalf("metadata failure changed live selection: %+v %v", got, err)
			}
			record, loadErr := store.Load()
			if loadErr != nil || record.BinaryDigest != previous.SHA256 {
				t.Fatalf("metadata rollback lost previous ownership: %+v %v", record, loadErr)
			}
		})
	}
}

func TestHomebrewUpgradePrunesAfterOwnershipSettles(t *testing.T) {
	for _, rollback := range []bool{false, true} {
		t.Run(fmt.Sprint(rollback), func(t *testing.T) {
			lifecycle, platform, store, previous, candidate := homebrewUpgradeServiceFixture(t)
			expected := candidate
			if rollback {
				platform.installRefreshErr = errors.New("refresh failed")
				expected = previous
			}
			pruned := false
			lifecycle.RuntimePrune = func(context.Context) error {
				pruned = true
				record, err := store.Load()
				if err != nil || record.BinaryDigest != expected.SHA256 || platform.live != expected.Path || platform.refresh != expected.Path {
					t.Fatalf("pruned before selection settled: %+v %v", record, err)
				}
				return errors.New("cleanup failed")
			}
			_, err := lifecycle.Upgrade(context.Background(), installstate.OwnerHomebrew, candidate.Path)
			if !pruned || (err != nil) != rollback {
				t.Fatalf("cleanup failure changed upgrade outcome: pruned=%v err=%v", pruned, err)
			}
		})
	}
}
func TestHomebrewRevertSelectsPreviousArtifact(t *testing.T) {
	lifecycle, platform, store, previous, candidate := homebrewUpgradeServiceFixture(t)
	platform.installRefreshErr = errors.New("refresh failed")
	receipt, err := lifecycle.Upgrade(context.Background(), installstate.OwnerHomebrew, candidate.Path)
	if err == nil || receipt.Candidate != previous || platform.live != previous.Path || platform.refresh != previous.Path {
		t.Fatalf("refresh failure lost previous selection: %+v %v", receipt, err)
	}
	record, err := store.Load()
	if err != nil || record.BinaryDigest != previous.SHA256 {
		t.Fatalf("ownership changed on failed upgrade: %+v %v", record, err)
	}
	for _, call := range platform.calls {
		if call == "restore" || call == "restart-proxy" || call == "remove-proxy" {
			t.Fatalf("rollback restarted proxy job: %v", platform.calls)
		}
	}
}

type failCandidateOwnershipStore struct {
	serviceStateStore
	candidate string
	failed    bool
}

func (store *failCandidateOwnershipStore) Save(record installstate.Record) error {
	if record.BinaryDigest == store.candidate && !store.failed {
		store.failed = true
		return errors.New("transient ownership write failure")
	}
	return store.serviceStateStore.Save(record)
}

func TestHomebrewOwnershipSaveFailureRestoresPreviousRecord(t *testing.T) {
	lifecycle, platform, store, previous, candidate := homebrewUpgradeServiceFixture(t)
	lifecycle.Store = &failCandidateOwnershipStore{serviceStateStore: store, candidate: candidate.SHA256}
	if _, err := lifecycle.Upgrade(context.Background(), installstate.OwnerHomebrew, candidate.Path); err == nil {
		t.Fatal("ownership save failure was hidden")
	}
	record, err := store.Load()
	if err != nil || record.BinaryDigest != previous.SHA256 || record.Version != previous.Version || platform.live != previous.Path || platform.refresh != previous.Path {
		t.Fatalf("rollback ownership disagrees with previous runtime: %+v %v", record, err)
	}
}

type strictRetainedSnapshotPlatform struct{ *retainedServicePlatform }

func (*strictRetainedSnapshotPlatform) Preflight(context.Context, string) error {
	return installstate.ErrOwnershipConflict
}

func TestHomebrewSnapshotUsesRetainedOwnershipAndRestores(t *testing.T) {
	lifecycle, platform, store, _, candidate := homebrewUpgradeServiceFixture(t)
	if _, err := lifecycle.Upgrade(context.Background(), installstate.OwnerHomebrew, candidate.Path); err != nil {
		t.Fatal(err)
	}
	lifecycle.Platform = &strictRetainedSnapshotPlatform{platform}
	checked := false
	lifecycle.RuntimePreflight = func(_ context.Context, record installstate.Record) error {
		checked = record.BinaryDigest == candidate.SHA256 && record.Executable == lifecycle.Executable
		if !checked {
			return installstate.ErrOwnershipConflict
		}
		return nil
	}
	path := filepath.Join(store.Roots.State, "private", "snapshot.json")
	if err := lifecycle.Snapshot(context.Background(), installstate.OwnerHomebrew, path); err != nil {
		t.Fatal(err)
	}
	if !checked {
		t.Fatal("snapshot skipped retained ownership preflight")
	}
	if err := lifecycle.Restore(context.Background(), installstate.OwnerHomebrew, path); err != nil {
		t.Fatal(err)
	}
	record, err := store.Load()
	if err != nil || record.BinaryDigest != candidate.SHA256 {
		t.Fatalf("snapshot restore changed selected ownership: %+v %v", record, err)
	}
}

func TestHomebrewSnapshotRestorePreflightsBeforeChangingJobs(t *testing.T) {
	lifecycle, platform, store, _, _ := homebrewUpgradeServiceFixture(t)
	path := filepath.Join(store.Roots.State, "private", "snapshot.json")
	if err := lifecycle.Snapshot(context.Background(), installstate.OwnerHomebrew, path); err != nil {
		t.Fatal(err)
	}
	platform.calls = nil
	lifecycle.RuntimeSnapshotCheck = func(context.Context, servicePlatformSnapshot) error {
		return errors.New("snapshot executable unavailable")
	}
	if err := lifecycle.Restore(context.Background(), installstate.OwnerHomebrew, path); err == nil {
		t.Fatal("snapshot with unavailable executable restored")
	}
	if len(platform.calls) != 0 {
		t.Fatalf("rejected snapshot changed jobs: %v", platform.calls)
	}
}
func TestHomebrewTrueUninstallRemovesJobsAndState(t *testing.T) {
	lifecycle, platform, store, _, _ := homebrewUpgradeServiceFixture(t)
	if err := lifecycle.Uninstall(context.Background(), installstate.OwnerHomebrew); err != nil {
		t.Fatal(err)
	}
	if platform.proxyRegistered || platform.refreshRegistered {
		t.Fatal("true uninstall retained jobs")
	}
	if _, err := store.Load(); !errors.Is(err, installstate.ErrNotInstalled) {
		t.Fatalf("ownership retained: %v", err)
	}
	if !strings.Contains(strings.Join(platform.calls, ","), "clean-runtime") {
		t.Fatal("runtime artifacts not cleaned")
	}
}
func TestHomebrewUpgradeDeferralKeepsOwnership(t *testing.T) {
	lifecycle, platform, store, previous, candidate := homebrewUpgradeServiceFixture(t)
	lifecycle.RuntimeApply = func(context.Context, installer.RuntimeArtifact, time.Duration) (proxy.RuntimeUpgradeReceiptV1, error) {
		return proxy.RuntimeUpgradeReceiptV1{Phase: "deferred", Previous: previous, Candidate: candidate, ErrorCode: "worker_not_quiescent"}, nil
	}
	receipt, err := lifecycle.Upgrade(context.Background(), installstate.OwnerHomebrew, candidate.Path)
	if !errors.Is(err, ErrServiceUpgradeDeferred) || receipt.Phase != "deferred" || !strings.Contains(err.Error(), "worker_not_quiescent") {
		t.Fatalf("deferred reported success: %+v %v", receipt, err)
	}
	record, _ := store.Load()
	if record.BinaryDigest != previous.SHA256 || platform.live != previous.Path {
		t.Fatal("deferral changed selection")
	}
}
func TestLegacyHomebrewBootstrapReportsMaintenanceTransition(t *testing.T) {
	lifecycle, platform, _, _, candidate := homebrewUpgradeServiceFixture(t)
	lifecycle.RuntimePreflight = func(context.Context, installstate.Record) error { return ErrServiceUpgradeMaintenance }
	if _, err := lifecycle.Upgrade(context.Background(), installstate.OwnerHomebrew, candidate.Path); !errors.Is(err, ErrServiceUpgradeMaintenance) {
		t.Fatalf("unsupported predecessor: %v", err)
	}
	if len(platform.calls) != 0 {
		t.Fatalf("legacy transition mutated jobs: %v", platform.calls)
	}
}
func TestServiceUpgradeParserRequiresNativeHomebrewCandidate(t *testing.T) {
	candidate := testutil.Abs("/tmp/cq")
	command, err := parseServiceCommand([]string{"upgrade", "--owner=homebrew", "--candidate-executable=" + candidate, "--service-executable=" + testutil.Abs("/opt/homebrew/bin/cq"), "--json"})
	if err != nil || command.CandidateExecutable != candidate {
		t.Fatalf("upgrade parser: %+v %v", command, err)
	}
	for _, args := range [][]string{{"upgrade", "--owner=go", "--candidate-executable=" + candidate}, {"upgrade", "--owner=homebrew"}, {"upgrade", "--owner=homebrew", "--candidate-executable=relative"}, {"status", "--candidate-executable=" + candidate}} {
		if _, err := parseServiceCommand(args); err == nil {
			t.Fatalf("accepted invalid candidate args: %v", args)
		}
	}
}

func TestHomebrewUpgradeProtocolBoundaryPreservesLivePredecessor(t *testing.T) {
	lifecycle, platform, store, previous, candidate := homebrewUpgradeServiceFixture(t)
	previous.ProtocolVersion = 1
	candidate.ProtocolVersion = 2
	lifecycle.RuntimeArtifacts = serviceUpgradeArtifacts{lifecycle.Executable: previous, previous.Path: previous, candidate.Path: candidate}
	before, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	applied := false
	lifecycle.RuntimeApply = func(context.Context, installer.RuntimeArtifact, time.Duration) (proxy.RuntimeUpgradeReceiptV1, error) {
		applied = true
		return proxy.RuntimeUpgradeReceiptV1{}, nil
	}
	_, err = lifecycle.Upgrade(context.Background(), installstate.OwnerHomebrew, candidate.Path)
	if !errors.Is(err, ErrServiceUpgradeMaintenance) {
		t.Fatalf("protocol boundary error=%v, want maintenance before runtime RPC", err)
	}
	if applied || !reflect.DeepEqual(platform.calls, []string{"inspect"}) || platform.live != previous.Path || platform.refresh != previous.Path {
		t.Fatalf("protocol rejection mutated service: applied=%v calls=%v live=%s", applied, platform.calls, platform.live)
	}
	after, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatal("protocol rejection changed package ownership")
	}
}

func TestPendingUpgradeLetsUnansweredRequestsFinishBetweenDrains(t *testing.T) {
	for _, tc := range []struct {
		name string
		last map[string]bool
	}{
		{"original closed", map[string]bool{"second": true}},
		{"sample unavailable", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {

			lifecycle, platform, _, previous, candidate := homebrewUpgradeServiceFixture(t)
			receipt := proxy.RuntimeUpgradeReceiptV1{SchemaVersion: 1, TransactionID: "busy", Generation: 1, Phase: "deferred", Previous: previous, Candidate: candidate, ListenerIdentity: "tcp|127.0.0.1:12345", SupervisorPID: 41, ErrorCode: "quiet_deadline"}
			lifecycle.RuntimeReceipt = func() (proxy.RuntimeUpgradeReceiptV1, error) { return receipt, nil }
			lifecycle.DigestExecutable = func(string) (string, error) { return candidate.SHA256, nil }
			platform.refresh = candidate.Path
			waits, attempts, checks := 0, 0, 0
			lifecycle.unansweredRequests = func(context.Context, proxy.RuntimeUpgradeReceiptV1) map[string]bool {
				// The second request overlaps the first and stays open after it finishes.
				switch waits {
				case 0:
					return map[string]bool{"first": true}
				case 1, 2:
					return map[string]bool{"first": true, "second": true}
				default:
					return tc.last
				}
			}
			lifecycle.reconcileIdleDesktop = func(context.Context) error { checks++; return nil }
			lifecycle.Wait = func(ctx context.Context, delay time.Duration) error {
				waits++
				if waits > 3 || delay > 5*time.Second {
					t.Fatalf("did not retry promptly after the original request finished: waits=%d delay=%v", waits, delay)
				}
				return ctx.Err()
			}
			apply := lifecycle.RuntimeApply
			lifecycle.RuntimeApply = func(ctx context.Context, target installer.RuntimeArtifact, delay time.Duration) (proxy.RuntimeUpgradeReceiptV1, error) {
				attempts++
				if attempts == 1 {
					return receipt, nil
				}
				if waits != 3 || checks != 3 {
					t.Fatalf("paused new traffic again with the original request outstanding: waits=%d desktop checks=%d", waits, checks)
				}
				return apply(ctx, target, delay)
			}
			if err := lifecycle.reconcilePendingUpgrade(context.Background(), candidate, nil); err != nil || attempts != 2 || platform.live != candidate.Path {
				t.Fatalf("handoff failed: attempts=%d err=%v", attempts, err)
			}
		})
	}
}
