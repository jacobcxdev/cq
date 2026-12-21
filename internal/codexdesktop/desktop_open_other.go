//go:build !windows

package codexdesktop

import (
	"context"
	"fmt"
	"os"
	"os/exec"
)

func spawnDesktopBrokerForStartup(ctx context.Context, s *Settings, args, env []string, _ context.CancelCauseFunc) error {
	return spawnDesktopBroker(ctx, s, args, env)
}

func notifyPackageBusy() {}

func openDesktopApp(ctx context.Context, app string) error {
	return exec.CommandContext(ctx, "/usr/bin/open", "-a", app).Run()
}

const desktopFallbackAlert = `display alert "CQ Dots unavailable" message "` + desktopFallbackMessage + `" as warning buttons {"OK"} default button "OK"`

// Spotlight launches have no terminal for stderr. Show a native warning without
// delaying recovery, tying it to a cancelled startup context, or opening a shell.
func notifyDesktopFallback() {
	command := exec.Command("/usr/bin/osascript", "-e", desktopFallbackAlert)
	if err := command.Start(); err != nil {
		fmt.Fprintln(os.Stderr, desktopFallbackMessage)
		return
	}
	go func() {
		defer func() { _ = recover() }()
		if err := command.Wait(); err != nil {
			fmt.Fprintln(os.Stderr, desktopFallbackMessage)
		}
	}()
}
