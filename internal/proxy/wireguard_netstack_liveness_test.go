package proxy

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/faketime"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/pipe"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv6"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
)

// Connect two real TCP stacks without host sockets. Detaching the peer's link
// silently discards packets, unlike closing its socket, which would send a FIN.
func TestWireGuardNetstackTCPPeerLoss(t *testing.T) {
	for _, test := range []struct {
		name, local, remote string
		pending, quiet      bool
	}{
		{name: "idle", local: "10.18.0.2", remote: "10.18.0.1"},
		{name: "unacknowledged write", local: "10.18.0.2", remote: "10.18.0.1", pending: true},
		{name: "quiet peer acknowledges probes", local: "fd18::2", remote: "fd18::1", quiet: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			clock := faketime.NewManualClock()
			clock.Advance(time.Second)
			clientLink, peerLink := pipe.New("", "", 1420)
			client := wireGuardTCPTestStack(t, clientLink, clock, test.local)
			peer := wireGuardTCPTestStack(t, peerLink, clock, test.remote)
			addr := netip.AddrPortFrom(netip.MustParseAddr(test.remote), 443)
			listener, err := peer.ListenTCPAddrPort(addr)
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			conn, err := client.DialContext(ctx, "tcp", addr.String())
			cancel() // The dial context must not own the established stream.
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			remote, err := listener.Accept()
			if err != nil {
				t.Fatal(err)
			}
			defer remote.Close()

			if test.quiet {
				// Finish processing each probe and its ACK before advancing time.
				// No application bytes flow for longer than the loss budget.
				acks := client.stack.Stats().TCP.ValidSegmentsReceived
				for probe := range 4 {
					before := acks.Value()
					clock.Advance(31 * time.Second)
					peer.stack.Pause()
					peer.stack.Resume()
					client.stack.Pause()
					client.stack.Resume()
					if acks.Value() == before {
						t.Fatalf("no TCP acknowledgement for probe %d", probe+1)
					}
				}
				if _, err := remote.Write([]byte("x")); err != nil {
					t.Fatal(err)
				}
				if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
					t.Fatal(err)
				}
				var data [1]byte
				if _, err := conn.Read(data[:]); err != nil || data[0] != 'x' {
					t.Fatalf("response after a quiet period = %q, %v", data, err)
				}
				return
			}

			peerLink.Attach(nil)
			if test.pending {
				if _, err := conn.Write([]byte("request")); err != nil {
					t.Fatal(err)
				}
			}
			clock.Advance(45 * time.Second)
			timeouts := client.stack.Stats().TCP.EstablishedTimedout
			if timeouts.Value() != 0 {
				t.Fatal("abandoned a transiently unreachable peer too soon")
			}
			clock.Advance(20 * time.Second)
			if timeouts.Value() != 1 {
				t.Fatal("lost TCP peer still retains its connection after 65 seconds")
			}
			if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
				t.Fatal(err)
			}
			var timeout net.Error
			if _, err := conn.Read(make([]byte, 1)); err == nil || (errors.As(err, &timeout) && timeout.Timeout()) {
				t.Fatalf("read did not wake on TCP peer loss: %v", err)
			}
		})
	}
}

func wireGuardTCPTestStack(t *testing.T, link stack.LinkEndpoint, clock tcpip.Clock, ip string) *wireGuardNetstack {
	t.Helper()
	s := stack.New(stack.Options{
		Clock:              clock,
		NetworkProtocols:   []stack.NetworkProtocolFactory{ipv4.NewProtocol, ipv6.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol},
	})
	t.Cleanup(s.Destroy)
	if err := s.CreateNIC(1, link); err != nil {
		t.Fatal(err.String())
	}
	addr, protocol := wireGuardFullAddress(netip.AddrPortFrom(netip.MustParseAddr(ip), 0))
	if err := s.AddProtocolAddress(1, tcpip.ProtocolAddress{Protocol: protocol, AddressWithPrefix: addr.Addr.WithPrefix()}, stack.AddressProperties{}); err != nil {
		t.Fatal(err.String())
	}
	s.SetRouteTable([]tcpip.Route{{Destination: header.IPv4EmptySubnet, NIC: 1}, {Destination: header.IPv6EmptySubnet, NIC: 1}})
	return &wireGuardNetstack{stack: s, life: t.Context()}
}
