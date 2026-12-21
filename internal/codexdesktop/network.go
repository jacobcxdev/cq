package codexdesktop

import (
	"context"
	"errors"
	"net"
	"path/filepath"
	"runtime"
	"time"

	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/proxy"
)

var (
	errDotsEgressConfig = errors.New("Dots egress configuration unavailable; traffic is blocked")
	errDotsEgressBroker = errors.New("Dots egress broker unavailable; no direct fallback")
	errDotsEgressTunnel = errors.New("Dots egress connection failed; no direct fallback")
)

type dotsNetwork struct {
	load   func() (*proxy.Config, error)
	broker func(int) (proxy.EgressDialer, error)
	direct func(context.Context, string, string) (net.Conn, error)
}

// dotsDialContext shares the supervisor's existing egress instance. Dots never
// read a WireGuard key or start a second device, and never fall back from a
// configured tunnel to the host route. Local IPC and unrelated desktop hosts
// retain their existing route.
func dotsDialContext(ctx context.Context, network, address string) (net.Conn, error) {
	n := dotsNetwork{
		load: proxy.LoadExistingConfig,
		broker: func(port int) (proxy.EgressDialer, error) {
			var fs fsutil.OSFileSystem
			if runtime.GOOS == "windows" {
				paths, err := proxy.ResolveDefaultPaths()
				if err != nil {
					return nil, err
				}
				fs, err = desktopEgressFS(paths.RuntimeDir)
				if err != nil {
					return nil, err
				}
			}
			return proxy.OpenRuntimeEgressClient(port, fs)
		},
		direct: (&net.Dialer{Timeout: 25 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
	}
	return n.DialContext(ctx, network, address)
}

func (n dotsNetwork) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !proxy.IsCodexServiceTarget(address) {
		return n.direct(ctx, network, address)
	}
	cfg, err := n.load()
	if err != nil || cfg == nil {
		return nil, errDotsEgressConfig
	}
	if cfg.CodexWireGuardProfile == "" && (cfg.CodexEgressProxy == "" || cfg.CodexEgressProxy == "direct") {
		return n.direct(ctx, network, address)
	}
	// Reload the private descriptor for each connection, so a supervisor restart
	// cannot strand this process on a stale socket or broker credential.
	broker, err := n.broker(cfg.Port)
	if err != nil || broker == nil {
		return nil, errDotsEgressBroker
	}
	conn, err := broker.DialContext(ctx, network, address)
	if err != nil {
		return nil, errDotsEgressTunnel
	}
	return conn, nil
}

// Packaged Windows children see additional app permissions on LocalAppData.
// Pin the private CQ directory itself, as for Desktop state. Require private
// permissions on both CQ and its runtime before opening the broker descriptor.
func desktopEgressFS(dir string) (fsutil.OSFileSystem, error) {
	fs, err := windowsStateFS(dir)
	if err != nil {
		return fsutil.OSFileSystem{}, err
	}
	if err := fsutil.ValidateSecureDirectory(fs, filepath.Dir(dir)); err != nil {
		return fsutil.OSFileSystem{}, err
	}
	return fs, nil
}
