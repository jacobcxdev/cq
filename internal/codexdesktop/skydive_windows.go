//go:build windows

package codexdesktop

import (
	"net"
	"net/netip"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/jacobcxdev/cq/internal/proxy"
	"github.com/jacobcxdev/cq/internal/winpackage"
	"golang.org/x/sys/windows"
)

const desktopProxyExclusions = "localhost,127.0.0.1,::1"

func skydiveExecutable(root string) string {
	return filepath.Join(root, "app", "resources", "skydive", "Skydive.exe")
}

// The packaged Swift app doesn't read Chromium's --proxy-server. Scope the
// proxy to the Desktop launch environment and remove it at the CLI boundary.
func desktopSkydiveEnvironment(s *Settings, env []string, port int) []string {
	// A Store relaunch may inherit a port owned by the previous runtime.
	env = withoutDesktopProxy(env)
	if !winpackage.OfficialCodexPackage(filepath.Base(s.AppPath)) || winpackage.CheckPath(skydiveExecutable(s.AppPath)) != nil {
		return env
	}
	cfg, err := proxy.LoadExistingConfig()
	if err != nil || cfg == nil || cfg.CodexWireGuardProfile == "" {
		return env
	}
	return windowsSkydiveEnvironment(env, port)
}

func windowsSkydiveEnvironment(env []string, port int) []string {
	if environmentValue(env, "HTTPS_PROXY") != "" || environmentValue(env, "ALL_PROXY") != "" {
		return env
	}
	endpoint := "http://127.0.0.1:" + strconv.Itoa(port)
	bypass := environmentValue(env, "NO_PROXY")
	if bypass != "" {
		bypass += ","
	}
	env = setEnvironment(env, "CQ_DOTS_SKYDIVE_PROXY", endpoint)
	env = setEnvironment(env, "HTTPS_PROXY", endpoint)
	return setEnvironment(env, "NO_PROXY", bypass+desktopProxyExclusions)
}

func withoutDesktopProxy(env []string) []string {
	endpoint := environmentValue(env, "CQ_DOTS_SKYDIVE_PROXY")
	if endpoint == "" {
		return env
	}
	strip := endpoint == environmentValue(env, "HTTPS_PROXY")
	bypass := environmentValue(env, "NO_PROXY")
	env = slices.DeleteFunc(env, func(entry string) bool {
		return matchesEnvironmentKey(entry, "CQ_DOTS_SKYDIVE_PROXY") ||
			strip && (matchesEnvironmentKey(entry, "HTTPS_PROXY") ||
				bypass == desktopProxyExclusions && matchesEnvironmentKey(entry, "NO_PROXY"))
	})
	if original, ok := strings.CutSuffix(bypass, ","+desktopProxyExclusions); strip && ok {
		return setEnvironment(env, "NO_PROXY", original)
	}
	return env
}

func windowsSkydiveImage(root, image string) bool {
	return filepath.IsAbs(root) && winpackage.OfficialCodexPackage(filepath.Base(root)) && strings.EqualFold(image, skydiveExecutable(root))
}

// Require the connection's actual owner, user, session, package and exact
// executable. Never select the opaque transport by a header or process name.
func desktopSkydivePeer(s *Settings, conn net.Conn) bool {
	local, err := netip.ParseAddrPort(conn.LocalAddr().String())
	if err != nil {
		return false
	}
	table, err := windowsGatewayTCPTable()
	if err != nil {
		return false
	}
	pid, ok := windowsGatewayConnectionPID(conn.RemoteAddr().String(), local, table)
	if !ok {
		return false
	}
	process, err := windowsOwnedProcess(pid, 0)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(process)
	image, err := windowsProcessImage(process)
	return err == nil && windowsSkydiveImage(s.AppPath, image) &&
		winpackage.CheckCodexProcessPackage(process, filepath.Base(s.AppPath)) == nil && winpackage.CheckPath(image) == nil
}
