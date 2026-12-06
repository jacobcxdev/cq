package desktopnotify

import (
	"context"
	"fmt"
	"os/exec"
	"time"
)

const displayNotification = `on run arguments
	display notification (item 2 of arguments) with title (item 1 of arguments)
end run`

// Send submits a notification to the current user's macOS Notification Center.
// Notification settings determine whether the system displays it.
func Send(ctx context.Context, _ string, title, body string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	// Keep notification text in arguments so it is never interpreted as script.
	cmd := exec.CommandContext(ctx, "/usr/bin/osascript", "-e", displayNotification, "--", title, body)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("submit macOS notification: %w", err)
	}
	return nil
}
