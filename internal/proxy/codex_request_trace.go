package proxy

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync"
	"time"
)

type CodexRequestTrace struct {
	ID                    string   `json:"id"`
	RequestedServiceTier  string   `json:"requested_service_tier"`
	ResponseServiceTier   string   `json:"response_service_tier,omitempty"`
	Outcome               string   `json:"outcome,omitempty"`
	UpstreamAttempts      int      `json:"upstream_attempts,omitempty"`
	ProxyBeforeUpstream   *float64 `json:"proxy_before_upstream_ms,omitempty"`
	BeforeLastAttempt     *float64 `json:"before_last_attempt_ms,omitempty"`
	UpstreamWebSocketDial *float64 `json:"upstream_websocket_dial_ms,omitempty"`
	UpstreamConnection    *float64 `json:"upstream_get_connection_ms,omitempty"`
	ConnectionReused      *bool    `json:"upstream_connection_reused,omitempty"`
	UpstreamHeaders       *float64 `json:"upstream_headers_ms,omitempty"`
	HeadersAfterWrite     *float64 `json:"headers_after_request_write_ms,omitempty"`
	TransportFailure      *float64 `json:"upstream_transport_failure_ms,omitempty"`
	OpenAIProcessing      *float64 `json:"openai_processing_ms,omitempty"`
	UpstreamCreated       *float64 `json:"upstream_response_created_ms,omitempty"`
	UpstreamFirstOutput   *float64 `json:"upstream_first_output_ms,omitempty"`
	UpstreamFirstText     *float64 `json:"upstream_first_text_ms,omitempty"`
	UpstreamCompletion    *float64 `json:"upstream_completion_ms,omitempty"`
	ProxyAfterUpstream    *float64 `json:"proxy_after_upstream_ms,omitempty"`
	ProxyTotal            *float64 `json:"proxy_total_ms,omitempty"`
}

type codexRequestTrace struct {
	mu           sync.Mutex
	received     time.Time
	dispatched   time.Time
	requestWrote time.Time
	terminal     time.Time
	responseID   string
	values       CodexRequestTrace
}

type codexWSRequestDialTraceKey struct{}

func (trace *codexRequestTrace) addWSDialDuration(duration time.Duration) {
	trace.mu.Lock()
	defer trace.mu.Unlock()
	total := float64(duration) / float64(time.Millisecond)
	if trace.values.UpstreamWebSocketDial != nil {
		total += *trace.values.UpstreamWebSocketDial
	}
	trace.values.UpstreamWebSocketDial = &total
}

func newCodexRequestTrace(at time.Time, id string) *codexRequestTrace {
	if id == "" {
		id = newCodexTraceID("trace")
	}
	return &codexRequestTrace{received: at, values: CodexRequestTrace{ID: id, RequestedServiceTier: "unknown"}}
}

func (trace *codexRequestTrace) setRequestedTier(tier string) {
	trace.mu.Lock()
	defer trace.mu.Unlock()
	if tier == "" {
		tier = "unspecified"
	}
	trace.values.RequestedServiceTier = tier
}

func (trace *codexRequestTrace) dispatch(at time.Time) {
	trace.mu.Lock()
	defer trace.mu.Unlock()
	trace.dispatched = at
	trace.requestWrote = time.Time{}
	trace.terminal = time.Time{}
	trace.responseID = ""
	trace.values = CodexRequestTrace{
		ID: trace.values.ID, RequestedServiceTier: trace.values.RequestedServiceTier,
		ProxyBeforeUpstream: trace.values.ProxyBeforeUpstream, UpstreamAttempts: trace.values.UpstreamAttempts + 1,
		UpstreamWebSocketDial: trace.values.UpstreamWebSocketDial,
	}
	if trace.values.ProxyBeforeUpstream == nil {
		trace.values.ProxyBeforeUpstream = codexTraceMilliseconds(trace.received, at)
	}
	if trace.values.UpstreamAttempts > 1 {
		trace.values.BeforeLastAttempt = codexTraceMilliseconds(trace.received, at)
	}
}

func (trace *codexRequestTrace) headers(response *http.Response, at time.Time) {
	trace.mu.Lock()
	defer trace.mu.Unlock()
	trace.values.UpstreamHeaders = codexTraceMilliseconds(trace.dispatched, at)
	trace.values.HeadersAfterWrite = codexTraceMilliseconds(trace.requestWrote, at)
	if values := response.Header.Values("Openai-Processing-Ms"); len(values) == 1 {
		if v, err := strconv.ParseFloat(strings.TrimSpace(values[0]), 64); err == nil && v >= 0 && !math.IsInf(v, 0) {
			trace.values.OpenAIProcessing = &v
		}
	}
}

func (trace *codexRequestTrace) observe(event CodexSSEObservation, at time.Time) {
	trace.mu.Lock()
	defer trace.mu.Unlock()
	responseID := event.ResponseID
	if event.Kind == CodexSSEError {
		responseID = event.diagnosticResponseID
	}
	if !trace.terminal.IsZero() || (trace.responseID != "" && responseID != "" && responseID != trace.responseID) {
		return
	}
	switch event.Kind {
	case CodexSSECreated:
		if len(event.ResponseID) <= codexTurnIDMaxBytes {
			trace.responseID = event.ResponseID
			trace.values.UpstreamCreated = codexTraceMilliseconds(trace.dispatched, at)
		}
	case CodexSSECompleted, CodexSSEError:
		trace.terminal = at
		trace.values.UpstreamCompletion = codexTraceMilliseconds(trace.dispatched, at)
		switch event.Type {
		case "response.completed":
			trace.values.Outcome = "completed"
		case "response.incomplete":
			trace.values.Outcome = "incomplete"
		default:
			trace.values.Outcome = "failed"
		}
	}
	if event.ServiceTier != "" {
		trace.values.ResponseServiceTier = event.ServiceTier
	}
	if event.HasOutputDelta && trace.values.UpstreamFirstOutput == nil {
		trace.values.UpstreamFirstOutput = codexTraceMilliseconds(trace.dispatched, at)
	}
	if event.HasOutputDelta && event.Type == "response.output_text.delta" && trace.values.UpstreamFirstText == nil {
		trace.values.UpstreamFirstText = codexTraceMilliseconds(trace.dispatched, at)
	}
}

func (trace *codexRequestTrace) snapshot(at time.Time, ended bool) *CodexRequestTrace {
	if trace == nil {
		return nil
	}
	trace.mu.Lock()
	defer trace.mu.Unlock()
	values := trace.values
	if ended {
		values.ProxyAfterUpstream = codexTraceMilliseconds(trace.terminal, at)
		values.ProxyTotal = codexTraceMilliseconds(trace.received, at)
	}
	return &values
}

func (trace *codexRequestTrace) hasTerminal() bool {
	trace.mu.Lock()
	defer trace.mu.Unlock()
	return !trace.terminal.IsZero()
}

func (trace *codexRequestTrace) endWithoutResponse(outcome string) {
	trace.mu.Lock()
	defer trace.mu.Unlock()
	if trace.values.Outcome == "" {
		trace.values.Outcome = outcome
	}
}

func codexTraceMilliseconds(start, end time.Time) *float64 {
	if start.IsZero() || end.Before(start) {
		return nil
	}
	return new(float64(end.Sub(start)) / float64(time.Millisecond))
}

func codexRequestTraceFromContext(ctx context.Context) *codexRequestTrace {
	diag, _ := ctx.Value(routeDiagnosticsContextKey{}).(*routeDiagnostics)
	if diag == nil {
		return nil
	}
	return diag.trace
}

func noteCodexRequestTier(ctx context.Context, decoded []byte) {
	if trace := codexRequestTraceFromContext(ctx); trace != nil {
		tier, _ := codexRequestTierAndStream(decoded)
		trace.setRequestedTier(tier)
	}
}

func codexRequestTierAndStream(body []byte) (tier, stream string) {
	type fields struct {
		Tier   json.RawMessage `json:"service_tier"`
		Stream json.RawMessage `json:"stream_id"`
	}
	var request struct {
		fields
		Params fields `json:"params"`
	}
	if json.Unmarshal(body, &request) != nil {
		return "unknown", ""
	}
	if len(request.Tier) == 0 {
		request.Tier = request.Params.Tier
	}
	if len(request.Stream) == 0 {
		request.Stream = request.Params.Stream
	}
	return decodeCodexServiceTier(request.Tier), decodeCodexTraceStream(request.Stream)
}

func decodeCodexServiceTier(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	if len(raw) > 128 {
		return "unknown"
	}
	var tier string
	if json.Unmarshal(raw, &tier) != nil || !safeCodexServiceTier(tier) || tier == "" || tier == "unspecified" {
		return "unknown"
	}
	return tier
}

func safeCodexServiceTier(value string) bool {
	switch value {
	case "", "unspecified", "unknown", "auto", "default", "flex", "scale", "priority", "fast", "ultrafast":
		return true
	default:
		return false
	}
}

func decodeCodexTraceStream(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var stream string
	if len(raw) > 6*256+2 || json.Unmarshal(raw, &stream) != nil || len(stream) == 0 || len(stream) > 256 {
		return "\x00"
	}
	return stream
}

func roundTripCodexWithTrace(transport http.RoundTripper, request *http.Request) (*http.Response, error) {
	trace := codexRequestTraceFromContext(request.Context())
	if trace == nil {
		return transport.RoundTrip(request)
	}
	started := time.Now()
	trace.dispatch(started)
	request = request.WithContext(httptrace.WithClientTrace(request.Context(), &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			at := time.Now()
			trace.mu.Lock()
			defer trace.mu.Unlock()
			if trace.dispatched == started {
				trace.values.UpstreamConnection = codexTraceMilliseconds(started, at)
				trace.values.ConnectionReused = new(info.Reused)
			}
		},
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			at := time.Now()
			trace.mu.Lock()
			defer trace.mu.Unlock()
			if trace.dispatched == started && info.Err == nil {
				trace.requestWrote = at
			}
		},
	}))
	response, err := transport.RoundTrip(request)
	returned := time.Now()
	if response != nil {
		trace.headers(response, returned)
	}
	if err != nil {
		trace.mu.Lock()
		trace.values.TransportFailure = codexTraceMilliseconds(started, returned)
		trace.values.Outcome = "failed"
		trace.mu.Unlock()
	}
	return response, err
}
