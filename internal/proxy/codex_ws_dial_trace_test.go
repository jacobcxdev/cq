package proxy

import (
	"context"
	"encoding/base64"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	codex "github.com/jacobcxdev/cq/internal/provider/codex"
)

func TestCodexWSActualHandshakeTrace(t *testing.T) {
	const requestID = "req_12345678901234567890123456789012"
	const edgeID = "9daeb5f17c50e513-TXL"
	upgrader := websocket.Upgrader{}
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/reject" {
			w.Header().Set("X-Request-Id", "invalid-private-secret")
			w.Header().Set("Cf-Ray", "invalid-private-secret")
			http.Error(w, "private-secret", http.StatusForbidden)
			return
		}
		conn, err := upgrader.Upgrade(w, r, http.Header{
			"X-Request-Id": {requestID},
			"Cf-Ray":       {edgeID},
			"Set-Cookie":   {"private-secret"},
		})
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		if r.URL.Path == "/broker-progress" {
			messageType, message, err := conn.ReadMessage()
			if err != nil {
				t.Error(err)
				return
			}
			if err := conn.WriteMessage(messageType, message); err != nil {
				t.Error(err)
			}
		}
	}))
	defer upstream.Close()
	connectProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			t.Errorf("proxy request method = %q", r.Method)
		}
		http.Error(w, "private-secret", http.StatusProxyAuthRequired)
	}))
	defer connectProxy.Close()
	proxyURL, err := url.Parse(connectProxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	upstreamURL := "wss" + strings.TrimPrefix(upstream.URL, "https")
	originAuthority := strings.TrimPrefix(upstream.URL, "https://")
	egress, err := NewCodexEgress("direct")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = egress.Close() })
	const brokerToken = "private-secret"
	broker := NewEgressBroker(egress, brokerToken, func(target string) bool {
		return target == originAuthority
	})
	socket, _ := egressBrokerTestServe(t, broker)
	legacySocket, _ := egressBrokerTestServe(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// An older owner ignores the optional request header.
		r.Header.Del(codexWSEgressTraceHeader)
		broker.ServeHTTP(w, r)
	}))
	brokerFailure, _ := egressBrokerTestServe(t, NewEgressBroker(
		egressBrokerTestDialer(func(ctx context.Context, _, _ string) (net.Conn, error) {
			hooks := httptrace.ContextClientTrace(ctx)
			dnsErr := &net.DNSError{Err: "private-secret", Name: "private.invalid"}
			if hooks != nil {
				hooks.DNSStart(httptrace.DNSStartInfo{Host: "private.invalid"})
				hooks.DNSDone(httptrace.DNSDoneInfo{Err: dnsErr})
			}
			return nil, dnsErr
		}), brokerToken, func(target string) bool { return target == originAuthority }))

	identity := codex.AccountIdentity{AccountID: "account", UserID: "user"}
	resolver := &testExactSecretResolver{materials: map[codex.Revision]codex.CredentialMaterial{
		"revision": testExactCredentialMaterial(identity, "private-secret"),
	}}
	attempt := CandidateAttempt{
		AccountKey: "account", Candidate: codex.CandidateRef{AccountKey: "account", CandidateID: "candidate"},
		Revision: "revision", Source: codex.SourceSystem, Identity: identity, Ordinal: 1,
	}
	for _, test := range []struct {
		name, path, stage, outcome, egress string
		status                             int
		phases                             []string
		setup                              func(*websocket.Dialer)
	}{
		{"healthy", "/success", "upgrade", "success", "direct", 101, []string{"tcp", "tls", "upgrade"}, nil},
		{"rejected upgrade", "/reject", "upgrade", "rejected", "direct", 403, []string{"tcp", "tls", "upgrade"}, nil},
		{"TLS failure", "/success", "tls", "error", "direct", 0, []string{"tcp", "tls"}, func(d *websocket.Dialer) { d.TLSClientConfig = nil }},
		{"DNS failure", "/success", "dns", "error", "custom", 0, []string{"dns"}, func(d *websocket.Dialer) {
			d.NetDialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
				hooks := httptrace.ContextClientTrace(ctx)
				if hooks != nil {
					hooks.DNSStart(httptrace.DNSStartInfo{Host: "private.invalid"})
				}
				dnsErr := &net.DNSError{Err: "private-secret", Name: "private.invalid"}
				if hooks != nil {
					hooks.DNSDone(httptrace.DNSDoneInfo{Err: dnsErr})
				}
				return nil, dnsErr
			}
		}},
		{"proxy CONNECT failure", "/success", "proxy_connect", "error", "http_connect", 0, []string{"tcp", "proxy_connect"}, func(d *websocket.Dialer) {
			d.Proxy = http.ProxyURL(proxyURL)
		}},
		{"broker success", "/broker-progress", "upgrade", "success", "egress_broker", 101, []string{"broker_connect", "tls", "upgrade"}, func(d *websocket.Dialer) {
			d.NetDialContext = NewEgressBrokerClient(socket, brokerToken).DialContext
		}},
		{"broker DNS failure", "/success", "broker_connect", "error", "egress_broker", 0, []string{"broker_connect"}, func(d *websocket.Dialer) {
			d.NetDialContext = NewEgressBrokerClient(brokerFailure, brokerToken).DialContext
		}},
		{"legacy broker", "/success", "upgrade", "success", "egress_broker", 101, []string{"broker_connect", "tls", "upgrade"}, func(d *websocket.Dialer) {
			d.NetDialContext = NewEgressBrokerClient(legacySocket, brokerToken).DialContext
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			executor := NewCodexWebSocketAttemptExecutor(nil, resolver)
			executor.Dialer.Proxy = nil
			executor.Dialer.TLSClientConfig = upstream.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
			if test.setup != nil {
				test.setup(&executor.Dialer)
			}
			path := filepath.Join(t.TempDir(), "trace.jsonl")
			writer, err := OpenDiagnosticsWriter(path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = writer.Close() })
			ctx := withCodexTrace(context.Background(), writer, nil, CodexTraceStart{Transport: "websocket"})
			conn, response, _, _, err := executeCodexWebSocketAttempt(executor, ctx, RouteChoice{AccountKey: "account"}, attempt, upstreamURL+test.path, nil, nil)
			if conn != nil {
				defer conn.Close()
			}
			if (err == nil) != (test.outcome == "success") {
				t.Fatalf("dial response=%v err=%v", response, err)
			}
			events := readCodexTraceEvents(t, path)
			if len(events) != 1 {
				t.Fatalf("expected one actual handshake trace, got %d", len(events))
			}
			record := events[0]
			if record.Phase != "upstream_handshake" || record.Stage != test.stage || record.Outcome != test.outcome ||
				record.UpstreamStatus != test.status || record.Dial == nil || record.Dial.Egress != test.egress {
				t.Fatalf("unexpected handshake trace: event=%+v dial=%+v", record, record.Dial)
			}
			var phases []string
			for _, phase := range record.Dial.Phases {
				phases = append(phases, phase.Stage)
				if phase.StartUS < 0 || phase.DurationUS < 0 {
					t.Fatalf("negative phase timing: %+v", record.Dial)
				}
			}
			if !slices.Equal(phases, test.phases) {
				t.Fatalf("phases = %v, want %v", phases, test.phases)
			}
			if test.outcome == "success" {
				if record.Dial.RequestID != requestID || record.Dial.EdgeID != edgeID || (test.egress != "egress_broker" && record.Dial.AddressFamily != "ipv4") {
					t.Fatalf("handshake identifiers or address family lost: %+v", record.Dial)
				}
			} else if record.Dial.RequestID != "" || record.Dial.EdgeID != "" {
				t.Fatalf("unexpected identifiers: %+v", record.Dial)
			}
			if test.name == "legacy broker" {
				if record.Dial.Broker != nil {
					t.Fatalf("unexpected owner facts from a legacy broker: %+v", record.Dial)
				}
			} else if test.egress == "egress_broker" {
				broker := record.Dial.Broker
				if broker == nil || len(broker.Phases) != 1 {
					t.Fatalf("broker setup facts missing: %+v", broker)
				}
				if test.outcome == "success" {
					if broker.Stage != "tcp" || broker.AddressFamily != "ipv4" || broker.Egress != "direct" {
						t.Fatalf("broker TCP setup facts missing: %+v", broker)
					}
					before, ok := codexWSEgressBytesRead(conn)
					if !ok || before == 0 {
						t.Fatalf("tunnel read count unavailable after TLS and WebSocket handshakes: %d", before)
					}
					if err := conn.WriteMessage(websocket.TextMessage, []byte("echo")); err != nil {
						t.Fatal(err)
					}
					if _, _, err := conn.ReadMessage(); err != nil {
						t.Fatal(err)
					}
					after, ok := codexWSEgressBytesRead(conn)
					if !ok || after <= before {
						t.Fatalf("tunnel bytes did not advance: %d -> %d", before, after)
					}
				} else if broker.Stage != "dns" || broker.Phases[0].Outcome != "error" {
					t.Fatalf("broker DNS failure lost: %+v", broker)
				} else if record.Reason != "dns" || codexTraceErrorReason(codexWSDialResultError(response, err, nil)) != "dns" {
					t.Fatalf("broker DNS failure lost in handshake or terminal reason: %q, %v", record.Reason, err)
				}
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			for _, secret := range []string{"private-secret", "private.invalid", "127.0.0.1"} {
				if strings.Contains(string(data), secret) {
					t.Fatalf("trace leaked %q: %s", secret, data)
				}
			}
		})
	}
}

func TestCodexWSBrokerSetupProjectionRejectsUnsafeMetadata(t *testing.T) {
	const valid = `{"stage":"tcp","egress":"direct","address_family":"ipv4","duration_us":5,"phases":[{"stage":"tcp","start_us":1,"duration_us":4,"outcome":"success"}]}`
	for _, test := range []struct {
		name, body string
		want       bool
	}{
		{"valid", valid, true},
		{"arbitrary stage", strings.ReplaceAll(valid, "tcp", "private.invalid"), false},
		{"arbitrary egress", strings.ReplaceAll(valid, "direct", "/private/secret"), false},
		{"arbitrary peer", strings.ReplaceAll(valid, "ipv4", "192.0.2.1"), false},
		{"invalid duration", strings.ReplaceAll(valid, "4,", "6,"), false},
		{"oversized", valid + strings.Repeat(" ", 4096), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			trace := &codexWSDialTrace{}
			header := http.Header{codexWSEgressTraceHeader: {base64.RawURLEncoding.EncodeToString([]byte(test.body))}}
			trace.recordBrokerSetup(header)
			if (trace.broker != nil) != test.want {
				t.Fatalf("broker metadata accepted=%t, want %t", trace.broker != nil, test.want)
			}
		})
	}
}

func TestCodexWSDialTraceRetainsSelectedLayerWithOverlappingConnects(t *testing.T) {
	recorder := &codexWSDialTrace{start: time.Now(), egress: "direct"}
	hooks := recorder.netTrace()
	hooks.ConnectStart("tcp", "[2001:db8::1]:443")
	hooks.ConnectStart("tcp", "192.0.2.2:443")
	hooks.ConnectDone("tcp", "192.0.2.2:443", nil)
	recorder.gotConn(&net.TCPAddr{IP: net.IPv4(192, 0, 2, 2), Port: 443}, false)
	// Another attempt can start on the losing lane while the chosen socket
	// advances into the upgrade. Its timing must not replace that layer.
	hooks.ConnectStart("tcp", "[2001:db8::3]:443")
	recorder.finish(nil)
	hooks.ConnectDone("tcp", "[2001:db8::1]:443", context.Canceled)
	stage, setup := recorder.snapshot(nil)
	if stage != "upgrade" || setup.AddressFamily != "ipv4" || len(setup.Phases) != 4 {
		t.Fatalf("wrong winning connection: stage=%s setup=%+v", stage, setup)
	}
	for i, outcome := range []string{"incomplete", "success", "success", "incomplete"} {
		if setup.Phases[i].Outcome != outcome {
			t.Fatalf("phase %d=%+v, want outcome %s", i, setup.Phases[i], outcome)
		}
	}
}
