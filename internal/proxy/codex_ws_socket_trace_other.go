//go:build !darwin

package proxy

func snapshotCodexWSSocket(websocketRelayConn) *CodexTraceSocket {
	return nil
}
