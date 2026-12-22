package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/installer"
	"github.com/jacobcxdev/cq/internal/installstate"
	"github.com/jacobcxdev/cq/internal/testutil"
)

func TestServiceCommandRestrictsLegacyMSIExecutable(t *testing.T) {
	name := filepath.Join(t.TempDir(), "cq.exe")
	option := "--legacy-msi-executable=" + name
	for _, action := range []string{"install", "uninstall"} {
		if _, err := parseServiceCommand([]string{action, "--owner=winget", option}); err != nil {
			t.Errorf("legacy MSI %s: %v", action, err)
		}
	}
	for _, args := range [][]string{
		{"install", "--owner=manual", option},
		{"status", option},
		{"install", "--owner=winget", option, option},
		{"uninstall", "--owner=winget", "--legacy-msi-executable="},
		{"uninstall", "--owner=winget", "--legacy-msi-executable=cq.exe"},
		{"uninstall", "--owner=winget", option, "--service-executable=" + name},
	} {
		if _, err := parseServiceCommand(args); err == nil {
			t.Errorf("accepted legacy MSI arguments %v", args)
		}
	}
}

func TestRunServiceInstallDefaultsToManualOwner(t *testing.T) {
	lifecycle, _, store := newServiceHarness(t)

	if err := runServiceWithLifecycle([]string{"install"}, lifecycle, io.Discard); err != nil {
		t.Fatalf("runServiceWithLifecycle() error = %v", err)
	}
	record, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if record.Owner != installstate.OwnerManual {
		t.Fatalf("owner = %q, want manual", record.Owner)
	}
}

func TestRunServiceInstallAcceptsHiddenPackageOwner(t *testing.T) {
	lifecycle, _, store := newServiceHarness(t)

	if err := runServiceWithLifecycle([]string{"install", "--owner=homebrew"}, lifecycle, io.Discard); err != nil {
		t.Fatalf("runServiceWithLifecycle() error = %v", err)
	}
	record, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if record.Owner != installstate.OwnerHomebrew {
		t.Fatalf("owner = %q, want homebrew", record.Owner)
	}
}

func TestServiceCommandAcceptsHomebrewStableExecutableOnly(t *testing.T) {
	stable := testutil.Abs("/opt/homebrew/bin/cq")
	command, err := parseServiceCommand([]string{"install", "--owner=homebrew", "--service-executable=" + stable})
	if err != nil {
		t.Fatal(err)
	}
	if command.ServiceExecutable != stable {
		t.Fatalf("service executable = %q", command.ServiceExecutable)
	}
	if _, err := parseServiceCommand([]string{"install", "--owner=go", "--service-executable=" + stable}); err == nil {
		t.Fatal("Go owner accepted service executable override")
	}
}

func TestResolveServiceExecutablePreservesVerifiedStablePath(t *testing.T) {
	current, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	stable := filepath.Join(t.TempDir(), filepath.Base(current))
	if err := os.Symlink(current, stable); err != nil {
		t.Fatal(err)
	}
	got, err := resolveServiceExecutable(stable)
	if err != nil {
		t.Fatal(err)
	}
	if got != stable {
		t.Fatalf("resolved executable = %q, want %q", got, stable)
	}
	foreign := filepath.Join(t.TempDir(), "cq")
	if err := os.WriteFile(foreign, []byte("foreign"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveServiceExecutable(foreign); !errors.Is(err, installstate.ErrOwnershipConflict) {
		t.Fatalf("foreign executable error = %v", err)
	}
}

func TestServiceStatusMainSkipsCompatibilityWrites(t *testing.T) {
	if action := os.Getenv("CQ_TEST_SERVICE_EPOCH"); action != "" {
		ensureCompatibilityEpoch = func() error { return errors.New("would initialise compatibility") }
		serviceLifecycleFactory = func(string) (*serviceLifecycle, error) {
			lifecycle, _, _ := newServiceHarness(t)
			return lifecycle, nil
		}
		os.Args = append([]string{"cq", "service"}, strings.Fields(action)...)
		main()
		return
	}
	for _, action := range []string{"status", "status --json", "restart", "install", "uninstall"} {
		cmd := exec.Command(os.Args[0], "-test.run=^TestServiceStatusMainSkipsCompatibilityWrites$")
		cmd.Env = append(os.Environ(), "CQ_TEST_SERVICE_EPOCH="+action)
		out, err := cmd.CombinedOutput()
		if strings.HasPrefix(action, "status") {
			if err != nil || !bytes.Contains(out, []byte("test.proxy")) {
				t.Errorf("%s: %v: %s", action, err, out)
			}
		} else if err == nil || !bytes.Contains(out, []byte("would initialise compatibility")) {
			t.Errorf("%s did not enforce compatibility: %v: %s", action, err, out)
		}
	}
}

func TestRunServiceStatusWritesStableJSON(t *testing.T) {
	lifecycle, _, _ := newServiceHarness(t)
	if err := lifecycle.Install(context.Background(), installstate.OwnerGo); err != nil {
		t.Fatal(err)
	}
	output := &bytes.Buffer{}

	if err := runServiceWithLifecycle([]string{"status", "--json"}, lifecycle, output); err != nil {
		t.Fatalf("runServiceWithLifecycle() error = %v", err)
	}
	var got serviceStatus
	if err := json.Unmarshal(output.Bytes(), &got); err != nil {
		t.Fatalf("status JSON error = %v: %s", err, output.Bytes())
	}
	if got.SchemaVersion != serviceStatusSchemaVersion || got.Owner != installstate.OwnerGo || !got.Proxy.Healthy || !got.Refresh.Healthy {
		t.Fatalf("status = %#v", got)
	}
}

func TestRunServiceStatusWritesHumanSummary(t *testing.T) {
	lifecycle, _, _ := newServiceHarness(t)
	if err := lifecycle.Install(context.Background(), installstate.OwnerGo); err != nil {
		t.Fatal(err)
	}
	output := &bytes.Buffer{}

	if err := runServiceWithLifecycle([]string{"status"}, lifecycle, output); err != nil {
		t.Fatalf("runServiceWithLifecycle() error = %v", err)
	}
	want := "CQ services: healthy\nProxy: healthy (test.proxy)\nRefresh: healthy (test.refresh)\n"
	if output.String() != want {
		t.Fatalf("status output = %q, want %q", output.String(), want)
	}
}

func TestRunServiceRejectsInvalidArgumentsBeforeMutation(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{name: "missing action"},
		{name: "unknown action", args: []string{"start"}},
		{name: "unknown owner", args: []string{"install", "--owner=package"}},
		{name: "owner on status", args: []string{"status", "--owner=go"}},
		{name: "JSON on install", args: []string{"install", "--json"}},
		{name: "extra argument", args: []string{"restart", "extra"}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			lifecycle, platform, _ := newServiceHarness(t)
			if err := runServiceWithLifecycle(test.args, lifecycle, io.Discard); err == nil {
				t.Fatalf("runServiceWithLifecycle(%v) error = nil", test.args)
			}
			if len(platform.calls) != 0 {
				t.Fatalf("platform calls = %v", platform.calls)
			}
		})
	}
}

func TestRunServiceRestartAndUninstall(t *testing.T) {
	lifecycle, platform, store := newServiceHarness(t)
	if err := lifecycle.Install(context.Background(), installstate.OwnerWinGet); err != nil {
		t.Fatal(err)
	}
	platform.calls = nil

	if err := runServiceWithLifecycle([]string{"restart"}, lifecycle, io.Discard); err != nil {
		t.Fatalf("restart error = %v", err)
	}
	if err := runServiceWithLifecycle([]string{"uninstall", "--owner=winget"}, lifecycle, io.Discard); err != nil {
		t.Fatalf("uninstall error = %v", err)
	}
	if _, err := store.Load(); !errors.Is(err, installstate.ErrNotInstalled) {
		t.Fatalf("state after uninstall error = %v", err)
	}
}

func TestRunServiceMutationsShareInstallerLock(t *testing.T) {
	lifecycle, platform, _ := newServiceHarness(t)
	lock, err := lifecycle.MutationLocker.Acquire()
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()

	err = runServiceWithLifecycle([]string{"install", "--owner=go"}, lifecycle, io.Discard)
	if !errors.Is(err, installer.ErrInstallationInProgress) {
		t.Fatalf("contended install error = %v", err)
	}
	if len(platform.calls) != 0 {
		t.Fatalf("contended install mutated platform: %v", platform.calls)
	}

	if err := runServiceWithLifecycle([]string{"install", "--owner=go", "--installer-lock-held"}, lifecycle, io.Discard); err == nil {
		t.Fatal("public installer lock marker bypassed mutation lock")
	}
	if len(platform.calls) != 0 {
		t.Fatalf("unverified installer lock marker mutated platform: %v", platform.calls)
	}
}

type serviceCommandErrorLocker struct {
	err      error
	attempts int
}

func (locker *serviceCommandErrorLocker) Acquire() (installer.InstallLock, error) {
	locker.attempts++
	return nil, locker.err
}

func TestPackageInstallerLockWaitIsBoundedAndSelective(t *testing.T) {
	for _, scenario := range []string{"persistent contention", "Windows upgrade contention", "permission error", "other owner", "no retained runtimes", "other action"} {
		t.Run(scenario, func(t *testing.T) {
			lifecycle, platform, _ := newServiceHarness(t)
			locker := &serviceCommandErrorLocker{err: installer.ErrInstallationInProgress}
			lifecycle.MutationLocker = locker
			lifecycle.RuntimeArtifacts = serviceUpgradeArtifacts{}
			args := []string{"install", "--owner=homebrew"}
			budget := 30 * time.Second
			switch scenario {
			case "Windows upgrade contention":
				args = []string{"uninstall", "--owner=winget"}
				budget = 40 * time.Second
			case "permission error":
				locker.err = os.ErrPermission
			case "other owner":
				args = []string{"install", "--owner=go"}
			case "no retained runtimes":
				lifecycle.RuntimeArtifacts = nil
			case "other action":
				args = []string{"uninstall", "--owner=homebrew"}
			}
			waits := 0
			lifecycle.Wait = func(ctx context.Context, interval time.Duration) error {
				waits++
				deadline, bounded := ctx.Deadline()
				if !bounded || time.Until(deadline) > budget || time.Until(deadline) < budget-time.Second || interval != 100*time.Millisecond {
					t.Fatalf("unexpected lock wait bound: deadline=%v interval=%s", deadline, interval)
				}
				return context.DeadlineExceeded
			}
			err := runServiceWithLifecycle(args, lifecycle, io.Discard)
			wantWaits := 0
			if scenario == "persistent contention" || scenario == "Windows upgrade contention" {
				wantWaits = 1
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("persistent contention lacked deadline: %v", err)
				}
			}
			if !errors.Is(err, locker.err) || waits != wantWaits || locker.attempts != 1 || len(platform.calls) != 0 {
				t.Fatalf("lock failure changed semantics: waits=%d attempts=%d calls=%v err=%v", waits, locker.attempts, platform.calls, err)
			}
		})
	}
}

func TestRunServiceAcceptsInheritedInstallerLock(t *testing.T) {
	lifecycle, platform, store := newServiceHarness(t)
	lock, err := lifecycle.MutationLocker.Acquire()
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	inherited, err := installer.InheritedInstallLockFile(installer.ContextWithInstallLock(context.Background(), lock))
	if err != nil {
		t.Fatal(err)
	}
	defer inherited.Close()

	if err := runServiceWithLifecycleInput(
		[]string{"install", "--owner=go", "--installer-lock-held"},
		lifecycle,
		io.Discard,
		inherited,
	); err != nil {
		t.Fatalf("installer child install error = %v", err)
	}
	record, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if record.Owner != installstate.OwnerGo {
		t.Fatalf("owner = %q, want go", record.Owner)
	}
	snapshotPath := filepath.Join(store.Roots.State, "services-command-snapshot.json")
	platform.proxyDefinition = "custom-proxy"
	platform.proxyRunning = false
	if err := runServiceWithLifecycleInput(
		[]string{"snapshot", "--owner=go", "--snapshot-file=" + snapshotPath, "--installer-lock-held"},
		lifecycle,
		io.Discard,
		inherited,
	); err != nil {
		t.Fatalf("installer child snapshot error = %v", err)
	}
	platform.proxyDefinition = "candidate-proxy"
	platform.proxyRunning = true
	if err := runServiceWithLifecycleInput(
		[]string{"restore", "--owner=go", "--snapshot-file=" + snapshotPath, "--installer-lock-held"},
		lifecycle,
		io.Discard,
		inherited,
	); err != nil {
		t.Fatalf("installer child restore error = %v", err)
	}
	if platform.proxyDefinition != "custom-proxy" || platform.proxyRunning {
		t.Fatalf("restored service state = %q running %t", platform.proxyDefinition, platform.proxyRunning)
	}
}

func TestServiceHelpIsPureAndHidesOwnerFlag(t *testing.T) {
	for _, args := range [][]string{
		{"service", "--help"},
		{"service", "install", "--help"},
		{"service", "restart", "--help"},
		{"service", "status", "--help"},
		{"service", "uninstall", "--help"},
	} {
		output := &bytes.Buffer{}
		handled, exitCode, err := runPureGlobalInspection(args, output, io.Discard)
		if !handled || exitCode != 0 || err != nil {
			t.Fatalf("runPureGlobalInspection(%v) = %t, %d, %v", args, handled, exitCode, err)
		}
		if strings.Contains(output.String(), "--owner") {
			t.Fatalf("service help exposed package owner flag:\n%s", output.String())
		}
	}
}

func TestOrdinaryCheckDoesNotInstallRefreshAgent(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("LaunchAgent mutation exists only on macOS")
	}
	root := t.TempDir()
	binary := filepath.Join(root, "cq")
	build := exec.Command("go", "build", "-o", binary, ".")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, output)
	}
	home := filepath.Join(root, "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	command := exec.Command(binary, "--json", "check", "gemini")
	command.Env = append(os.Environ(),
		"HOME="+home,
		"XDG_CONFIG_HOME="+filepath.Join(root, "config"),
		"XDG_CACHE_HOME="+filepath.Join(root, "cache"),
	)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("cq check gemini: %v\n%s", err, output)
	}
	agent := filepath.Join(home, "Library", "LaunchAgents", "dev.jacobcx.cq.refresh.plist")
	if _, err := os.Stat(agent); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ordinary check created refresh agent %s: %v", agent, err)
	}
}

func TestHomebrewSnapshotRestoreAcceptsStableExecutable(t *testing.T) {
	snapshot := testutil.Abs("/tmp/private/snapshot.json")
	stable := testutil.Abs("/opt/homebrew/bin/cq")
	for _, action := range []string{"snapshot", "restore"} {
		command, err := parseServiceCommand([]string{action, "--owner=homebrew", "--installer-lock-held", "--snapshot-file=" + snapshot, "--service-executable=" + stable})
		if err != nil || command.ServiceExecutable != stable {
			t.Fatalf("%s lost stable Homebrew identity: %+v %v", action, command, err)
		}
		if _, err := parseServiceCommand([]string{action, "--owner=go", "--installer-lock-held", "--snapshot-file=" + snapshot, "--service-executable=" + stable}); err == nil {
			t.Fatalf("%s accepted foreign package owner", action)
		}
	}
}
