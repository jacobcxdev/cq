package dots

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

func TestLauncherRecoveryDoesNotRelaunchOrGuessUnknownAppState(t *testing.T) {
	queryError := errors.New("process query failed")
	openError := errors.New("open failed")
	for _, test := range []struct {
		name                  string
		running               bool
		queryError, openError error
		calls                 int
		want                  error
	}{
		{"running", true, nil, nil, 0, nil},
		{"unknown", false, queryError, nil, 0, queryError},
		{"missing", false, nil, nil, 1, nil},
		{"open-failed", false, nil, openError, 1, openError},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			notices := 0
			err := recoverApp(test.running, test.queryError, func() error { calls++; return test.openError }, func() { notices++ })
			if err != test.want || calls != test.calls {
				t.Fatalf("recovery err=%v calls=%d", err, calls)
			}
			if notices != 1 {
				t.Fatalf("fallback was silent: notices=%d", notices)
			}
		})
	}
}

func TestLauncherFallbackWarningRunsAfterRecovery(t *testing.T) {
	var calls []string
	err := recoverApp(false, nil, func() error {
		calls = append(calls, "open")
		return nil
	}, func() { calls = append(calls, "warn") })
	if err != nil || strings.Join(calls, ",") != "open,warn" {
		t.Fatalf("fallback order %v: %v", calls, err)
	}
}

func TestSpotlightLauncherUsesGoHelperAndModernIconAssets(t *testing.T) {
	options, _ := installationFixture(t)
	home := filepath.Dir(options.Root)
	options.Root = filepath.Join(home, "CQ with 'quoted' $(literal) paths")
	if err := os.WriteFile(options.Executable, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(options.App, "Contents", "Info.plist"), launcherPlist(map[string]string{"CFBundleIconFile": "original.icns", "CFBundleIconName": "Icon"}), 0o600); err != nil {
		t.Fatal(err)
	}
	asset := []byte("synthetic light and dark compiled icon assets")
	if err := os.WriteFile(filepath.Join(options.App, "Contents", "Resources", "Assets.car"), asset, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := installLauncherAt(home, options.Root, options.App, options.Executable); err != nil {
		t.Fatal(err)
	}
	contents := filepath.Join(home, "Applications", "ChatGPT via CQ.app", "Contents")
	info, err := readAppPlist(filepath.Join(contents, "Info.plist"))
	if err != nil {
		t.Fatal(err)
	}
	if info["CFBundleIdentifier"] != LauncherIdentifier || info["CQDotsRoot"] != options.Root || info["CFBundleIconName"] != "Icon" {
		t.Fatalf("launcher plist %#v", info)
	}
	data, err := os.ReadFile(filepath.Join(contents, "Info.plist"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(data, []byte("<key>LSUIElement</key><true/>")) {
		t.Fatal("launcher has a visible Dock identity")
	}
	got, err := os.ReadFile(filepath.Join(contents, "Resources", "Assets.car"))
	if err != nil || !bytes.Equal(got, asset) {
		t.Fatal("modern icon assets not retained")
	}
	command := exec.Command(filepath.Join(contents, "MacOS", "launch"))
	command.Env = []string{"PATH=/usr/bin:/bin", "PYTHONHOME=/invalid"}
	output, err := command.Output()
	if err != nil {
		t.Fatal(err)
	}
	want := "__dots\ndesktop-launch\n" + options.Root + "\n"
	if string(output) != want {
		t.Fatalf("helper argv %q want %q", output, want)
	}
	if err := installLauncherAt(home, options.Root, options.App, options.Executable); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, "Library", "Preferences", "com.apple.dock.plist")); !os.IsNotExist(err) {
		t.Fatal("installer touched Dock preferences")
	}
	if runtime.GOOS == "darwin" && os.Getenv("CQ_TEST_GUI_LAUNCHD") == "1" {
		// Give the disposable bundle its own LaunchServices identity so the
		// user's installed shortcut stays registered to the original app.
		plist := filepath.Join(contents, "Info.plist")
		fixtureID := "dev.jacobcx.cq.launcher-test." + strconv.Itoa(os.Getpid())
		if err := os.WriteFile(plist, bytes.Replace(data, []byte(LauncherIdentifier), []byte(fixtureID), 1), 0o600); err != nil {
			t.Fatal(err)
		}
		receipt := filepath.Join(home, "launcher-arguments.txt")
		open := exec.CommandContext(t.Context(), "/usr/bin/open", "-g", "-n", "-W", "--stdout", receipt, filepath.Dir(contents))
		if output, err := open.CombinedOutput(); err != nil {
			t.Fatalf("open through LaunchServices: %v: %s", err, output)
		}
		got, err := os.ReadFile(receipt)
		if err != nil || string(got) != want {
			t.Fatalf("LaunchServices helper argv %q, %v; want %q", got, err, want)
		}
	}
}

func TestLauncherRejectsUnrelatedBundleAndSymlinkDestinations(t *testing.T) {
	options, _ := installationFixture(t)
	home := filepath.Dir(options.Root)
	if err := installLauncherAt(home, options.Root, options.App, options.Executable); err != nil {
		t.Fatal(err)
	}
	contents := filepath.Join(home, "Applications", "ChatGPT via CQ.app", "Contents")
	path := filepath.Join(contents, "Info.plist")
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, values := range []map[string]string{{"CFBundleIdentifier": "another.app", "CQDotsRoot": options.Root}, {"CFBundleIdentifier": LauncherIdentifier, "CQDotsRoot": "/another/root"}} {
		if err := os.WriteFile(path, launcherPlist(values), 0o600); err != nil {
			t.Fatal(err)
		}
		before, _ := os.ReadFile(path)
		if err := installLauncherAt(home, options.Root, options.App, options.Executable); err == nil || !strings.Contains(err.Error(), "another app") {
			t.Fatalf("unrelated launcher accepted: %v", err)
		}
		after, _ := os.ReadFile(path)
		if !bytes.Equal(before, after) {
			t.Fatal("unrelated launcher overwritten")
		}
	}
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}
	executable := filepath.Join(contents, "MacOS", "launch")
	if err := os.Remove(executable); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(home, "victim")
	if err := os.WriteFile(victim, []byte("unchanged"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, executable); err != nil {
		t.Fatal(err)
	}
	if err := installLauncherAt(home, options.Root, options.App, options.Executable); err == nil {
		t.Fatal("symlink destination accepted")
	}
	data, _ := os.ReadFile(victim)
	if string(data) != "unchanged" {
		t.Fatal("symlink target changed")
	}
}

func TestLauncherRejectsAliasDirectoryUnsafeIconAndSharedFiles(t *testing.T) {
	for _, variant := range []string{"alias", "icon", "shared"} {
		t.Run(variant, func(t *testing.T) {
			options, _ := installationFixture(t)
			home := filepath.Dir(options.Root)
			switch variant {
			case "alias":
				if err := os.Symlink(t.TempDir(), filepath.Join(home, "Applications")); err != nil {
					t.Fatal(err)
				}
			case "icon":
				if err := os.WriteFile(filepath.Join(options.App, "Contents", "Info.plist"), launcherPlist(map[string]string{"CFBundleIconFile": "../victim"}), 0o600); err != nil {
					t.Fatal(err)
				}
			case "shared":
				if err := installLauncherAt(home, options.Root, options.App, options.Executable); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(filepath.Join(home, "Applications", "ChatGPT via CQ.app", "Contents", "MacOS", "launch"), 0o777); err != nil {
					t.Fatal(err)
				}
			}
			if err := installLauncherAt(home, options.Root, options.App, options.Executable); err == nil {
				t.Fatal("unsafe launcher accepted")
			}
		})
	}
}

func TestReadAppPlistKeepsTopLevelScalarsAndEscaping(t *testing.T) {
	path := filepath.Join(t.TempDir(), "Info.plist")
	data := []byte(`<?xml version="1.0"?><plist version="1.0"><dict><key>Nested</key><dict><key>CFBundleVersion</key><string>wrong</string></dict><key>CFBundleVersion</key><integer>42</integer><key>Name</key><string>Tom &amp; Jerry</string></dict></plist>`)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	values, err := readAppPlist(path)
	if err != nil {
		t.Fatal(err)
	}
	if values["CFBundleVersion"] != "42" || values["Name"] != "Tom & Jerry" {
		t.Fatalf("plist values %#v", values)
	}
	if err := os.WriteFile(path, launcherPlist(values), 0o600); err != nil {
		t.Fatal(err)
	}
	values, err = readAppPlist(path)
	if err != nil || values["Name"] != "Tom & Jerry" {
		t.Fatalf("plist round trip %#v %v", values, err)
	}
}

func TestLauncherRegenerationKeepsComputerHistoryCompatibility(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("requires PlistBuddy and codesign")
	}
	options, _ := installationFixture(t)
	home := filepath.Dir(options.Root)
	helper := filepath.Join(home, ".local/share/cq/history-compat-39845/Codex Computer Use.app")
	if err := os.MkdirAll(filepath.Join(helper, "Contents"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeVersion := func(app, version string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(app, "Contents/Info.plist"), launcherPlist(map[string]string{"CFBundleVersion": version, "CFBundleIconFile": "original.icns"}), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeVersion(options.App, "39845")
	writeVersion(helper, "1002225")
	if err := os.WriteFile(options.Executable, []byte("#!/bin/sh\nprintf '%s' \"$CODEX_ELECTRON_COMPUTER_USE_APP_PATH\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := installLauncherAt(home, options.Root, options.App, options.Executable); err != nil {
			t.Fatal(err)
		}
	}
	script, err := os.ReadFile(filepath.Join(home, "Applications/ChatGPT via CQ.app/Contents/MacOS/launch"))
	if err != nil {
		t.Fatal(err)
	}
	check := func(script string, want string) {
		t.Helper()
		cmd := exec.Command("/bin/sh", "-c", script)
		cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin"}
		out, err := cmd.Output()
		if err != nil || string(out) != want {
			t.Fatalf("helper %q, want %q, error %v", out, want, err)
		}
	}
	check(string(script), "") // Unsigned fixture.
	trusted := strings.ReplaceAll(string(script), "/usr/bin/codesign", "/usr/bin/true")
	check(trusted, helper)
	writeVersion(helper, "1002408")
	check(trusted, "")
	writeVersion(helper, "1002225")
	writeVersion(options.App, "39846")
	check(trusted, "")
}
