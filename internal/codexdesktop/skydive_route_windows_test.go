package codexdesktop

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestSkydiveRouteRequest(t *testing.T) {
	for _, tt := range []struct {
		name   string
		wire   []byte
		target string
	}{
		{"v4", []byte{5, 1, 0, 5, 1, 0, 1, 192, 0, 2, 7, 1, 187}, "192.0.2.7:443"},
		{"v6", []byte{5, 2, 2, 0, 5, 1, 0, 4, 32, 1, 13, 184, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 1, 187}, "[2001:db8::1]:443"},
		{"no supported auth", []byte{5, 1, 2}, ""},
		{"truncated", []byte{5, 1, 0, 5, 1, 0, 1, 10}, ""},
		{"udp", []byte{5, 1, 0, 5, 3, 0, 1, 192, 0, 2, 7, 1, 187}, ""},
		{"zero port", []byte{5, 1, 0, 5, 1, 0, 1, 192, 0, 2, 7, 0, 0}, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var replies bytes.Buffer
			r := bytes.NewReader(tt.wire)
			target, err := skydiveRequest(r, &replies)
			if tt.target == "" {
				if err == nil {
					t.Fatal("accepted invalid request")
				}
				return
			}
			if err != nil || target.String() != tt.target || r.Len() != 0 || !bytes.Equal(replies.Bytes(), []byte{5, 0}) {
				t.Fatal(target, err, replies.Bytes())
			}
		})
	}
}

func TestSkydiveRouteTarget(t *testing.T) {
	lookup := func(_ context.Context, _, name string) ([]netip.Addr, error) {
		if name == "chatgpt.com" {
			return []netip.Addr{netip.MustParseAddr("192.0.2.1")}, nil
		}
		if name == "ws.chatgpt.com" {
			return []netip.Addr{netip.MustParseAddr("2001:db8::1")}, nil
		}
		return nil, nil
	}
	for addr, want := range map[string]string{"192.0.2.1:443": "chatgpt.com:443", "[2001:db8::1]:443": "ws.chatgpt.com:443", "192.0.2.1:80": "192.0.2.1:80", "192.0.2.2:443": "192.0.2.2:443"} {
		got, err := skydiveTarget(t.Context(), netip.MustParseAddrPort(addr), lookup)
		if err != nil || got != want {
			t.Fatal(addr, got, err)
		}
	}
	_, err := skydiveTarget(t.Context(), netip.MustParseAddrPort("192.0.2.3:443"), func(context.Context, string, string) ([]netip.Addr, error) { return nil, errors.New("DNS failed") })
	if err == nil {
		t.Fatal("fell back to direct on DNS error")
	}
}

func TestSkydiveRoutePeer(t *testing.T) {
	if skydiveRouterPID(123, 124) || skydiveRouterPID(0, 0) || !skydiveRouterPID(123, 123) {
		t.Fatal("router service PID mismatch")
	}
}

func TestSkydiveRouterScope(t *testing.T) {
	const root = `C:\Program Files\WindowsApps\OpenAI.Codex_26.1215.9514.0_x64__2p2nqsd0c76g0`
	const config = `{"logLevel":"Error","bypassLan":true,"proxies":[{"appNames":["C:\\Program Files\\WindowsApps\\OpenAI.Codex_*_x64__2p2nqsd0c76g0\\app\\resources\\skydive\\Skydive.exe"],"socks5ProxyEndpoint":"127.0.0.1:39765","socks5Transport":"TCP","supportedProtocols":["TCP"],"supportedAddressFamilies":["IPv4","IPv6"]}],"excludes":[]}`
	if !skydiveRouterConfig(root, []byte(config)) {
		t.Fatal("missing packaged Skydive rule")
	}
	if skydiveRouterConfig(strings.Replace(root, "_x64", "_arm64", 1), []byte(config)) || skydiveRouterConfig(strings.Replace(root, "OpenAI.", "Other.", 1), []byte(config)) {
		t.Fatal("matched different package")
	}
	for _, tt := range []struct{ old, new string }{
		{"39765", "39766"}, {"127.0.0.1", "127.0.0.2"}, {"Skydive.exe", "*.exe"}, {"2p2nqsd0c76g0", "other"},
		{`"appNames":[`, `"appNames":["",`}, {`"proxies":[`, `"proxies":[{},`},
		{`"socks5Transport":"TCP"`, `"includeChildren":true`},
		{`"supportedProtocols":["TCP"]`, `"supportedProtocols":["TCP","UDP"]`},
		{`"logLevel":"Error"`, `"dns":{"mode":"Proxy"}`},
		{`"appNames"`, `"enabled":false,"appNames"`},
		{"true", "false"}, {"{", "["},
	} {
		if skydiveRouterConfig(root, []byte(strings.Replace(config, tt.old, tt.new, 1))) {
			t.Errorf("accepted %s", tt.new)
		}
	}
}

func TestSkydiveRouteUpgrade(t *testing.T) {
	old, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	addr := old.Addr().String()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := listenSkydiveRoute(ctx, addr); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("busy port: %v", err)
	}
	timer := time.AfterFunc(50*time.Millisecond, func() { defer func() { _ = recover() }(); _ = old.Close() })
	defer timer.Stop()
	ctx, cancel = context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	adopted, err := listenSkydiveRoute(ctx, addr)
	if err != nil {
		t.Fatal(err)
	}
	defer adopted.Close()
	if adopted.Addr().String() != addr {
		t.Fatal("adopted wrong endpoint")
	}
}

func TestSkydiveRouteTunnel(t *testing.T) {
	for _, failed := range []bool{false, true} {
		name := "opaque"
		if failed {
			name = "broker unavailable"
		}
		t.Run(name, func(t *testing.T) {
			client, server := net.Pipe()
			upstream, remote := net.Pipe()
			defer client.Close()
			defer remote.Close()
			defer upstream.Close()
			deadline := time.Now().Add(4 * time.Second)
			client.SetDeadline(deadline)
			remote.SetDeadline(deadline)
			var targets []string
			var receipts []map[string]any
			p := realtimeProxy{dependencies: realtimeDependencies{
				dial: func(_ context.Context, network, address string) (net.Conn, error) {
					targets = append(targets, network+" "+address)
					if failed {
						return nil, errDotsEgressBroker
					}
					return upstream, nil
				},
				event: func(ev map[string]any) { receipts = append(receipts, ev) },
			}}
			lookup := func(_ context.Context, _, host string) ([]netip.Addr, error) {
				if host == "realtime.chatgpt.com" {
					return []netip.Addr{netip.MustParseAddr("192.0.2.7")}, nil
				}
				return nil, nil
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				defer func() {
					if recover() != nil {
						t.Error("tunnel panicked")
					}
				}()
				defer server.Close()
				p.skydiveConnect(t.Context(), server, lookup)
			}()
			exchange := func(from, to net.Conn, data, want []byte) {
				t.Helper()
				if _, err := from.Write(data); err != nil {
					t.Fatal(err)
				}
				got := make([]byte, len(want))
				if _, err := io.ReadFull(to, got); err != nil || !bytes.Equal(got, want) {
					t.Fatalf("got %x, want %x: %v", got, want, err)
				}
			}
			exchange(client, client, []byte{5, 1, 0}, []byte{5, 0})
			reply := []byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0}
			if failed {
				reply[1] = 1
			}
			exchange(client, client, []byte{5, 1, 0, 1, 192, 0, 2, 7, 1, 187}, reply)
			if !failed {
				request := []byte{0x16, 3, 1, 0, 0xff}
				response := []byte{0x17, 3, 3, 0, 0x80}
				// net.Pipe writes are synchronous, but the tunnel reads
				// each write before forwarding it to the opposite side.
				exchange(client, remote, request, request)
				exchange(remote, client, response, response)
			}
			client.Close()
			remote.Close()
			select {
			case <-done:
			case <-time.After(4 * time.Second):
				t.Fatal("tunnel did not shut down")
			}
			if len(targets) != 1 || targets[0] != "tcp realtime.chatgpt.com:443" {
				t.Fatalf("wrong route %v", targets)
			}
			if failed {
				if len(receipts) != 0 {
					t.Fatal("logged a failed tunnel")
				}
			} else if len(receipts) != 1 || len(receipts[0]) != 2 || receipts[0]["skydive"] != true || receipts[0]["opaque_tunnel_host"] != "realtime.chatgpt.com" {
				t.Fatalf("wrong receipt %v", receipts)
			}
		})
	}
}
