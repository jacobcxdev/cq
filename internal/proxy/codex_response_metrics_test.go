package proxy

import (
	"bytes"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	codex "github.com/jacobcxdev/cq/internal/provider/codex"
)

// Distinct transport reads can share a clock tick on Windows. A real
// interval is required for these tests to observe a generation rate.
type timedCompletionReader struct{ *strings.Reader }

func (r timedCompletionReader) Read(p []byte) (int, error) {
	if int64(r.Len()) == r.Size() {
		time.Sleep(time.Millisecond)
	}
	return r.Reader.Read(p)
}

func TestCodexHTTPResponseMetricsInDiagnostics(t *testing.T) {
	for _, route := range []string{codexResponsesPath, "/v1/messages"} {
		for _, tc := range []struct {
			name         string
			usage        string
			want         *int64
			coalesced    bool
			completionID string
		}{
			{name: "completed", usage: `,"usage":{"input_tokens":4,"output_tokens":20}`, want: new(int64(20))},
			{name: "zero output", usage: `,"usage":{"output_tokens":0}`, want: new(int64(0))},
			{name: "missing output", usage: `,"usage":{"input_tokens":4}`},
			{name: "invalid output", usage: `,"usage":{"output_tokens":-10}`},
			{name: "coalesced events", usage: `,"usage":{"output_tokens":20}`, coalesced: true},
			{name: "unmatched completion", usage: `,"usage":{"output_tokens":20}`, completionID: "different-response"},
		} {
			t.Run(route+"/"+tc.name, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "routes.jsonl")
				diag, err := OpenDiagnosticsWriter(path)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = diag.Close() })
				created := "data: {\"type\":\"response.created\",\"response\":{\"id\":\"private-response\"}}\n\n"
				completionID := tc.completionID
				if completionID == "" {
					completionID = "private-response"
				}
				delta := "data: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\n\n"
				completed := fmt.Sprintf("data: {\"type\":\"response.completed\",\"response\":{\"id\":%q,\"status\":\"completed\",\"service_tier\":\"priority\"%s}}\n\n", completionID, tc.usage)
				var stream io.Reader = io.MultiReader(strings.NewReader(created), strings.NewReader(delta), timedCompletionReader{strings.NewReader(completed)})
				if tc.coalesced {
					stream = strings.NewReader(created + delta + completed)
				}
				server := &Server{
					Config: &Config{ClaudeUpstream: "https://claude.test", CodexUpstream: "https://codex.test", LocalToken: "local-token"},
					CodexTransport: &legacyCodexTokenTransport{
						Selector: &fakeCodexSelector{account: &codex.CodexAccount{AccessToken: "codex-token"}},
						Inner: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
							return &http.Response{
								StatusCode: http.StatusOK,
								Header:     http.Header{"Content-Type": {"text/event-stream"}, "Openai-Processing-Ms": {"12.5"}},
								Body:       io.NopCloser(stream),
							}, nil
						}),
					},
					Diag: diag,
				}
				handler, err := server.handler()
				if err != nil {
					t.Fatal(err)
				}
				body := `{"model":"gpt-5.6-sol","input":[],"service_tier":"fast"}`
				if route == "/v1/messages" {
					body = `{"model":"gpt-5.6-sol","stream":true,"max_tokens":20,"messages":[{"role":"user","content":"hi"}]}`
				}
				request := httptest.NewRequest(http.MethodPost, route, strings.NewReader(body))
				request.Header.Set("Authorization", "Bearer local-token")
				request.Header.Set("Content-Type", "application/json")
				response := httptest.NewRecorder()
				handler.ServeHTTP(response, request)
				if response.Code != http.StatusOK {
					t.Fatalf("status = %d, body = %s", response.Code, response.Body)
				}
				if route == codexResponsesPath && response.Body.String() != created+delta+completed {
					t.Fatal("native response was changed by diagnostics")
				}
				events := readDiagnosticsEvents(t, path)
				if len(events) != 1 {
					t.Fatalf("route events = %d, want 1", len(events))
				}
				event := events[0]
				trace := event.CodexTrace
				requestedTier := "fast"
				if route == "/v1/messages" {
					requestedTier = "unspecified"
				}
				if trace == nil || trace.ID == "" || trace.ID != event.TraceID || trace.RequestedServiceTier != requestedTier ||
					trace.ProxyBeforeUpstream == nil || trace.UpstreamHeaders == nil || trace.UpstreamFirstText == nil ||
					trace.OpenAIProcessing == nil || *trace.OpenAIProcessing != 12.5 {
					t.Fatalf("trace = %+v, want ID %q, request tier %q and measured phases", trace, event.TraceID, requestedTier)
				}
				if tc.completionID == "" && (trace.ResponseServiceTier != "priority" || trace.UpstreamCompletion == nil) {
					t.Fatalf("trace = %+v, want terminal tier and timing even without TPS", trace)
				}
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if bytes.Contains(data, []byte("private-response")) {
					t.Fatal("response ID reached diagnostics")
				}
				if tc.want == nil {
					if event.ResponseMetrics != nil {
						t.Fatalf("metrics without valid output usage = %+v", event.ResponseMetrics)
					}
					return
				}
				checkCodexResponseMetrics(t, event.ResponseMetrics, *tc.want)
			})
		}
	}
}

func TestCodexWebSocketResponseMetricsOnOpenConnection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "routes.jsonl")
	diag, err := OpenDiagnosticsWriter(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = diag.Close() })
	upgrader := websocket.Upgrader{}
	upstream := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		conn, err := upgrader.Upgrade(writer, request, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for index, outputTokens := range []int{21, 35} {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
			if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"private-response"}}`)); err != nil {
				return
			}
			time.Sleep(10 * time.Millisecond)
			completed := fmt.Sprintf(`{"type":"response.completed","response":{"id":"private-response","service_tier":%q,"usage":{"output_tokens":%d}}}`, []string{"priority", "default"}[index], outputTokens)
			if err := conn.WriteMessage(websocket.TextMessage, []byte(completed)); err != nil {
				return
			}
		}
		_, _, _ = conn.ReadMessage()
	}))
	defer upstream.Close()
	server := &Server{
		Config: &Config{ClaudeUpstream: "https://claude.test", CodexUpstream: upstream.URL, LocalToken: "local-token"},
		CodexUpgradeTransport: &legacyCodexTokenTransport{
			Selector: &fakeCodexSelector{account: &codex.CodexAccount{AccessToken: "codex-token"}},
			Inner:    http.DefaultTransport,
		},
		Diag: diag,
	}
	handler, err := server.handler()
	if err != nil {
		t.Fatal(err)
	}
	proxyServer := httptest.NewServer(handler)
	defer proxyServer.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(proxyServer.URL, "http")+legacyCodexResponsesPath, http.Header{"Session_id": {"private-session"}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	for _, tier := range []string{"fast", "flex"} {
		frame := fmt.Sprintf(`{"type":"response.create","model":"gpt-5.6-sol","service_tier":%q,"input":[]}`, tier)
		if err := conn.WriteMessage(websocket.TextMessage, []byte(frame)); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if _, _, err := conn.ReadMessage(); err != nil {
				t.Fatal(err)
			}
		}
	}
	events := waitForDiagnosticsEvents(t, path, 4)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var results []*CodexResponseMetrics
	requests := map[string]string{}
	completed := map[string]string{}
	for _, event := range events {
		if event.RouteKind != "codex_websocket_frame" && event.RouteKind != "codex_websocket_response" {
			continue
		}
		trace := event.CodexTrace
		if trace == nil || trace.ID == "" || trace.ID != event.TraceID {
			t.Fatalf("WebSocket %s trace = %+v, want matching route ID %q", event.RouteKind, trace, event.TraceID)
		}
		if event.RouteKind == "codex_websocket_frame" {
			requests[trace.RequestedServiceTier] = trace.ID
			continue
		}
		if event.SessionKey == "" {
			t.Fatal("response trace missing session correlation")
		}
		results = append(results, event.ResponseMetrics)
		if trace.UpstreamCompletion != nil && trace.ProxyBeforeUpstream != nil {
			completed[trace.ResponseServiceTier] = trace.ID
		}
	}
	if len(results) != 2 {
		t.Fatalf("response traces = %d, want 2 before closing the connection", len(results))
	}
	checkCodexResponseMetrics(t, results[0], 21)
	checkCodexResponseMetrics(t, results[1], 35)
	if requests["fast"] == "" || requests["flex"] == "" || requests["fast"] == requests["flex"] ||
		requests["fast"] != completed["priority"] || requests["flex"] != completed["default"] {
		t.Fatalf("requested tier/trace IDs %v did not correlate with served tier/trace IDs %v", requests, completed)
	}
	if bytes.Contains(data, []byte("private-response")) || bytes.Contains(data, []byte("private-session")) {
		t.Fatal("raw correlation data reached diagnostics")
	}
}

func checkCodexResponseMetrics(t *testing.T, metrics *CodexResponseMetrics, want int64) {
	t.Helper()
	if metrics == nil || metrics.OutputTokens != want || metrics.DurationMS <= 0 ||
		(want > 0 && metrics.OutputTokensPerSecond <= 0) || (want == 0 && metrics.OutputTokensPerSecond != 0) {
		t.Fatalf("response metrics = %+v, want %d output tokens and corresponding rate", metrics, want)
	}
	if tokens := metrics.OutputTokensPerSecond * metrics.DurationMS / 1_000; math.Abs(tokens-float64(want)) > 1e-9 {
		t.Fatalf("response metrics = %+v, rate and duration imply %f output tokens, want %d", metrics, tokens, want)
	}
}
