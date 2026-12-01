package proxy

import (
	"bufio"
	"bytes"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestCodexWSSocketSnapshotTracksTraffic(t *testing.T) {
	upgrader := websocket.Upgrader{}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Error(err)
			return
		}
		kind, payload, err := conn.ReadMessage()
		if err != nil {
			t.Error(err)
			return
		}
		if err := conn.WriteMessage(kind, payload); err != nil {
			t.Error(err)
			return
		}
		// Keep the socket open until the client finishes sampling it.
		_, _, _ = conn.ReadMessage()
	}))
	t.Cleanup(server.Close)

	dialer := websocket.Dialer{
		HandshakeTimeout: 5 * time.Second,
		TLSClientConfig:  server.Client().Transport.(*http.Transport).TLSClientConfig,
		NetDialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
			if err != nil {
				return nil, err
			}
			return &egressBrokerBufferedConn{Conn: conn, reader: bufio.NewReader(conn)}, nil
		},
	}
	conn, _, err := dialer.Dial("wss"+strings.TrimPrefix(server.URL, "https"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := conn.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	before := snapshotCodexWSSocket(conn)
	if before == nil || before.Scope != "local_tcp_socket" || before.TCPState == 0 {
		t.Fatalf("initial socket snapshot = %+v", before)
	}
	payload := bytes.Repeat([]byte("socket diagnostics"), 64)
	if err := conn.WriteMessage(websocket.BinaryMessage, payload); err != nil {
		t.Fatal(err)
	}
	_, reply, err := conn.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(reply, payload) {
		t.Fatal("WebSocket echo changed in transit")
	}
	after := snapshotCodexWSSocket(conn)
	if after == nil ||
		after.BytesReceived < before.BytesReceived+uint64(len(payload)) ||
		after.BytesSent < before.BytesSent+uint64(len(payload)) {
		t.Fatalf("socket counters did not advance after echo: before=%+v after=%+v", before, after)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	if got := snapshotCodexWSSocket(conn); got != nil {
		t.Fatalf("closed socket snapshot = %+v, want nil", got)
	}
}

func TestCodexWSSocketSnapshotUnavailable(t *testing.T) {
	if got := snapshotCodexWSSocket(newBlockingRelayConn()); got != nil {
		t.Fatalf("socket snapshot without a kernel socket = %+v, want nil", got)
	}
}
