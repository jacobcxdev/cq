//go:build !windows

package codexdesktop

import (
	"context"
	"net"
)

func desktopSkydiveEnvironment(_ *Settings, env []string, _ int) []string { return env }
func desktopSkydivePeer(_ *Settings, _ net.Conn) bool                     { return false }

func withoutDesktopProxy(env []string) []string { return env }

func (*realtimeProxy) startSkydiveRoute(context.Context) {}
