package auth

import (
	"context"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func TestWindowsBrowserHelpersRunWithoutConsole(t *testing.T) {
	const browser = `C:\Program Files\Bröwser\浏览器.exe`
	var helpers []*exec.Cmd
	clipboard := filepath.Join(t.TempDir(), "clipboard")
	command := func(ctx context.Context, name string, args ...string) *exec.Cmd {
		var helper *exec.Cmd
		switch name {
		case "reg":
			output := "ProgId REG_SZ ChromeHTML"
			if strings.HasPrefix(args[1], "HKEY_CLASSES_ROOT") {
				output = `Default REG_SZ "` + browser + `" "%1"`
			}
			helper = browserHelperCommand(ctx, "print", output)
		case "powershell.exe":
			input, _, found := strings.Cut(args[len(args)-1], "$name =")
			if !found {
				t.Fatal("could not isolate the window probe's input handling")
			}
			helper = exec.CommandContext(ctx, "powershell.exe", "-NoLogo", "-NoProfile", "-NonInteractive", "-Command",
				input+`if ($browser -ceq $env:CQ_BROWSER_EXPECTED_PATH) { 'true' }`)
			helper.Env = append(helper.Environ(), "CQ_BROWSER_EXPECTED_PATH="+browser)
		case "clip.exe":
			helper = browserHelperCommand(ctx, "copy", clipboard)
		default:
			t.Fatalf("unexpected browser command %q", name)
		}
		helpers = append(helpers, helper)
		return helper
	}
	if err := openBrowserWindows(t.Context(), "https://example.com/device", command, io.Discard); err != nil {
		t.Fatal(err)
	}
	if len(helpers) != 4 {
		t.Fatalf("started %d detection and clipboard helpers, want 4", len(helpers))
	}
	for _, helper := range helpers {
		if helper.SysProcAttr == nil || helper.SysProcAttr.CreationFlags&(windows.DETACHED_PROCESS|windows.CREATE_NO_WINDOW) == 0 {
			t.Errorf("helper process %s can open a console", filepath.Base(helper.Path))
		}
	}
}
