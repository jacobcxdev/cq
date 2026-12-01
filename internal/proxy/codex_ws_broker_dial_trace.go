package proxy

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptrace"
	"time"
)

const codexWSEgressTraceHeader = "X-Cq-Egress-Dial-Trace"

func dialEgressBrokerOrigin(r *http.Request, dialer EgressDialer, network, target string) (net.Conn, string, error) {
	if values := r.Header.Values(codexWSEgressTraceHeader); network != "tcp" || len(values) != 1 || values[0] != "1" {
		conn, err := dialer.DialContext(r.Context(), network, target)
		return conn, "", err
	}
	trace := &codexWSDialTrace{start: time.Now(), egress: "custom"}
	ctx := context.WithValue(r.Context(), codexWSDialTraceKey{}, trace)
	ctx = httptrace.WithClientTrace(ctx, trace.netTrace())
	conn, err := dialer.DialContext(ctx, network, target)
	if conn != nil && err == nil {
		trace.gotConn(conn.RemoteAddr(), true)
	}
	trace.finish(err)
	stage, setup := trace.snapshot(nil)
	broker := CodexTraceBrokerDial{
		Stage: stage, Egress: setup.Egress, AddressFamily: setup.AddressFamily,
		DurationUS: setup.DurationUS, Phases: setup.Phases,
	}
	if !safeCodexWSBrokerDial(&broker) {
		return conn, "", err
	}
	body, encodeErr := json.Marshal(broker)
	if encodeErr != nil {
		return conn, "", err
	}
	return conn, base64.RawURLEncoding.EncodeToString(body), err
}

func (trace *codexWSDialTrace) recordBrokerSetup(header http.Header) {
	if trace == nil {
		return
	}
	values := header.Values(codexWSEgressTraceHeader)
	if len(values) != 1 || len(values[0]) > 4096 {
		return
	}
	body, err := base64.RawURLEncoding.DecodeString(values[0])
	if err != nil {
		return
	}
	var setup CodexTraceBrokerDial
	if json.Unmarshal(body, &setup) != nil || !safeCodexWSBrokerDial(&setup) {
		return
	}
	trace.mu.Lock()
	defer trace.mu.Unlock()
	trace.broker = &setup
}

func safeCodexWSBrokerDial(setup *CodexTraceBrokerDial) bool {
	switch setup.Egress {
	case "custom", "direct", "http_connect", "https_connect", "socks", "wireguard":
	default:
		return false
	}
	if !safeCodexWSAddressFamily(setup.AddressFamily) || setup.DurationUS < 0 || setup.DurationUS > time.Minute.Microseconds() ||
		len(setup.Phases) == 0 || len(setup.Phases) > codexWSDialMaxTCPAttempts+4 {
		return false
	}
	foundStage := false
	for _, phase := range setup.Phases {
		switch phase.Stage {
		case "transport", "wireguard_start", "dns", "tcp", "proxy_tls", "proxy_connect", "socks_connect":
		default:
			return false
		}
		switch phase.Outcome {
		case "success", "error", "incomplete":
		default:
			return false
		}
		if !safeCodexWSAddressFamily(phase.AddressFamily) || phase.StartUS < 0 || phase.StartUS > setup.DurationUS ||
			phase.DurationUS < 0 || phase.DurationUS > setup.DurationUS-phase.StartUS {
			return false
		}
		foundStage = foundStage || phase.Stage == setup.Stage
	}
	return foundStage
}

func safeCodexWSAddressFamily(family string) bool {
	return family == "" || family == "ipv4" || family == "ipv6"
}

// codexWSEgressBytesRead is the number of bytes returned by the broker tunnel to
// the worker. A direct route may expose TCP counters through socket diagnostics.
func codexWSEgressBytesRead(conn websocketRelayConn) (uint64, bool) {
	ws, ok := conn.(interface{ NetConn() net.Conn })
	if !ok {
		return 0, false
	}
	raw := ws.NetConn()
	if secure, ok := raw.(*tls.Conn); ok {
		raw = secure.NetConn()
	}
	tunnel, ok := raw.(*egressBrokerBufferedConn)
	if !ok || !tunnel.traceReads {
		return 0, false
	}
	return tunnel.bytesRead.Load(), true
}
