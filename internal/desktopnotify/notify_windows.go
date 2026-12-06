package desktopnotify

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

const windowsNotificationAppID = "dev.jacobcx.cq"

// Windows PowerShell ships with the WinRT projection. Send dynamic text over
// standard input so it is never interpreted as a PowerShell expression or XML.
const windowsToastScript = `$ErrorActionPreference = 'Stop'
$reader = [IO.StreamReader]::new([Console]::OpenStandardInput(), [Text.Encoding]::UTF8)
$payload = ConvertFrom-Json -InputObject ($reader.ReadToEnd())
$manager = [Windows.UI.Notifications.ToastNotificationManager, Windows.UI.Notifications, ContentType=WindowsRuntime]
$document = [Windows.Data.Xml.Dom.XmlDocument, Windows.Data.Xml.Dom.XmlDocument, ContentType=WindowsRuntime]::new()
$document.LoadXml('<toast><visual><binding template="ToastGeneric"><text/><text/></binding></visual></toast>')
if ($payload.title -ceq 'ZCode Start Plan offer available') {
    $document.DocumentElement.SetAttribute('activationType', 'protocol')
    $document.DocumentElement.SetAttribute('launch', 'https://zcode.z.ai/')
}
$text = $document.GetElementsByTagName('text')
[void]$text.Item(0).AppendChild($document.CreateTextNode($payload.title))
[void]$text.Item(1).AppendChild($document.CreateTextNode($payload.body))
$notification = [Windows.UI.Notifications.ToastNotification, Windows.UI.Notifications, ContentType=WindowsRuntime]::new($document)
$notification.Tag = $payload.tag
$manager::CreateToastNotifier('` + windowsNotificationAppID + `').Show($notification)
`

type windowsToastPayload struct {
	Title string `json:"title"`
	Body  string `json:"body"`
	Tag   string `json:"tag"`
}

// Send submits a local toast to the current user's Windows notifications.
func Send(ctx context.Context, id, title, body string) error {
	programs, err := windows.KnownFolderPath(windows.FOLDERID_Programs, 0)
	if err != nil {
		return fmt.Errorf("resolve Windows Start menu: %w", err)
	}
	if _, err := os.Stat(filepath.Join(programs, "CQ.lnk")); err != nil {
		return fmt.Errorf("find CQ notification shortcut: %w", err)
	}
	system, err := windows.GetSystemDirectory()
	if err != nil {
		return fmt.Errorf("resolve Windows system tools: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	command, err := newWindowsToastCommand(ctx, system, id, title, body)
	if err != nil {
		return err
	}
	if err := command.Run(); err != nil {
		return fmt.Errorf("submit Windows notification: %w", err)
	}
	return nil
}

func newWindowsToastCommand(ctx context.Context, system, id, title, body string) (*exec.Cmd, error) {
	// Tags are secondary to CQ's durable deduplication. Sixteen hex digits fit
	// the tag limit of every Windows version that supports this notification API.
	hash := sha256.Sum256([]byte(id))
	payload, err := json.Marshal(windowsToastPayload{
		Title: title,
		Body:  body,
		Tag:   hex.EncodeToString(hash[:8]),
	})
	if err != nil {
		return nil, fmt.Errorf("encode Windows notification: %w", err)
	}
	powerShell := filepath.Join(system, "WindowsPowerShell", "v1.0", "powershell.exe")
	command := exec.CommandContext(ctx, powerShell, "-NoLogo", "-NoProfile", "-NonInteractive", "-Command", windowsToastScript)
	command.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
	command.Stdin = bytes.NewReader(payload)
	return command, nil
}
