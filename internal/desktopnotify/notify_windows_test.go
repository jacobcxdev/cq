package desktopnotify

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func TestWindowsToastPassesNotificationTextAsData(t *testing.T) {
	system := `C:\Windows\System32`
	title := "ZCode offer for Zoë"
	body := "O'Connor \"<offer>\" & $(unexpected)\nStill available."
	command, err := newWindowsToastCommand(t.Context(), system, "example-offer", title, body)
	if err != nil {
		t.Fatal(err)
	}
	wantPowerShell := filepath.Join(system, "WindowsPowerShell", "v1.0", "powershell.exe")
	if command.Path != wantPowerShell || command.SysProcAttr.CreationFlags != windows.CREATE_NO_WINDOW {
		t.Fatal("notification command must use the system PowerShell without a console")
	}
	if strings.Contains(strings.Join(command.Args, " "), title) || strings.Contains(strings.Join(command.Args, " "), body) {
		t.Fatal("notification text was written into the process arguments")
	}
	var payload windowsToastPayload
	if err := json.NewDecoder(command.Stdin).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	if payload.Title != title || payload.Body != body || len(payload.Tag) != 16 {
		t.Fatal("notification payload lost text or used an invalid WinRT tag")
	}
	if strings.Contains(payload.Tag, "example-offer") {
		t.Fatal("notification exposed the internal deduplication key")
	}
}
