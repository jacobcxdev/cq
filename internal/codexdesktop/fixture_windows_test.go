package codexdesktop

import (
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
	"unicode/utf16"

	"github.com/jacobcxdev/cq/internal/testutil"

	"golang.org/x/sys/windows"
)

// Keep the inherited DACL for comparison with the atomic replacement.
func setAppcastFixtureOwner(t *testing.T, path string) {
	t.Helper()
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION, user.User.Sid, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
}

// Write the real shortcut into a disposable Programs directory. Inspect
// the stored argument string without launching the installed application.
func fixtureInstallLauncher(t *testing.T, options *InstallOptions) func(string) {
	t.Helper()
	programs := testutil.PrivateRoot(t)
	shortcut := filepath.Join(programs, windowsDotsShortcutName)
	// WScript expands a short TEMP prefix (e.g. RUNNER~1) when reading
	// the saved target. Use the same canonical base as the install root.
	base, err := CanonicalPath(filepath.Dir(options.Root))
	if err != nil {
		t.Fatal(err)
	}
	options.Executable = filepath.Join(base, "cq.exe")
	if err := os.WriteFile(options.Executable, []byte("test helper"), 0o600); err != nil {
		t.Fatal(err)
	}
	testutil.SetMode(t, options.Executable, 0o600)
	assets := filepath.Join(options.App, "assets")
	if err := os.Mkdir(assets, 0o700); err != nil {
		t.Fatal(err)
	}
	writeLauncherIconPNG(t, filepath.Join(assets, "Square44x44Logo.png"), 44)
	options.launcher = func(root, app, executable string) (string, error) {
		return installWindowsDotsLauncherAt(shortcut, root, app, executable)
	}
	return func(root string) {
		t.Helper()
		data, err := os.ReadFile(shortcut)
		if err != nil {
			t.Fatal(err)
		}
		want, err := binary.Append(nil, binary.LittleEndian, utf16.Encode([]rune("codex dots launch --root \""+root+"\"")))
		if err != nil || !bytes.Contains(data, want) {
			t.Fatalf("shortcut lost literal launch arguments: %v", err)
		}
	}
}

func fixturePermissions(t *testing.T, path string) string {
	t.Helper()
	descriptor, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	return descriptor.String()
}
func installationFixture(t *testing.T) (InstallOptions, Settings) {
	t.Helper()
	options := fixtureOptions(t)
	options.App = windowsAppFixture(t)
	options.launcher = func(root, app, executable string) (string, error) {
		return filepath.Join(root, windowsDotsShortcutName), nil
	}
	pin, _, err := QualifyWindowsApp(options.App)
	if err != nil {
		t.Fatal(err)
	}
	return options, pin
}

func configureFixtureController(c *Controller, app string) {
	c.currentAppPin = func() (Settings, error) { pin, _, err := QualifyWindowsApp(app); return pin, err }
	c.appRunning = func(context.Context, *Settings) (bool, error) { return false, nil }
}

func fixtureRenderer(app string) string { return filepath.Join(app, "app", "resources", "app.asar") }
