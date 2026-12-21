//go:build windows

package codexdesktop

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/dots"
	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/userdirs"
	"golang.org/x/sys/windows"
)

func TestWindowsPrivateDotsStateCreateAndRepeat(t *testing.T) {
	anchor := windowsDotsTestRoot(t)
	root := filepath.Join(anchor, "dots")
	if err := PrivateDirectory(root); err != nil {
		t.Fatalf("create private root: %v", err)
	}
	path := filepath.Join(root, "state.json")
	for _, value := range []string{"first", "repeat"} {
		if err := SaveJSON(path, map[string]string{"value": value}); err != nil {
			t.Fatalf("save private state: %v", err)
		}
		if data, err := ReadOwned(path, root); err != nil || len(data) == 0 {
			t.Fatalf("read private state: %v", err)
		}
	}
	fsys, err := fsutil.NewPrivateDestinationFileSystem(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := fsutil.ValidateSecureDirectory(fsys, root); err != nil {
		t.Fatalf("private root ACL: %v", err)
	}
	if err := fsutil.ValidateSecureRegularFile(fsys, path); err != nil {
		t.Fatalf("private state ACL: %v", err)
	}
}

func TestWindowsDotsCatalogueReadsPrivateAccountsInReadableDirectory(t *testing.T) {
	anchor := windowsDotsTestRoot(t)
	accounts := filepath.Join(anchor, "accounts")
	if err := PrivateDirectory(accounts); err != nil {
		t.Fatal(err)
	}
	windowsDotsTestReadableDirectory(t, accounts)
	auth := filepath.Join(anchor, "auth.json")
	for path, owner := range map[string]string{
		auth: "system", filepath.Join(accounts, "private.auth.json"): "secondary",
		filepath.Join(accounts, "shared.auth.json"): "shared",
	} {
		document, err := json.Marshal(catalogueTestDocument(owner, time.Now().Add(time.Hour).Unix()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, document, 0o600); err != nil {
			t.Fatal(err)
		}
		if owner != "shared" {
			windowsDotsTestACL(t, path, false)
		}
	}
	client := &CatalogueClient{Settings: &Settings{SystemAuth: auth, SystemAccountID: "system", SystemAlias: dots.AccountAlias("system"), CQAccounts: accounts}}
	inventory, err := client.Inventory()
	if err != nil || len(inventory.Accounts) != 2 || inventory.Accounts[1].AccountID != "secondary" || len(inventory.Failures) != 1 {
		t.Fatalf("catalogue has %d accounts and %d rejected entries: %v", len(inventory.Accounts), len(inventory.Failures), err)
	}
	windowsDotsTestACL(t, accounts, true)
	inventory, err = client.Inventory()
	if err != nil || len(inventory.Accounts) != 1 || len(inventory.Failures) != 1 {
		t.Fatalf("writable directory yielded %d accounts and %d failures: %v", len(inventory.Accounts), len(inventory.Failures), err)
	}
}

func TestWindowsDotsSystemAuthAcceptsOnlyCodexSandboxReader(t *testing.T) {
	computer, err := windows.ComputerName()
	if err != nil {
		t.Fatal(err)
	}
	sandbox, domain, kind, err := windows.LookupSID("", computer+`\CodexSandboxUsers`)
	if err != nil || !strings.EqualFold(domain, computer) || kind != windows.SidTypeAlias {
		t.Skipf("local Codex sandbox group unavailable: %v", err)
	}
	home := windowsDotsTestRoot(t)
	t.Setenv("USERPROFILE", home)
	codex := filepath.Join(home, ".codex")
	if err := os.Mkdir(codex, 0o700); err != nil {
		t.Fatal(err)
	}
	privateWindowsDotsTestAnchor(t, codex)
	path := filepath.Join(codex, "auth.json")
	document, err := json.Marshal(catalogueTestDocument("fixture", time.Now().Add(time.Hour).Unix()))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, document, 0o600); err != nil {
		t.Fatal(err)
	}
	setWindowsDotsCredentialReader(t, path, sandbox)
	if _, err := ReadOwned(path, ""); err == nil {
		t.Fatal("generic credential reader accepted Codex sandbox ACE")
	}
	if _, err := readSystemAuth(path); err != nil {
		t.Fatalf("default Codex system auth reader: %v", err)
	}
	accounts := filepath.Join(codex, "accounts")
	if err := PrivateDirectory(accounts); err != nil {
		t.Fatal(err)
	}
	settings := &Settings{SystemAuth: path, SystemAlias: dots.AccountAlias("fixture"), SystemAccountID: "fixture", CQAccounts: accounts, Dots: map[string]Dot{}}
	catalogue := &CatalogueClient{Settings: settings}
	if inventory, err := catalogue.Inventory(); err != nil || len(inventory.Accounts) != 1 {
		t.Fatalf("system catalogue: %d accounts, %v", len(inventory.Accounts), err)
	}
	if _, err := NewNativeGate(settings, catalogue).load(); err != nil {
		t.Fatalf("native system gate: %v", err)
	}
	anchor := windowsDotsTestRoot(t)
	executable := filepath.Join(anchor, "cq.exe")
	if err := os.WriteFile(executable, []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	windowsDotsTestACL(t, executable, false)
	options := InstallOptions{Root: filepath.Join(anchor, "dots"), App: windowsAppFixture(t), SystemAuth: path,
		CQAccounts: accounts, Mode: "native", Executable: executable,
		launcher: func(string, string, string) (string, error) {
			return filepath.Join(anchor, windowsDotsShortcutName), nil
		},
	}
	if _, err := Install(t.Context(), options); err != nil {
		t.Fatalf("first install with default Codex auth: %v", err)
	}
	custom := filepath.Join(home, "custom.auth.json")
	if err := os.WriteFile(custom, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	setWindowsDotsCredentialReader(t, custom, sandbox)
	if _, err := readSystemAuth(custom); err == nil {
		t.Fatal("custom credential accepted Codex sandbox ACE")
	}
	world, err := windows.CreateWellKnownSid(windows.WinWorldSid)
	if err != nil {
		t.Fatal(err)
	}
	setWindowsDotsCredentialReader(t, path, world)
	if _, err := readSystemAuth(path); err == nil {
		t.Fatal("world-readable system credential accepted")
	}
}

func setWindowsDotsCredentialReader(t *testing.T, path string, reader *windows.SID) {
	t.Helper()
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	sid := user.User.Sid.String()
	mask := uint32(windows.FILE_GENERIC_READ | windows.FILE_GENERIC_EXECUTE)
	sddl := fmt.Sprintf("O:%sD:P(A;;FA;;;%s)(A;;FA;;;SY)(A;;FA;;;BA)(A;;0x%x;;;%s)", sid, sid, mask, reader.String())
	descriptor, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		t.Fatal(err)
	}
	owner, _, err := descriptor.Owner()
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := descriptor.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, owner, nil, dacl, nil); err != nil {
		t.Fatal(err)
	}
}

func TestWindowsDotsInstallPreservesPrivateStateWithoutLaunching(t *testing.T) {
	anchor := windowsDotsTestRoot(t)
	credentials := filepath.Join(anchor, "credentials")
	if err := PrivateDirectory(credentials); err != nil {
		t.Fatal(err)
	}
	claims, _ := json.Marshal(map[string]any{"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": "fixture-owner"}})
	document, _ := json.Marshal(map[string]any{"tokens": map[string]string{"account_id": "fixture-owner", "id_token": "header." + base64.RawURLEncoding.EncodeToString(claims) + ".signature"}})
	authPath := filepath.Join(credentials, "auth.json")
	fsys, err := windowsStateFS(credentials)
	if err != nil {
		t.Fatal(err)
	}
	if err := fsutil.SecureAtomicWrite(fsys, authPath, document); err != nil {
		t.Fatal(err)
	}
	options := InstallOptions{
		Root: filepath.Join(anchor, "dots"), App: windowsAppFixture(t),
		SystemAuth: authPath, CQAccounts: filepath.Join(anchor, "accounts"),
		Mode: "native", Executable: filepath.Join(anchor, "cq.exe"),
		launcher: func(string, string, string) (string, error) {
			return filepath.Join(anchor, windowsDotsShortcutName), nil
		},
	}
	if err := os.WriteFile(options.Executable, []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	windowsDotsTestACL(t, options.Executable, false)
	var original []byte
	for index := range 2 {
		result, err := Install(context.Background(), options)
		if err != nil || result["installed"] != true || result["system_app_modified"] != false {
			t.Fatalf("install %d = %#v, %v", index, result, err)
		}
		settings, err := LoadSettings(filepath.Join(options.Root, "settings.json"))
		if err != nil || settings.AppPath != options.App || settings.IntegrationMode != "native" {
			t.Fatalf("installed settings %d: %#v, %v", index, settings, err)
		}
		key, err := ReadOwned(filepath.Join(options.Root, "runtime", "leaf-key.pem"), filepath.Join(options.Root, "runtime"))
		if err != nil {
			t.Fatal(err)
		}
		if index == 0 {
			original = key
		} else if !bytes.Equal(original, key) {
			t.Fatal("repeat install replaced private certificate key")
		}
	}
	updated, _, err := QualifyWindowsApp(windowsAppFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	controller := Controller{
		Root:          options.Root,
		currentAppPin: func() (Settings, error) { return updated, nil },
		appRunning:    func(context.Context, *Settings) (bool, error) { return true, nil },
	}
	settings, err := controller.settings()
	if err != nil {
		t.Fatal(err)
	}
	settingsPath := filepath.Join(options.Root, "settings.json")
	before, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := OperationLock(t.Context(), options.Root, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := controller.refreshAppPin(settings, nil); err == nil || !strings.Contains(err.Error(), "active Desktop") {
		t.Fatalf("active Desktop update accepted: %v", err)
	}
	if _, err := controller.Status(t.Context()); err == nil || !strings.Contains(err.Error(), "updated") {
		t.Fatalf("read-only stale status accepted: %v", err)
	}
	after, err := os.ReadFile(settingsPath)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("active/status probe changed settings: %v", err)
	}
	controller.appRunning = func(context.Context, *Settings) (bool, error) { return false, nil }
	if err := controller.refreshAppPin(settings, nil); err != nil {
		t.Fatalf("idle Windows package re-pin: %v", err)
	}
	loaded, err := controller.settings()
	if err != nil || loaded.AppPath != updated.AppPath || loaded.SystemAccountID != "fixture-owner" {
		t.Fatalf("re-pinned settings: %#v, %v", loaded, err)
	}
}

func TestWindowsDotsShortcutFirstRepeatAndForeignPreserved(t *testing.T) {
	anchor := windowsDotsTestRoot(t)
	programs := filepath.Join(anchor, "Programs")
	if err := os.Mkdir(programs, 0o755); err != nil {
		t.Fatal(err)
	}
	windowsDotsTestReadableDirectory(t, programs)
	path := filepath.Join(programs, windowsDotsShortcutName)
	executable := filepath.Join(anchor, "cq.exe")
	if err := os.WriteFile(executable, []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	windowsDotsTestACL(t, executable, false)
	app := windowsAppFixture(t)
	assets := filepath.Join(app, "assets")
	if err := os.Mkdir(assets, 0o700); err != nil {
		t.Fatal(err)
	}
	logo := writeLauncherIconPNG(t, filepath.Join(assets, "Square44x44Logo.png"), 44)
	root := filepath.Join(anchor, "dots")
	if err := PrivateDirectory(root); err != nil {
		t.Fatal(err)
	}
	system, err := windows.GetSystemDirectory()
	if err != nil {
		t.Fatal(err)
	}
	powerShell := func(script string, env ...string) string {
		t.Helper()
		command := exec.CommandContext(t.Context(), filepath.Join(system, "WindowsPowerShell", "v1.0", "powershell.exe"), "-NoProfile", "-NonInteractive", "-Command", script)
		command.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
		command.Env = append(os.Environ(), env...)
		output, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("Windows shortcut fixture: %v: %s", err, output)
		}
		return string(output)
	}
	readAppID := func() string {
		return powerShell(`
$ErrorActionPreference = 'Stop'
$shell = New-Object -ComObject Shell.Application
$item = $shell.Namespace($env:CQ_TEST_SHORTCUT_DIRECTORY).ParseName('ChatGPT via CQ.lnk')
[Console]::Write($item.ExtendedProperty('System.AppUserModel.ID'))`, "CQ_TEST_SHORTCUT_DIRECTORY="+programs)
	}
	iconPath := filepath.Join(root, windowsDotsIconName)
	windowProperties := windowsDotsRelaunchProperties(executable, root, iconPath)
	if got, err := writeWindowsDotsLauncher(path, root, app, executable, false); err != nil || got != "" {
		t.Fatalf("refresh of absent shortcut: %q, %v", got, err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refresh created an uninstalled shortcut: %v", err)
	}
	for _, phase := range []string{"first", "refresh", "legacy repair"} {
		if phase == "legacy repair" {
			legacy := filepath.Join(anchor, "legacy.lnk")
			powerShell(windowsDotsShortcutStageScript, "CQ_DOTS_SHORTCUT_STAGE="+legacy, "CQ_DOTS_SHORTCUT_TARGET="+executable,
				"CQ_DOTS_SHORTCUT_ROOT="+root, "CQ_DOTS_SHORTCUT_ICON="+iconPath, "CQ_DOTS_SHORTCUT_REPAIR=0")
			data, err := os.ReadFile(legacy)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
			if id := readAppID(); id != "" {
				t.Fatalf("old shortcut unexpectedly has AppUserModelID %q", id)
			}
		}
		got, err := writeWindowsDotsLauncher(path, root, app, executable, phase != "refresh")
		if err != nil || got != path {
			t.Fatalf("%s Start Menu shortcut install: %q, %v", phase, got, err)
		}
		if id := readAppID(); id != windowProperties[3] {
			t.Fatalf("%s Start Menu shortcut AppUserModelID = %q, want %q", phase, id, windowProperties[3])
		}
	}
	retained, err := fsutil.OpenOwnerControlledDirectory(fsutil.OSFileSystem{}, programs)
	if err != nil {
		t.Fatal(err)
	}
	privateLink, err := retained.OpenNoFollow(windowsDotsShortcutName)
	if err != nil {
		retained.Close()
		t.Fatalf("published shortcut is not private: %v", err)
	}
	privateLink.Close()
	retained.Close()
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 1 || entries[0].Name() != windowsDotsIconName {
		t.Fatalf("shortcut staging left files: %d entries, %v", len(entries), err)
	}
	icon, err := ReadOwned(filepath.Join(root, windowsDotsIconName), root)
	if err != nil {
		t.Fatal(err)
	}
	checkLauncherIcon(t, icon, []byte{44}, [][]byte{logo})
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(anchor, "other")
	if err := PrivateDirectory(other); err != nil {
		t.Fatal(err)
	}
	if _, err := installWindowsDotsLauncherAt(path, other, app, executable); err == nil || !strings.Contains(err.Error(), "belongs to another installation") {
		t.Fatal("foreign installation replaced existing shortcut")
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("foreign install changed existing shortcut: %v", err)
	}
}

func TestWindowsDotsStagedHelperAndOperationLock(t *testing.T) {
	anchor := windowsDotsTestRoot(t)
	root := filepath.Join(anchor, "dots")
	runtimeRoot := filepath.Join(root, "runtime")
	if err := PrivateDirectory(runtimeRoot); err != nil {
		t.Fatal(err)
	}
	lock, err := OperationLock(t.Context(), root, 0)
	if err != nil {
		t.Fatalf("first operation lock: %v", err)
	}
	if second, err := OperationLock(t.Context(), root, 0); err == nil {
		second.Close()
		t.Fatal("concurrent Dots operation lock accepted")
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	lock, err = OperationLock(t.Context(), root, 0)
	if err != nil {
		t.Fatalf("repeat operation lock: %v", err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(anchor, "cq.exe")
	for _, value := range []string{"first", "repeat"} {
		if err := os.WriteFile(source, []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
		windowsDotsTestACL(t, source, false)
		staged, err := StageExecutable(source, runtimeRoot)
		if err != nil || staged != filepath.Join(runtimeRoot, "cq-desktop-runtime.exe") {
			t.Fatalf("stage Windows helper: %q, %v", staged, err)
		}
		data, err := os.ReadFile(staged)
		if err != nil || string(data) != value {
			t.Fatalf("staged helper content: %q, %v", data, err)
		}
		if err := windowsValidatePrivateFile(staged); err != nil {
			t.Fatalf("staged helper ACL: %v", err)
		}
	}
}

func TestWindowsDotsStagesInstalledMSIExecutable(t *testing.T) {
	source := os.Getenv("CQ_TEST_DOTS_MSI_SOURCE")
	if source == "" {
		t.Skip("set CQ_TEST_DOTS_MSI_SOURCE to the installed Windows MSI executable")
	}
	runtimeRoot := filepath.Join(windowsDotsTestRoot(t), "runtime")
	if err := PrivateDirectory(runtimeRoot); err != nil {
		t.Fatal(err)
	}
	staged, err := StageExecutable(source, runtimeRoot)
	if err != nil {
		t.Fatalf("stage MSI executable: %v", err)
	}
	if err := windowsValidatePrivateFile(staged); err != nil {
		t.Fatalf("staged helper ACL: %v", err)
	}
	want, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(staged); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("staged helper differs from the installed executable: %v", err)
	}
}

func TestWindowsDotsCurrentUserStartMenuReadOnly(t *testing.T) {
	if os.Getenv("CQ_TEST_WINDOWS_DOTS_START_MENU") != "1" {
		t.Skip("set CQ_TEST_WINDOWS_DOTS_START_MENU=1 for read-only Start Menu ACL qualification")
	}
	anchors, err := userdirs.WindowsAppDataAnchors()
	if err != nil {
		t.Fatal(err)
	}
	programs := filepath.Join(anchors.RoamingAppData, "Microsoft", "Windows", "Start Menu", "Programs")
	if err := fsutil.ValidateOwnerControlledDirectory(fsutil.OSFileSystem{}, programs); err != nil {
		t.Fatalf("current-user Start Menu directory is not owner controlled: %v", err)
	}
}

func TestWindowsDotsPrivateStateRejectsWritableAndReparseRoots(t *testing.T) {
	for _, kind := range []string{"writable", "reparse"} {
		t.Run(kind, func(t *testing.T) {
			anchor := windowsDotsTestRoot(t)
			root := filepath.Join(anchor, "dots")
			if kind == "writable" {
				if err := os.Mkdir(root, 0o700); err != nil {
					t.Fatal(err)
				}
				windowsDotsTestACL(t, root, true)
			} else {
				actual := filepath.Join(anchor, "actual")
				if err := PrivateDirectory(actual); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(actual, root); err != nil {
					t.Skipf("directory reparse fixture unavailable: %v", err)
				}
			}
			if err := PrivateDirectory(root); err == nil {
				t.Fatal("unsafe Dots private root accepted")
			}
		})
	}
}

func windowsDotsTestRoot(t *testing.T) string {
	t.Helper()
	root, err := CanonicalPath(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	privateWindowsDotsTestAnchor(t, root)
	return root
}

func privateWindowsDotsTestAnchor(t *testing.T, path string) {
	t.Helper()
	windowsDotsTestACL(t, path, false)
	if info, err := os.Lstat(path); err != nil || !info.IsDir() {
		t.Fatalf("fixture anchor: %v", err)
	}
}

func windowsDotsTestACL(t *testing.T, path string, writable bool) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("fixture path: %v", err)
	}
	inherit := ""
	if info.IsDir() {
		inherit = "OICI"
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	sid := user.User.Sid.String()
	sddl := fmt.Sprintf("O:%sD:P(A;%s;FA;;;%s)(A;%s;FA;;;SY)(A;%s;FA;;;BA)", sid, inherit, sid, inherit, inherit)
	if writable {
		sddl += fmt.Sprintf("(A;%s;FA;;;WD)", inherit)
	}
	security, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		t.Fatal(err)
	}
	owner, _, err := security.Owner()
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := security.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, owner, nil, dacl, nil); err != nil {
		t.Fatal(err)
	}
}

func windowsDotsTestReadableDirectory(t *testing.T, path string) {
	t.Helper()
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	sid := user.User.Sid.String()
	sddl := fmt.Sprintf("O:%sD:P(A;OICI;FA;;;%s)(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;GRGX;;;WD)", sid, sid)
	security, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		t.Fatal(err)
	}
	owner, _, err := security.Owner()
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := security.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, owner, nil, dacl, nil); err != nil {
		t.Fatal(err)
	}
	if err := fsutil.ValidateOwnerControlledDirectory(fsutil.OSFileSystem{}, path); err != nil {
		t.Fatalf("readable Programs fixture is not owner controlled: %v", err)
	}
}

func setStagedHelperPermissions(t *testing.T, path string, private bool) {
	t.Helper()
	windowsDotsTestACL(t, path, !private)
}
