package codexdesktop

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jacobcxdev/cq/internal/proxy"
	"github.com/jacobcxdev/cq/internal/winpackage"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc/mgr"
)

const skydiveEndpoint = "127.0.0.1:39765"

// A UIAccess launch can lose the parent's HTTPS_PROXY. Accept the optional
// service route only when its sole rule is the packaged Skydive executable.
func skydiveRouterConfig(root string, data []byte) bool {
	pkg := filepath.Base(root)
	if !filepath.IsAbs(root) || !winpackage.OfficialCodexPackage(pkg) {
		return false
	}
	var cfg struct {
		BypassLan bool
		Excludes  []string
		DNS       *struct{ Mode string }
		Proxies   []struct {
			AppNames, SupportedProtocols, SupportedAddressFamilies []string
			Socks5ProxyEndpoint, Socks5Transport                   string
			Enabled                                                *bool
			IncludeChildren                                        bool
		}
	}
	if json.Unmarshal(data, &cfg) != nil || !cfg.BypassLan || len(cfg.Excludes) > 0 || len(cfg.Proxies) != 1 || (cfg.DNS != nil && cfg.DNS.Mode != "Direct") {
		return false
	}
	rule := cfg.Proxies[0]
	// Only the Store package version may vary across updates.
	pattern := skydiveExecutable(filepath.Join(filepath.Dir(root), strings.Replace(pkg, strings.Split(pkg, "_")[1], "*", 1)))
	return (rule.Enabled == nil || *rule.Enabled) && !rule.IncludeChildren && len(rule.AppNames) == 1 &&
		strings.EqualFold(rule.AppNames[0], pattern) && rule.Socks5ProxyEndpoint == skydiveEndpoint && rule.Socks5Transport == "TCP" &&
		slices.Equal(rule.SupportedProtocols, []string{"TCP"}) && len(rule.SupportedAddressFamilies) == 2 &&
		slices.Contains(rule.SupportedAddressFamilies, "IPv4") && slices.Contains(rule.SupportedAddressFamilies, "IPv6")
}

func (p *realtimeProxy) startSkydiveRoute(ctx context.Context) {
	if p.settings.IntegrationMode != "native" {
		return
	}
	programs, err := windows.KnownFolderPath(windows.FOLDERID_ProgramFiles, 0)
	if err != nil {
		return
	}
	path := filepath.Join(programs, "ProxiFyre", "app-config.json")
	enabled := func() bool {
		if winpackage.CheckPath(path) != nil {
			return false
		}
		data, err := os.ReadFile(path)
		return err == nil && skydiveRouterConfig(p.settings.AppPath, data)
	}
	if !enabled() || winpackage.CheckPath(skydiveExecutable(p.settings.AppPath)) != nil {
		return
	}
	cfg, err := proxy.LoadExistingConfig()
	if err != nil || cfg == nil || cfg.CodexWireGuardProfile == "" {
		return
	}
	go func() {
		defer func() { _ = recover() }()
		listener, err := listenSkydiveRoute(ctx, skydiveEndpoint)
		if err != nil {
			return
		}
		defer listener.Close()
		stop := context.AfterFunc(ctx, func() { defer func() { _ = recover() }(); _ = listener.Close() })
		defer stop()
		for {
			c, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = recover() }()
				defer c.Close()
				if skydiveRouterPeer(c) && enabled() {
					p.skydiveConnect(ctx, c, net.DefaultResolver.LookupNetIP)
				}
			}()
		}
	}()
}

// During an upgrade the previous helper can hold the endpoint until the
// replacement worker is ready. Do not delay the regular CONNECT listener.
func listenSkydiveRoute(ctx context.Context, addr string) (net.Listener, error) {
	for {
		l, err := net.Listen("tcp4", addr)
		if !errors.Is(err, windows.WSAEADDRINUSE) && !errors.Is(err, windows.WSAEACCES) {
			return l, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func (p *realtimeProxy) skydiveConnect(ctx context.Context, c net.Conn, lookup func(context.Context, string, string) ([]netip.Addr, error)) {
	c.SetDeadline(time.Now().Add(30 * time.Second))
	dst, err := skydiveRequest(c, c)
	if err != nil {
		return
	}
	setup, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	target, err := skydiveTarget(setup, dst, lookup)
	reply := []byte{5, 1, 0, 1, 0, 0, 0, 0, 0, 0}
	if err != nil {
		_, _ = c.Write(reply)
		return
	}
	upstream, err := p.dependencies.dial(setup, "tcp", target)
	cancel()
	if err != nil {
		_, _ = c.Write(reply)
		return
	}
	defer upstream.Close()
	reply[1] = 0
	if _, err = c.Write(reply); err != nil {
		return
	}
	c.SetDeadline(time.Time{})
	if proxy.IsCodexServiceTarget(target) {
		p.dependencies.event(map[string]any{"skydive": true, "opaque_tunnel_host": strings.TrimSuffix(target, ":443")})
	}
	realtimeTunnel(ctx, c, c, upstream)
}

func skydiveRouterPID(peer int, service uint32) bool { return peer > 1 && uint32(peer) == service }

func skydiveRouterPeer(c net.Conn) bool {
	local, err := netip.ParseAddrPort(c.LocalAddr().String())
	if err != nil {
		return false
	}
	table, err := windowsGatewayTCPTable()
	if err != nil {
		return false
	}
	pid, ok := windowsGatewayConnectionPID(c.RemoteAddr().String(), local, table)
	if !ok {
		return false
	}
	scm, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return false
	}
	defer windows.CloseServiceHandle(scm)
	name, _ := windows.UTF16PtrFromString("ProxiFyreService")
	h, err := windows.OpenService(scm, name, windows.SERVICE_QUERY_STATUS)
	if err != nil {
		return false
	}
	defer windows.CloseServiceHandle(h)
	status, err := (&mgr.Service{Handle: h}).Query()
	return err == nil && skydiveRouterPID(pid, status.ProcessId)
}

// Read exactly the greeting and connection request. Leave the client's TLS
// stream on the socket, including any bytes pipelined with the request.
func skydiveRequest(r io.Reader, w io.Writer) (netip.AddrPort, error) {
	var zero netip.AddrPort
	var head [4]byte
	if _, err := io.ReadFull(r, head[:2]); err != nil || head[0] != 5 {
		return zero, errors.New("invalid greeting")
	}
	methods := make([]byte, int(head[1]))
	if _, err := io.ReadFull(r, methods); err != nil || !bytes.Contains(methods, []byte{0}) {
		_, _ = w.Write([]byte{5, 255})
		return zero, errors.New("unsupported method")
	}
	if _, err := w.Write([]byte{5, 0}); err != nil {
		return zero, err
	}
	if _, err := io.ReadFull(r, head[:]); err != nil || head[0] != 5 || head[1] != 1 || head[2] != 0 {
		return zero, errors.New("expected CONNECT")
	}
	size := 4
	if head[3] == 4 {
		size = 16
	} else if head[3] != 1 {
		return zero, errors.New("expected IP address")
	}
	var addr [18]byte
	if _, err := io.ReadFull(r, addr[:size+2]); err != nil {
		return zero, err
	}
	ip, _ := netip.AddrFromSlice(addr[:size])
	port := binary.BigEndian.Uint16(addr[size:])
	if port == 0 {
		return zero, errors.New("invalid port")
	}
	return netip.AddrPortFrom(ip.Unmap(), port), nil
}

func skydiveTarget(ctx context.Context, dst netip.AddrPort, lookup func(context.Context, string, string) ([]netip.Addr, error)) (string, error) {
	if dst.Port() != 443 {
		return dst.String(), nil
	}
	var failure error
	for _, host := range []string{"chatgpt.com", "ws.chatgpt.com", "realtime.chatgpt.com"} {
		addresses, err := lookup(ctx, "ip", host)
		if err != nil {
			failure = err
			continue
		}
		for _, ip := range addresses {
			if ip.Unmap() == dst.Addr() {
				return net.JoinHostPort(host, "443"), nil
			}
		}
	}
	return dst.String(), failure
}
