//go:build !darwin && !windows

package desktopnotify

import (
	"context"
	"errors"
)

func Send(context.Context, string, string, string) error {
	return errors.New("desktop notifications are unavailable on this platform")
}
