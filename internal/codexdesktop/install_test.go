package codexdesktop

import (
	"github.com/jacobcxdev/cq/internal/dots"
	"github.com/jacobcxdev/cq/internal/testutil"

	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func fixtureOptions(t *testing.T) InstallOptions {
	t.Helper()
	base := testutil.PrivateRoot(t)
	t.Setenv("HOME", base)
	t.Setenv("USERPROFILE", base)
	options := InstallOptions{Root: filepath.Join(base, "dots"), App: filepath.Join(base, "Original.app"), SystemAuth: filepath.Join(base, "credentials", "auth.json"), CQAccounts: filepath.Join(base, "accounts"), Mode: "native", Executable: filepath.Join(base, "cq")}
	if err := os.MkdirAll(filepath.Dir(options.SystemAuth), 0o700); err != nil {
		t.Fatal(err)
	}
	claims, _ := json.Marshal(map[string]any{"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": "fixture-owner"}})
	document, _ := json.Marshal(map[string]any{"tokens": map[string]string{"account_id": "fixture-owner", "id_token": "header." + base64.RawURLEncoding.EncodeToString(claims) + ".signature"}})
	if err := os.WriteFile(options.SystemAuth, document, 0o600); err != nil {
		t.Fatal(err)
	}
	testutil.SetMode(t, options.SystemAuth, 0o600)
	if err := os.WriteFile(options.Executable, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return options
}

func bundleFixture(t *testing.T) (InstallOptions, Settings) {
	t.Helper()
	options := fixtureOptions(t)
	testutil.SetMode(t, options.Executable, 0o700)
	resources := filepath.Join(options.App, "Contents", "Resources")
	if err := os.MkdirAll(resources, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(resources, "original.icns"), []byte("synthetic-icon"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(options.App, "Contents", "Info.plist"), launcherPlist(map[string]string{"CFBundleShortVersionString": "fixture", "CFBundleVersion": "42", "CFBundleIconFile": "original.icns"}), 0o600); err != nil {
		t.Fatal(err)
	}
	asar := []byte("original signed application fixture")
	digest := sha256.Sum256(asar)
	if err := os.WriteFile(filepath.Join(resources, "app.asar"), asar, 0o600); err != nil {
		t.Fatal(err)
	}
	return options, Settings{AppPath: options.App, AppVersion: "fixture", AppBuild: "42", ASARSHA256: hex.EncodeToString(digest[:]), ModuleAsset: QualifiedModuleAsset}
}

func TestProvisionFreshNativeUsesGoCertificatesOnly(t *testing.T) {
	root := testutil.PrivateRoot(t)
	runtimeRoot, err := Provision(root, "native")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"venv", "user-data", "codex-home", "null-executor"} {
		if _, err := os.Stat(filepath.Join(runtimeRoot, name)); !os.IsNotExist(err) {
			t.Fatalf("unexpected secondary profile/dependency %s: %v", name, err)
		}
	}
	data, err := os.ReadFile(filepath.Join(runtimeRoot, "leaf-cert.pem"))
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(data)
	if block == nil {
		t.Fatal("missing certificate")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if cert.IsCA || !cert.BasicConstraintsValid {
		t.Fatal("certificate must be server leaf")
	}
	for _, host := range []string{"localhost", "127.0.0.1", "realtime.chatgpt.com", "ws.chatgpt.com"} {
		if err := cert.VerifyHostname(host); err != nil {
			t.Fatal(err)
		}
	}
	key, err := os.ReadFile(filepath.Join(runtimeRoot, "leaf-key.pem"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tls.X509KeyPair(data, key); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"leaf-key.pem", "leaf-cert.pem", "probe-cert.pem", "realtime-cert.pem", "port"} {
		if err := privateFixtureFile(t, filepath.Join(runtimeRoot, name)); err != nil {
			t.Fatalf("private file %s: %v", name, err)
		}
	}
	if got, _ := os.ReadFile(filepath.Join(runtimeRoot, "port")); string(got) != "8000" {
		t.Fatalf("port %q", got)
	}
}

func TestProvisionPreservesCompleteLegacyStateAndRejectsPartialSet(t *testing.T) {
	root := testutil.PrivateRoot(t)
	runtimeRoot := filepath.Join(root, "runtime")
	if err := PrivateDirectory(runtimeRoot); err != nil {
		t.Fatal(err)
	}
	before := map[string][]byte{}
	for _, name := range []string{"leaf-key.pem", "leaf-cert.pem", "probe-cert.pem", "realtime-cert.pem", "port", "venv-marker", "settings.py"} {
		data := []byte("retained " + name)
		before[name] = data
		if err := launchWrite(filepath.Join(runtimeRoot, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Provision(root, "native"); err != nil {
		t.Fatal(err)
	}
	for name, data := range before {
		got, err := os.ReadFile(filepath.Join(runtimeRoot, name))
		if err != nil || !bytes.Equal(got, data) {
			t.Fatalf("legacy state changed: %s", name)
		}
	}
	if err := os.Remove(filepath.Join(runtimeRoot, "leaf-cert.pem")); err != nil {
		t.Fatal(err)
	}
	if _, err := Provision(root, "native"); err == nil || !strings.Contains(err.Error(), "incomplete") {
		t.Fatalf("partial certificates accepted: %v", err)
	}
}

func TestProvisionRejectsSymlinkAndSharedCertificates(t *testing.T) {
	for _, variant := range []string{"directory", "certificate", "port"} {
		t.Run(variant, func(t *testing.T) {
			root := testutil.PrivateRoot(t)
			runtimeRoot := filepath.Join(root, "runtime")
			if variant == "directory" {
				if err := os.Symlink(testutil.PrivateRoot(t), runtimeRoot); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := PrivateDirectory(runtimeRoot); err != nil {
					t.Fatal(err)
				}
				for _, name := range []string{"leaf-key.pem", "leaf-cert.pem", "probe-cert.pem", "realtime-cert.pem"} {
					if err := launchWrite(filepath.Join(runtimeRoot, name), []byte("retained"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				if variant == "certificate" {
					testutil.SetMode(t, filepath.Join(runtimeRoot, "leaf-key.pem"), 0o644)
				} else {
					if err := os.Symlink(filepath.Join(runtimeRoot, "leaf-cert.pem"), filepath.Join(runtimeRoot, "port")); err != nil {
						t.Fatal(err)
					}
				}
			}
			if _, err := Provision(root, "native"); err == nil {
				t.Fatal("unsafe state accepted")
			}
		})
	}
}

func TestProvisionMigratesLegacyProxyPorts(t *testing.T) {
	root := testutil.PrivateRoot(t)
	runtimeRoot, err := Provision(root, "native")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"realtime-port", "celsius-port"} {
		path := filepath.Join(runtimeRoot, name)
		if err := os.WriteFile(path, []byte("53753\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		testutil.SetMode(t, path, 0o644)
		if runtime.GOOS == "windows" {
			// Windows has no POSIX legacy mode migration. Existing Windows ports must already be private.
			if err := migrateLegacyProxyPort(path); err == nil {
				t.Fatal("shared Windows port accepted")
			}
			testutil.SetMode(t, path, 0o600)
		}
	}
	if _, err := Provision(root, "native"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"realtime-port", "celsius-port"} {
		path := filepath.Join(runtimeRoot, name)
		port, err := realtimePort(path, runtimeRoot, false)
		if err != nil || port != 53753 {
			t.Fatalf("legacy %s unavailable after upgrade: %d, %v", name, port, err)
		}
		data, err := os.ReadFile(path)
		if err != nil || string(data) != "53753\n" {
			t.Fatalf("legacy port changed: %q, %v", data, err)
		}
	}
}

func TestProvisionRejectsUnsafeLegacyProxyPorts(t *testing.T) {
	for _, variant := range []string{"symlink", "shared-write", "invalid", "oversized", "directory"} {
		t.Run(variant, func(t *testing.T) {
			root := testutil.PrivateRoot(t)
			runtimeRoot, err := Provision(root, "native")
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(runtimeRoot, "realtime-port")
			switch variant {
			case "symlink":
				err = os.Symlink(filepath.Join(runtimeRoot, "port"), path)
			case "directory":
				err = os.Mkdir(path, 0o700)
			default:
				data, mode := "53753", os.FileMode(0o644)
				if variant == "shared-write" {
					mode = 0o664
				} else if variant == "invalid" {
					data = "65536"
				} else if variant == "oversized" {
					data = strings.Repeat("1", 9)
				}
				err = os.WriteFile(path, []byte(data), mode)
				if err == nil {
					testutil.SetMode(t, path, mode)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := Provision(root, "native"); err == nil {
				t.Fatal("unsafe legacy proxy port accepted")
			}
		})
	}
}

func TestFreshInstallAndLegacyReinstallPreserveIdentityAndAwareness(t *testing.T) {
	options, pin := installationFixture(t)
	if err := AppCheck(&pin); err != nil {
		t.Fatal(err)
	}
	result, err := installPrepared(context.Background(), options, pin)
	if err != nil {
		t.Fatal(err)
	}
	if result["installed"] != true || result["system_app_modified"] != false {
		t.Fatalf("result %#v", result)
	}
	settingsPath := filepath.Join(options.Root, "settings.json")
	settings, err := LoadSettings(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	settings.AccountSource = filepath.Join(filepath.Dir(options.Root), "declared-accounts")
	handle := dots.StableHandle(settings.SystemAccountID, "fixture-profile")
	settings.Dots[handle] = Dot{OwnerAlias: settings.SystemAlias, OwnerAccountID: settings.SystemAccountID, ProfileID: "fixture-profile", RootThreadID: "fixture-root", DisplayName: "Same name"}
	if err := installSave(settingsPath, settings); err != nil {
		t.Fatal(err)
	}
	legacy := map[string][]byte{}
	for _, name := range []string{"runtime/leaf-key.pem", "runtime/leaf-cert.pem", "runtime/probe-cert.pem", "runtime/realtime-cert.pem"} {
		data, err := os.ReadFile(filepath.Join(options.Root, name))
		if err != nil {
			t.Fatal(err)
		}
		legacy[name] = data
	}
	for _, name := range []string{"runtime/awareness/setup.json", "runtime/board.json", "payload/cli.py", "candidate/manifest.json"} {
		path := filepath.Join(options.Root, name)
		if err := PrivateDirectory(filepath.Dir(path)); err != nil {
			t.Fatal(err)
		}
		data := []byte("legacy " + name)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		legacy[name] = data
	}
	if _, err := installPrepared(context.Background(), options, pin); err != nil {
		t.Fatal(err)
	}
	updated, err := LoadSettings(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	if updated.AccountSource != settings.AccountSource || updated.Dots[handle] != settings.Dots[handle] {
		t.Fatal("declared source or stable profile changed")
	}
	for name, data := range legacy {
		got, err := os.ReadFile(filepath.Join(options.Root, name))
		if err != nil || !bytes.Equal(got, data) {
			t.Fatalf("legacy state changed: %s", name)
		}
	}
	if err := AppCheck(&pin); err != nil {
		t.Fatal("original app changed", err)
	}
	data, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte("signature")) {
		t.Fatal("credentials persisted")
	}
}

func TestInstallationRejectsProtectedRootsAndAccountReplacementBeforeWrites(t *testing.T) {
	options, pin := installationFixture(t)
	base := filepath.Dir(options.Root)
	for _, root := range []string{filepath.Dir(options.SystemAuth), filepath.Join(filepath.Dir(options.SystemAuth), "nested"), filepath.Dir(options.Root)} {
		options.Root = root
		if _, err := ValidateInstallLocation(options); err == nil {
			t.Fatalf("protected root accepted: %s", root)
		}
	}
	options.Root = filepath.Join(base, "install")
	if _, err := installPrepared(context.Background(), options, pin); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(options.Root, "settings.json")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]any
	if err := json.Unmarshal(before, &document); err != nil {
		t.Fatal(err)
	}
	document["system_account_id"] = "another"
	document["system_alias"] = dots.AccountAlias("another")
	if err := installSave(path, document); err != nil {
		t.Fatal(err)
	}
	before, _ = os.ReadFile(path)
	if _, err := installPrepared(context.Background(), options, pin); err == nil {
		t.Fatal("system account replacement accepted")
	}
	after, _ := os.ReadFile(path)
	if !bytes.Equal(before, after) {
		t.Fatal("failed reinstall changed settings")
	}
}

func TestAppCheckAcceptedMetadataChangesAndRejectedRendererChanges(t *testing.T) {
	options, pin := bundleFixture(t)
	pin.AppBuild = "another"
	pin.AppVersion = "future-version"
	if err := checkBundledApp(&pin); err != nil {
		t.Fatalf("unchanged renderer rejected after metadata update: %v", err)
	}
	if err := os.WriteFile(filepath.Join(options.App, "Contents", "Resources", "app.asar"), []byte("changed"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := checkBundledApp(&pin); err == nil || !strings.Contains(err.Error(), "renderer") {
		t.Fatalf("renderer accepted: %v", err)
	}
}

func TestOperationLockExclusionWaitAndCancellation(t *testing.T) {
	root := testutil.PrivateRoot(t)
	testutil.SetPrivateDir(t, root)
	first, err := OperationLock(context.Background(), root, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := OperationLock(context.Background(), root, 0); err == nil || !strings.Contains(err.Error(), "progress") {
		t.Fatalf("concurrent operation accepted: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := OperationLock(ctx, root, time.Second); err != context.DeadlineExceeded {
		t.Fatalf("cancelled lock: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	next, err := OperationLock(context.Background(), root, 0)
	if err != nil {
		t.Fatal(err)
	}
	next.Close()
}
