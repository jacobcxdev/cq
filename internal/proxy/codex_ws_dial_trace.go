package proxy

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// CodexTraceDial describes a single actual WebSocket handshake. AddressFamily
// refers to the selected TCP hop, which may be an egress proxy.
type CodexTraceDial struct {
	Broker          *CodexTraceBrokerDial `json:"broker,omitempty"`
	Egress          string                `json:"egress,omitempty"`
	AddressFamily   string                `json:"address_family,omitempty"`
	FirstResponseUS *int64                `json:"first_response_us,omitempty"`
	DurationUS      int64                 `json:"duration_us"`
	Phases          []CodexTraceDialPhase `json:"phases,omitempty"`
	RequestID       string                `json:"request_id,omitempty"`
	EdgeID          string                `json:"edge_id,omitempty"`
}

// CodexTraceBrokerDial contains only owner-side setup facts. Timings are
// relative to the broker's dial start, independently of the worker's clock.
type CodexTraceBrokerDial struct {
	Stage         string                `json:"stage"`
	Egress        string                `json:"egress,omitempty"`
	AddressFamily string                `json:"address_family,omitempty"`
	DurationUS    int64                 `json:"duration_us"`
	Phases        []CodexTraceDialPhase `json:"phases,omitempty"`
}

// CodexTraceDialPhase measures an observed step relative to dial start.
type CodexTraceDialPhase struct {
	Stage         string `json:"stage"`
	StartUS       int64  `json:"start_us"`
	DurationUS    int64  `json:"duration_us"`
	Outcome       string `json:"outcome"`
	AddressFamily string `json:"address_family,omitempty"`
}

// Limit the retained timeline of dual-stack connection attempts. A trailing
// incomplete attempt means it was still running when the dial returned.
const codexWSDialMaxTCPAttempts = 8

type codexWSDialPhase struct {
	stage, address, family string
	start, end             time.Time
	outcome                string
}

type codexWSDialTrace struct {
	mu             sync.Mutex
	start, first   time.Time
	end            time.Time
	egress, family string
	phases         []codexWSDialPhase
	tcpAttempts    int
	broker         *CodexTraceBrokerDial
}

type codexWSDialTraceKey struct{}

func withCodexWSDialTrace(ctx context.Context) (context.Context, *codexWSDialTrace) {
	if ctx == nil {
		return ctx, nil
	}
	trace := codexTraceFromContext(ctx)
	if trace == nil || trace.writer == nil {
		return ctx, nil
	}
	dial := &codexWSDialTrace{}
	return context.WithValue(ctx, codexWSDialTraceKey{}, dial), dial
}

func codexWSDialTraceFromContext(ctx context.Context) *codexWSDialTrace {
	if ctx == nil {
		return nil
	}
	trace, _ := ctx.Value(codexWSDialTraceKey{}).(*codexWSDialTrace)
	return trace
}

func (trace *codexWSDialTrace) dial(ctx context.Context, dialer websocket.Dialer, upstreamURL string, headers http.Header) (*websocket.Conn, *http.Response, error) {
	if trace == nil {
		return dialer.DialContext(ctx, upstreamURL, headers)
	}
	trace.start = time.Now()
	trace.egress = "direct"
	if dialer.NetDial != nil || dialer.NetDialContext != nil || dialer.NetDialTLSContext != nil {
		trace.egress = "custom"
	}
	if selectProxy := dialer.Proxy; selectProxy != nil {
		dialer.Proxy = func(request *http.Request) (*url.URL, error) {
			proxy, err := selectProxy(request)
			if proxy != nil {
				switch proxy.Scheme {
				case "http", "https":
					trace.setEgress(proxy.Scheme + "_connect")
				case "socks5", "socks5h":
					trace.setEgress("socks")
				default:
					trace.setEgress("proxy")
				}
			}
			return proxy, err
		}
	}
	waitsForTLS := strings.HasPrefix(upstreamURL, "wss:") && dialer.NetDialTLSContext == nil
	hooks := trace.netTrace()
	hooks.GotConn = func(info httptrace.GotConnInfo) {
		trace.gotConn(info.Conn.RemoteAddr(), waitsForTLS)
	}
	hooks.TLSHandshakeStart = func() {
		trace.begin("tls", "", "")
	}
	hooks.TLSHandshakeDone = func(_ tls.ConnectionState, err error) {
		trace.complete("tls", "", err)
		if err == nil {
			trace.begin("upgrade", "", "")
		}
	}
	hooks.GotFirstResponseByte = trace.firstResponseByte
	ctx = httptrace.WithClientTrace(ctx, hooks)
	conn, response, err := dialer.DialContext(ctx, upstreamURL, headers)
	trace.finish(err)
	return conn, response, err
}

func (trace *codexWSDialTrace) netTrace() *httptrace.ClientTrace {
	return &httptrace.ClientTrace{
		DNSStart: func(httptrace.DNSStartInfo) {
			trace.begin("dns", "", "")
		},
		DNSDone: func(info httptrace.DNSDoneInfo) {
			trace.complete("dns", "", info.Err)
		},
		ConnectStart: func(network, address string) {
			if strings.HasPrefix(network, "tcp") {
				trace.begin("tcp", address, codexWSAddressFamily(address))
			}
		},
		ConnectDone: func(network, address string, err error) {
			if strings.HasPrefix(network, "tcp") {
				trace.connectDone(address, err)
			}
		},
	}
}

func (trace *codexWSDialTrace) begin(stage, address, family string) {
	if trace == nil {
		return
	}
	trace.mu.Lock()
	defer trace.mu.Unlock()
	trace.beginLocked(stage, address, family, time.Now())
}

func (trace *codexWSDialTrace) beginLocked(stage, address, family string, now time.Time) {
	if !trace.end.IsZero() {
		return
	}
	if stage == "tcp" {
		if trace.tcpAttempts == codexWSDialMaxTCPAttempts {
			return
		}
		trace.tcpAttempts++
	}
	trace.phases = append(trace.phases, codexWSDialPhase{stage: stage, address: address, family: family, start: now})
}

func (trace *codexWSDialTrace) complete(stage, address string, err error) {
	if trace == nil {
		return
	}
	trace.mu.Lock()
	defer trace.mu.Unlock()
	trace.completeLocked(stage, address, err, time.Now())
}

func (trace *codexWSDialTrace) completeLocked(stage, address string, err error, now time.Time) {
	if !trace.end.IsZero() {
		return
	}
	for i := range trace.phases {
		phase := &trace.phases[i]
		if phase.stage == stage && phase.address == address && phase.end.IsZero() {
			phase.end = now
			phase.outcome = "success"
			if err != nil {
				phase.outcome = "error"
			}
			return
		}
	}
}

func (trace *codexWSDialTrace) connectDone(address string, err error) {
	trace.mu.Lock()
	defer trace.mu.Unlock()
	now := time.Now()
	trace.completeLocked("tcp", address, err, now)
	if err != nil || !trace.end.IsZero() {
		return
	}
	stage := ""
	switch trace.egress {
	case "http_connect":
		stage = "proxy_connect"
	case "https_connect":
		stage = "proxy_tls"
	case "socks":
		stage = "socks_connect"
	}
	if stage == "" {
		return
	}
	for _, phase := range trace.phases {
		if phase.stage == stage {
			return
		}
	}
	trace.beginLocked(stage, "", "", now)
}

func (trace *codexWSDialTrace) setEgress(egress string) {
	if trace == nil {
		return
	}
	trace.mu.Lock()
	defer trace.mu.Unlock()
	if trace.end.IsZero() {
		trace.egress = egress
	}
}

func (trace *codexWSDialTrace) defaultDirectEgress() {
	if trace == nil {
		return
	}
	trace.mu.Lock()
	defer trace.mu.Unlock()
	if trace.egress == "custom" && trace.end.IsZero() {
		trace.egress = "direct"
	}
}

func (trace *codexWSDialTrace) proxyTLSComplete(err error) {
	if trace == nil {
		return
	}
	trace.mu.Lock()
	defer trace.mu.Unlock()
	now := time.Now()
	trace.completeLocked("proxy_tls", "", err, now)
	if err == nil {
		trace.beginLocked("proxy_connect", "", "", now)
	}
}

func (trace *codexWSDialTrace) gotConn(address net.Addr, waitsForTLS bool) {
	trace.mu.Lock()
	defer trace.mu.Unlock()
	now := time.Now()
	if address != nil {
		trace.family = codexWSAddressFamily(address.String())
	}
	trace.completeLocked("proxy_connect", "", nil, now)
	trace.completeLocked("socks_connect", "", nil, now)
	if len(trace.phases) == 0 {
		trace.beginLocked("transport", "", "", trace.start)
		trace.completeLocked("transport", "", nil, now)
	}
	if !waitsForTLS {
		trace.beginLocked("upgrade", "", "", now)
	}
}

func (trace *codexWSDialTrace) firstResponseByte() {
	trace.mu.Lock()
	defer trace.mu.Unlock()
	if trace.end.IsZero() {
		trace.first = time.Now()
	}
}

func (trace *codexWSDialTrace) finish(err error) {
	trace.mu.Lock()
	defer trace.mu.Unlock()
	now := time.Now()
	if len(trace.phases) == 0 {
		trace.beginLocked("transport", "", "", trace.start)
	}
	last := &trace.phases[trace.lastPhase()]
	if last.end.IsZero() {
		trace.completeLocked(last.stage, last.address, err, now)
	}
	trace.end = now
}

func (trace *codexWSDialTrace) snapshot(response *http.Response) (string, *CodexTraceDial) {
	if trace == nil {
		return "", nil
	}
	// finish sealed the observed timeline. Asynchronous losing TCP attempts
	// may return after DialContext, but their hooks cannot update the snapshot.
	trace.mu.Lock()
	defer trace.mu.Unlock()
	if trace.end.IsZero() {
		return "", nil
	}
	dial := &CodexTraceDial{
		Broker: trace.broker,
		Egress: trace.egress, AddressFamily: trace.family, DurationUS: trace.end.Sub(trace.start).Microseconds(),
		Phases: make([]CodexTraceDialPhase, 0, len(trace.phases)),
	}
	if !trace.first.IsZero() {
		elapsed := trace.first.Sub(trace.start).Microseconds()
		dial.FirstResponseUS = &elapsed
	}
	if response != nil {
		dial.RequestID, dial.EdgeID = codexHandshakeCorrelation(response.Header)
	}
	for _, phase := range trace.phases {
		end, outcome := phase.end, phase.outcome
		if end.IsZero() {
			end, outcome = trace.end, "incomplete"
		}
		dial.Phases = append(dial.Phases, CodexTraceDialPhase{
			Stage: phase.stage, StartUS: phase.start.Sub(trace.start).Microseconds(), DurationUS: end.Sub(phase.start).Microseconds(),
			Outcome: outcome, AddressFamily: phase.family,
		})
	}
	return trace.phases[trace.lastPhase()].stage, dial
}

// A losing dual-stack connect can start or finish after the selected connection
// advanced to TLS. Choose the last setup layer reached, not the last callback.
func (trace *codexWSDialTrace) lastPhase() int {
	last := 0
	for i := 1; i < len(trace.phases); i++ {
		if codexWSDialStageOrder(trace.phases[i].stage) >= codexWSDialStageOrder(trace.phases[last].stage) {
			last = i
		}
	}
	return last
}

func codexWSDialStageOrder(stage string) int {
	switch stage {
	case "wireguard_start":
		return 1
	case "dns":
		return 2
	case "tcp":
		return 3
	case "proxy_tls":
		return 4
	case "proxy_connect", "socks_connect", "broker_connect":
		return 5
	case "tls":
		return 6
	case "upgrade":
		return 7
	default:
		return 0
	}
}

func codexWSAddressFamily(address string) string {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return ""
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return ""
	}
	if ip.Unmap().Is4() {
		return "ipv4"
	}
	return "ipv6"
}
