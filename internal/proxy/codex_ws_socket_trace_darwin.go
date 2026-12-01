package proxy

import (
	"crypto/tls"
	"net"

	"golang.org/x/sys/unix"
)

func snapshotCodexWSSocket(conn websocketRelayConn) *CodexTraceSocket {
	provider, ok := conn.(interface{ NetConn() net.Conn })
	if !ok {
		return nil
	}
	socket := codexWSTCPConn(provider.NetConn())
	if socket == nil {
		return nil
	}
	raw, err := socket.SyscallConn()
	if err != nil {
		return nil
	}
	var info *unix.TCPConnectionInfo
	var sampleErr error
	if err := raw.Control(func(fd uintptr) {
		info, sampleErr = unix.GetsockoptTCPConnectionInfo(int(fd), unix.IPPROTO_TCP, unix.TCP_CONNECTION_INFO)
	}); err != nil || sampleErr != nil {
		return nil
	}
	return &CodexTraceSocket{
		Scope:              "local_tcp_socket",
		BytesReceived:      info.Rxbytes,
		BytesSent:          info.Txbytes,
		BytesRetransmitted: info.Txretransmitbytes,
		RTTMillis:          info.Srtt,
		TCPState:           info.State,
	}
}

func codexWSTCPConn(conn net.Conn) *net.TCPConn {
	for {
		switch wrapped := conn.(type) {
		case *net.TCPConn:
			return wrapped
		case *tls.Conn:
			conn = wrapped.NetConn()
		case *egressBrokerBufferedConn:
			conn = wrapped.Conn
		case *managedEgressConn:
			conn = wrapped.Conn
		default:
			return nil
		}
	}
}
