//go:build !windows

package codexdesktop

import (
	"context"
	"time"
)

func resumeDesktopAfterUpdate(context.Context, *Settings, time.Time) error { return nil }

func desktopPackageBusy(*Settings, time.Time) bool { return false }
