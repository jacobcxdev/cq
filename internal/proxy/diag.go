package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jacobcxdev/cq/internal/fsutil"
)

type RouteEvent struct {
	Time                     time.Time `json:"time"`
	TraceID                  string    `json:"trace_id,omitempty"`
	ConnectionID             string    `json:"connection_id,omitempty"`
	Method                   string    `json:"method"`
	Path                     string    `json:"path"`
	Provider                 string    `json:"provider"`
	RouteKind                string    `json:"route_kind,omitempty"`
	Model                    string    `json:"model,omitempty"`
	RequestLineage           string    `json:"request_lineage,omitempty"`
	RequestedReasoningEffort string    `json:"requested_reasoning_effort,omitempty"`
	RequestedModelClass      string    `json:"requested_model_class,omitempty"`
	CompactionPhase          string    `json:"compaction_phase,omitempty"`
	AccountHint              string    `json:"account_hint,omitempty"`
	PinActive                bool      `json:"pin_active,omitempty"`
	Failover                 bool      `json:"failover,omitempty"`
	StatusCode               int       `json:"status_code,omitempty"`
	LatencyMS                int64     `json:"latency_ms,omitempty"`
	Error                    string    `json:"error,omitempty"`
	SessionKey               string    `json:"session_key,omitempty"`
	SessionSource            string    `json:"session_source,omitempty"`
	ThreadKey                string    `json:"thread_key,omitempty"`
	TurnHint                 string    `json:"turn_hint,omitempty"`
	RequestKind              string    `json:"request_kind,omitempty"`
	LeasePhase               string    `json:"lease_phase,omitempty"`
	LeaseGeneration          uint64    `json:"lease_generation,omitempty"`
	Decision                 string    `json:"decision,omitempty"`
	Reason                   string    `json:"reason,omitempty"`
	Bucket                   string    `json:"bucket,omitempty"`
	Continuity               string    `json:"continuity,omitempty"`
	CallerDomain             string    `json:"caller_domain,omitempty"`
	CallerIdentityPresent    *bool     `json:"caller_identity_present,omitempty"`
	CallerContinuityMapped   *bool     `json:"caller_continuity_mapped,omitempty"`
	CallerRoutingMapped      *bool     `json:"caller_routing_mapped,omitempty"`
	CallerIndexEpoch         uint64    `json:"caller_index_epoch,omitempty"`

	// UpstreamStatus is the actual upstream handshake response; StatusCode
	// remains the downstream HTTP status (usually 101 for WebSockets).
	UpstreamStatus int                        `json:"upstream_status,omitempty"`
	UpstreamError  *CodexUpstreamErrorDetails `json:"upstream_error,omitempty"`

	ResponseMetrics *CodexResponseMetrics `json:"response_metrics,omitempty"`
	CodexTrace      *CodexRequestTrace    `json:"codex_trace,omitempty"`
}

type routeDiagnosticsContextKey struct{}
type codexRequestIngressObservationSinkContextKey struct{}

type codexRequestIngressObservationSink func(*routeDiagnostics)

type routeDiagnostics struct {
	mu           sync.Mutex
	accountHint  string
	failover     bool
	traceID      string
	connectionID string
	codex        codexObservationFields

	captureResponseMetrics bool
	responseMetrics        *CodexResponseMetrics
	trace                  *codexRequestTrace
}

type codexObservationFields struct {
	UpstreamHandshakeObserved bool
	UpstreamStatus            int
	UpstreamError             *CodexUpstreamErrorDetails

	SessionKey               string
	SessionSource            string
	ThreadKey                string
	TurnHint                 string
	RequestKind              string
	RequestLineage           string
	RequestedReasoningEffort string
	RequestedModelClass      string
	CompactionPhase          string
	LeasePhase               string
	LeaseGeneration          uint64
	Decision                 string
	Reason                   string
	Bucket                   string
	AccountHint              string
	Continuity               string
	CallerMappingObserved    bool
	CallerDomain             string
	CallerIdentityPresent    bool
	CallerContinuityMapped   bool
	CallerRoutingMapped      bool
	CallerIndexEpoch         uint64
}

func withRouteDiagnostics(ctx context.Context) (context.Context, *routeDiagnostics) {
	diag := &routeDiagnostics{}
	return context.WithValue(ctx, routeDiagnosticsContextKey{}, diag), diag
}

func withCodexRequestIngressObservationSink(ctx context.Context, sink codexRequestIngressObservationSink) context.Context {
	return context.WithValue(ctx, codexRequestIngressObservationSinkContextKey{}, sink)
}

func emitCodexRequestIngressObservation(ctx context.Context) {
	if ctx == nil {
		return
	}
	sink, _ := ctx.Value(codexRequestIngressObservationSinkContextKey{}).(codexRequestIngressObservationSink)
	diagnostics, _ := ctx.Value(routeDiagnosticsContextKey{}).(*routeDiagnostics)
	if sink != nil && diagnostics != nil {
		sink(diagnostics)
	}
}

func noteCodexObservation(ctx context.Context, fields codexObservationFields) {
	if ctx == nil {
		return
	}
	diag, _ := ctx.Value(routeDiagnosticsContextKey{}).(*routeDiagnostics)
	if diag == nil {
		return
	}
	diag.mu.Lock()
	defer diag.mu.Unlock()
	if fields.UpstreamHandshakeObserved {
		diag.codex.UpstreamHandshakeObserved = true
		diag.codex.UpstreamStatus = fields.UpstreamStatus
		diag.codex.UpstreamError = fields.UpstreamError
	}
	if fields.SessionKey != "" {
		diag.codex.SessionKey = fields.SessionKey
		diag.codex.SessionSource = fields.SessionSource
	}
	if fields.ThreadKey != "" {
		diag.codex.ThreadKey = fields.ThreadKey
	}
	if fields.TurnHint != "" {
		diag.codex.TurnHint = fields.TurnHint
	}
	if fields.RequestKind != "" {
		diag.codex.RequestKind = fields.RequestKind
	}
	if fields.RequestLineage != "" {
		diag.codex.RequestLineage = fields.RequestLineage
	}
	if fields.RequestedReasoningEffort != "" {
		diag.codex.RequestedReasoningEffort = fields.RequestedReasoningEffort
	}
	if fields.RequestedModelClass != "" {
		diag.codex.RequestedModelClass = fields.RequestedModelClass
	}
	if fields.CompactionPhase != "" {
		diag.codex.CompactionPhase = fields.CompactionPhase
	}
	if fields.LeasePhase != "" {
		diag.codex.LeasePhase = fields.LeasePhase
	}
	if fields.LeaseGeneration != 0 {
		diag.codex.LeaseGeneration = fields.LeaseGeneration
	}
	if fields.Decision != "" {
		diag.codex.Decision = fields.Decision
	}
	if fields.Reason != "" {
		diag.codex.Reason = fields.Reason
	}
	if fields.Bucket != "" {
		diag.codex.Bucket = fields.Bucket
	}
	if fields.AccountHint != "" {
		diag.accountHint = fields.AccountHint
	}
	if fields.Continuity != "" {
		diag.codex.Continuity = fields.Continuity
	}
	if fields.CallerMappingObserved {
		diag.codex.CallerMappingObserved = true
		diag.codex.CallerDomain = fields.CallerDomain
		diag.codex.CallerIdentityPresent = fields.CallerIdentityPresent
		diag.codex.CallerContinuityMapped = fields.CallerContinuityMapped
		diag.codex.CallerRoutingMapped = fields.CallerRoutingMapped
		diag.codex.CallerIndexEpoch = fields.CallerIndexEpoch
	}
}

func noteRouteAccount(ctx context.Context, accountHint string, failover bool) {
	if ctx == nil {
		return
	}
	diag, _ := ctx.Value(routeDiagnosticsContextKey{}).(*routeDiagnostics)
	if diag == nil {
		return
	}
	diag.mu.Lock()
	defer diag.mu.Unlock()
	if accountHint != "" {
		diag.accountHint = accountHint
	}
	diag.failover = diag.failover || failover
}

func mergeRouteDiagnostics(ctx context.Context, source *routeDiagnostics) {
	if ctx == nil || source == nil {
		return
	}
	source.mu.Lock()
	fields := source.codex
	accountHint := source.accountHint
	failover := source.failover
	traceID := source.traceID
	connectionID := source.connectionID
	source.mu.Unlock()
	noteCodexObservation(ctx, fields)
	noteRouteAccount(ctx, accountHint, failover)
	if destination, _ := ctx.Value(routeDiagnosticsContextKey{}).(*routeDiagnostics); destination != nil {
		destination.mu.Lock()
		destination.traceID = traceID
		destination.connectionID = connectionID
		destination.mu.Unlock()
	}
}

func (d *routeDiagnostics) applyCodexTrace(ctx context.Context) {
	if d == nil {
		return
	}
	traceID, connectionID := codexTraceIDs(ctx)
	d.mu.Lock()
	d.traceID = traceID
	d.connectionID = connectionID
	d.mu.Unlock()
}

func (d *routeDiagnostics) fields() (accountHint string, failover bool) {
	if d == nil {
		return "", false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.accountHint, d.failover
}

func (d *routeDiagnostics) recordResponseMetrics(metrics *CodexResponseMetrics) {
	if d == nil || metrics == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.responseMetrics = metrics
}

func (d *routeDiagnostics) startCodexTrace(start time.Time) {
	d.trace = newCodexRequestTrace(start, d.traceID)
	d.captureResponseMetrics = true
}

func (event *RouteEvent) applyRouteDiagnostics(diag *routeDiagnostics) {
	if event == nil {
		return
	}
	accountHint, failover := diag.fields()
	if accountHint != "" {
		event.AccountHint = accountHint
	}
	if failover {
		event.Failover = true
	}
	if diag == nil {
		return
	}
	diag.mu.Lock()
	codex := diag.codex
	event.TraceID = diag.traceID
	event.ConnectionID = diag.connectionID
	event.ResponseMetrics = diag.responseMetrics
	trace := diag.trace
	diag.mu.Unlock()
	switch event.RouteKind {
	case "codex_websocket_frame", "codex_native_ingress", "codex_compact_ingress":
		event.CodexTrace = trace.snapshot(time.Now(), false)
	default:
		event.CodexTrace = trace.snapshot(time.Now(), true)
	}
	if event.TraceID == "" && event.CodexTrace != nil {
		event.TraceID = event.CodexTrace.ID
	}
	if codex.SessionKey != "" {
		event.SessionKey = codex.SessionKey
		event.SessionSource = codex.SessionSource
	}
	event.UpstreamStatus = codex.UpstreamStatus
	event.UpstreamError = codex.UpstreamError
	event.ThreadKey = codex.ThreadKey
	event.TurnHint = codex.TurnHint
	event.RequestKind = codex.RequestKind
	event.RequestLineage = codex.RequestLineage
	event.RequestedReasoningEffort = codex.RequestedReasoningEffort
	event.RequestedModelClass = codex.RequestedModelClass
	event.CompactionPhase = codex.CompactionPhase
	event.LeasePhase = codex.LeasePhase
	event.LeaseGeneration = codex.LeaseGeneration
	event.Decision = codex.Decision
	event.Reason = codex.Reason
	event.Bucket = codex.Bucket
	event.Continuity = codex.Continuity
	if codex.CallerMappingObserved {
		callerIdentityPresent := codex.CallerIdentityPresent
		callerContinuityMapped := codex.CallerContinuityMapped
		callerRoutingMapped := codex.CallerRoutingMapped
		event.CallerDomain = codex.CallerDomain
		event.CallerIdentityPresent = &callerIdentityPresent
		event.CallerContinuityMapped = &callerContinuityMapped
		event.CallerRoutingMapped = &callerRoutingMapped
		event.CallerIndexEpoch = codex.CallerIndexEpoch
	}
}

func (event *RouteEvent) applySessionCorrelation(headers http.Header) {
	if event == nil || event.SessionKey != "" {
		return
	}
	event.SessionKey, event.SessionSource = sessionCorrelation(headers)
}

func (event *RouteEvent) applyCodexTrace(ctx context.Context) {
	if event == nil {
		return
	}
	event.TraceID, event.ConnectionID = codexTraceIDs(ctx)
	if event.CodexTrace != nil && event.TraceID != "" {
		event.CodexTrace.ID = event.TraceID
	}
}

func redactedAccountHint(prefix string, identifiers ...string) string {
	for _, identifier := range identifiers {
		if identifier == "" {
			continue
		}
		sum := sha256.Sum256([]byte(identifier))
		return prefix + ":" + hex.EncodeToString(sum[:])[:12]
	}
	return ""
}

// sessionCorrelation derives a stable, non-secret session key and source label
// from request headers. It never exposes raw header values; all keys are
// truncated SHA-256 hashes. Authorization, cookies, API keys, local proxy
// tokens, emails, and account UUIDs are never used.
//
// Priority:
//  1. X-Claude-Code-Session-Id  → "claude-session:<12 hex>"  source "x-claude-code-session-id"
//  2. session_id / Session_id   → "codex-session:<12 hex>"   source "session_id"
//  3. X-Codex-Window-Id         → "codex-window:<12 hex>"    source "x-codex-window-id"
//  4. stable non-secret headers → "unknown-client:<12 hex>"  source "unknown-client"
//  5. nothing                   → ""                          source "none"
func sessionCorrelation(headers http.Header) (key string, source string) {
	return headerSessionCorrelation(headers, true)
}

func payloadSessionCorrelation(headers http.Header, body []byte) (key string, source string) {
	if key, source := headerSessionCorrelation(headers, false); key != "" {
		return key, source
	}
	if key, source := bodySessionCorrelation(body); key != "" {
		return key, source
	}
	return headerSessionCorrelation(headers, true)
}

func headerSessionCorrelation(headers http.Header, includeUnknownClient bool) (key string, source string) {
	// 1. Claude Code session ID
	if v := headers.Get("X-Claude-Code-Session-Id"); v != "" {
		return hashPrefix("claude-session", v), "x-claude-code-session-id"
	}

	// 2. Codex session_id — http.CanonicalHeaderKey("session_id") = "Session_id".
	// Both spellings canonicalize to "Session_id", so one .Get is sufficient.
	if v := headers.Get("Session_id"); v != "" {
		return hashPrefix("codex-session", v), "session_id"
	}

	// 3. Codex window ID
	if v := headers.Get("X-Codex-Window-Id"); v != "" {
		return hashPrefix("codex-window", v), "x-codex-window-id"
	}

	if !includeUnknownClient {
		return "", "none"
	}

	// 4. Stable non-secret client fingerprint from User-Agent + known safe headers.
	//    Deliberately excludes Authorization, Cookie, x-api-key, local token values.
	var parts []string
	if ua := headers.Get("User-Agent"); ua != "" {
		parts = append(parts, ua)
	}
	for _, safe := range []string{"X-Stainless-Runtime", "X-Stainless-Runtime-Version", "X-Stainless-Lang"} {
		if v := headers.Get(safe); v != "" {
			parts = append(parts, safe+"="+v)
		}
	}
	if len(parts) > 0 {
		combined := strings.Join(parts, "|")
		return hashPrefix("unknown-client", combined), "unknown-client"
	}

	return "", "none"
}

func bodySessionCorrelation(body []byte) (key string, source string) {
	var value any
	if err := json.Unmarshal(body, &value); err != nil {
		return "", "none"
	}
	for _, field := range []string{"conversation_id", "thread_id", "session_id", "response_id", "previous_response_id", "parent_response_id"} {
		if v := findStringField(value, field); v != "" {
			return hashPrefix("body-session", field+":"+v), "body:" + field
		}
	}
	return "", "none"
}

func findStringField(value any, field string) string {
	switch v := value.(type) {
	case map[string]any:
		if raw, ok := v[field]; ok {
			if s, ok := raw.(string); ok && s != "" {
				return s
			}
		}
		keys := make([]string, 0, len(v))
		for key := range v {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			if key == field {
				continue
			}
			if s := findStringField(v[key], field); s != "" {
				return s
			}
		}
	case []any:
		for _, child := range v {
			if s := findStringField(child, field); s != "" {
				return s
			}
		}
	}
	return ""
}

func codexWebSocketFrameCorrelation(headers http.Header, frame []byte) (key string, source string, signal string) {
	if key, source := headerSessionCorrelation(headers, false); key != "" {
		return key, source, codexWebSocketFrameSignal(frame)
	}
	if key, source := codexWebSocketFrameSession(frame); key != "" {
		return key, source, codexWebSocketFrameSignal(frame)
	}
	key, source = headerSessionCorrelation(headers, true)
	return key, source, codexWebSocketFrameSignal(frame)
}

func codexWebSocketFrameSession(frame []byte) (key string, source string) {
	var value any
	if err := json.Unmarshal(frame, &value); err != nil {
		return "", "none"
	}
	for _, field := range []string{"thread_id", "conversation_id", "session_id", "response_id", "previous_response_id", "parent_response_id"} {
		if v := findStringField(value, field); v != "" {
			return hashPrefix("ws-session", field+":"+v), "ws:" + field
		}
	}
	return "", "none"
}

func codexWebSocketFrameSignal(frame []byte) string {
	var payload struct {
		Method string `json:"method"`
		Params any    `json:"params"`
	}
	if err := json.Unmarshal(frame, &payload); err != nil {
		return "unknown"
	}
	method := strings.ToLower(payload.Method)
	switch {
	case strings.Contains(method, "compact"):
		return "compact_transition"
	case strings.Contains(method, "clear") || strings.Contains(method, "reset"):
		return "clear_transition"
	case method == "thread/start" || strings.Contains(method, "start"):
		return "new_session"
	case findStringField(payload.Params, "previous_response_id") != "" || findStringField(payload.Params, "parent_response_id") != "":
		return "continuation"
	case countMessages(payload.Params) >= 10:
		return "long_session"
	default:
		return "unknown"
	}
}

func countMessages(value any) int {
	switch v := value.(type) {
	case map[string]any:
		if raw, ok := v["messages"]; ok {
			if messages, ok := raw.([]any); ok {
				return len(messages)
			}
		}
		if raw, ok := v["input"]; ok {
			if messages, ok := raw.([]any); ok {
				return len(messages)
			}
		}
		maxCount := 0
		for _, child := range v {
			if count := countMessages(child); count > maxCount {
				maxCount = count
			}
		}
		return maxCount
	case []any:
		maxCount := 0
		for _, child := range v {
			if count := countMessages(child); count > maxCount {
				maxCount = count
			}
		}
		return maxCount
	default:
		return 0
	}
}

func hashPrefix(prefix, value string) string {
	sum := sha256.Sum256([]byte(value))
	return prefix + ":" + hex.EncodeToString(sum[:])[:12]
}

// PayloadEvent is a single payload diagnostics log entry. It records request
// and response bodies or WebSocket frames when payload diagnostics are
// explicitly enabled. Large streaming responses contain a bounded prefix and
// set Truncated. Credential-bearing headers are excluded.
type PayloadEvent struct {
	Time          time.Time       `json:"time"`
	EventType     string          `json:"event_type,omitempty"`
	TraceID       string          `json:"trace_id,omitempty"`
	ConnectionID  string          `json:"connection_id,omitempty"`
	Transport     string          `json:"transport,omitempty"`
	Direction     string          `json:"direction,omitempty"`
	Method        string          `json:"method"`
	Path          string          `json:"path"`
	Provider      string          `json:"provider"`
	RouteKind     string          `json:"route_kind,omitempty"`
	Model         string          `json:"model,omitempty"`
	ClientKind    string          `json:"client_kind,omitempty"`
	SessionKey    string          `json:"session_key,omitempty"`
	SessionSource string          `json:"session_source,omitempty"`
	ThreadKey     string          `json:"thread_key,omitempty"`
	SessionSignal string          `json:"session_signal,omitempty"`
	FrameIndex    int             `json:"frame_index,omitempty"`
	FrameType     string          `json:"frame_type,omitempty"`
	Attempt       int             `json:"attempt,omitempty"`
	AccountHint   string          `json:"account_hint,omitempty"`
	StatusCode    int             `json:"status_code,omitempty"`
	Headers       http.Header     `json:"headers,omitempty"`
	Complete      bool            `json:"complete"`
	Truncated     bool            `json:"truncated,omitempty"`
	BodyBytes     int             `json:"body_bytes"`
	BodyEncoding  string          `json:"body_encoding,omitempty"`
	Body          json.RawMessage `json:"body,omitempty"`
}

// encodeBody returns raw as an embedded JSON value if it is valid JSON,
// or as a JSON string otherwise. This keeps the payload log valid JSONL
// regardless of whether the request body was JSON or binary.
func encodeBody(raw []byte) json.RawMessage {
	if json.Valid(raw) {
		return json.RawMessage(raw)
	}
	encoded, err := json.Marshal(string(raw))
	if err != nil {
		return json.RawMessage(`""`)
	}
	return json.RawMessage(encoded)
}

// jsonlWriter is a low-level JSONL file writer with a mutex for concurrent safety.
type jsonlWriter struct {
	mu       sync.Mutex
	file     fsutil.DurableFile
	path     string
	size     int64
	maxBytes int64
	retained int
	writeErr error
}

const (
	defaultDiagnosticsMaxBytes = 64 << 20
	defaultDiagnosticsRetained = 4
)

// DiagnosticsLogPaths returns retained JSONL files in chronological order.
func DiagnosticsLogPaths(path string) []string {
	paths := make([]string, 0, defaultDiagnosticsRetained+1)
	for index := defaultDiagnosticsRetained; index >= 1; index-- {
		paths = append(paths, fmt.Sprintf("%s.%d", path, index))
	}
	return append(paths, path)
}

func openJSONLWriter(path string) (*jsonlWriter, error) {
	return openJSONLWriterWithLimits(path, defaultDiagnosticsMaxBytes, defaultDiagnosticsRetained)
}

func openJSONLWriterWithLimits(path string, maxBytes int64, retained int) (*jsonlWriter, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return &jsonlWriter{file: f, path: path, size: info.Size(), maxBytes: maxBytes, retained: retained}, nil
}

func (w *jsonlWriter) encode(v any) error {
	return w.encodeInternal(v, false)
}

func (w *jsonlWriter) encodeAndSync(v any) error {
	return w.encodeInternal(v, true)
}

func (w *jsonlWriter) encodeInternal(v any, syncWrite bool) error {
	encoded, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if w.maxBytes > 0 && int64(len(encoded))+1 > w.maxBytes {
		encoded, err = boundedDiagnosticsRecord(v, encoded, w.maxBytes-1)
		if err != nil {
			return err
		}
	}
	encoded = append(encoded, '\n')
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		return w.writeErr
	}
	if w.maxBytes > 0 && w.size > 0 && w.size+int64(len(encoded)) > w.maxBytes {
		if err := w.rotateLocked(); err != nil {
			return err
		}
	}
	n, err := w.file.Write(encoded)
	w.size += int64(n)
	if err != nil {
		return err
	}
	if n != len(encoded) {
		return io.ErrShortWrite
	}
	if syncWrite {
		return w.file.Sync()
	}
	return nil
}

// Keep payload identity and original byte count when the body exceeds the
// retained-file budget. A prefix is an encoded fragment, never a complete JSON
// body; its encoding and truncation flags make that distinction explicit.
func boundedDiagnosticsRecord(value any, encoded []byte, limit int64) ([]byte, error) {
	if event, ok := value.(PayloadEvent); ok {
		event.Truncated = true
		event.Complete = false
		event.BodyEncoding = "json-prefix"
		prefix := event.Body
		return fitDiagnosticsPrefix(prefix, limit, func(prefix []byte) ([]byte, error) {
			event.Body, _ = json.Marshal(string(prefix))
			return json.Marshal(event)
		})
	}
	marker := map[string]any{"event_type": "diagnostics_record_truncated", "truncated": true, "record_bytes": len(encoded)}
	var original map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &original); err == nil {
		for _, name := range []string{"time", "trace_id", "connection_id", "session_key", "thread_key", "sequence", "transport"} {
			if value, ok := original[name]; ok {
				marker[name] = value
			}
		}
		if value, ok := original["event_type"]; ok {
			marker["original_event_type"] = value
		}
	}
	return fitDiagnosticsPrefix(encoded, limit, func(prefix []byte) ([]byte, error) {
		marker["record_prefix"] = string(prefix)
		return json.Marshal(marker)
	})
}

func fitDiagnosticsPrefix(prefix []byte, limit int64, encode func([]byte) ([]byte, error)) ([]byte, error) {
	// Diagnostic capture already uses a 64 KiB prefix for Codex. Apply the same
	// maximum to exceptional oversized records from other paths.
	low, high := 0, min(len(prefix), 64<<10)
	best, err := encode(nil)
	if err != nil {
		return nil, err
	}
	if int64(len(best)) > limit {
		return nil, errors.New("diagnostics record metadata exceeds file limit")
	}
	for low <= high {
		middle := low + (high-low)/2
		candidate, err := encode(prefix[:middle])
		if err != nil {
			return nil, err
		}
		if int64(len(candidate)) <= limit {
			best = candidate
			low = middle + 1
		} else {
			high = middle - 1
		}
	}
	return best, nil
}

func (w *jsonlWriter) rotateLocked() error {
	if w == nil || w.file == nil || w.path == "" {
		return nil
	}
	file := w.file
	w.file = nil
	if err := errors.Join(file.Sync(), file.Close()); err != nil {
		w.writeErr = err
		return err
	}
	if w.retained > 0 {
		if err := os.Remove(fmt.Sprintf("%s.%d", w.path, w.retained)); err != nil && !os.IsNotExist(err) {
			return errors.Join(err, w.reopenLocked())
		}
		for index := w.retained - 1; index >= 1; index-- {
			from := fmt.Sprintf("%s.%d", w.path, index)
			to := fmt.Sprintf("%s.%d", w.path, index+1)
			if err := os.Rename(from, to); err != nil && !os.IsNotExist(err) {
				return errors.Join(err, w.reopenLocked())
			}
		}
		if err := os.Rename(w.path, w.path+".1"); err != nil && !os.IsNotExist(err) {
			return errors.Join(err, w.reopenLocked())
		}
	} else if err := os.Remove(w.path); err != nil && !os.IsNotExist(err) {
		return errors.Join(err, w.reopenLocked())
	}
	return w.reopenLocked()
}

func (w *jsonlWriter) reopenLocked() (result error) {
	defer func() { w.writeErr = result }()
	file, err := os.OpenFile(w.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return err
	}
	w.file = file
	w.size = info.Size()
	return nil
}

func (w *jsonlWriter) close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	err := w.writeErr
	w.writeErr = nil
	if w.file == nil {
		return err
	}
	file := w.file
	w.file = nil
	// Close alone does not flush the kernel's dirty pages. Keep shutdown and
	// concurrent writes serialised until the final sync and close both finish.
	err = errors.Join(err, file.Sync(), file.Close())
	if w.path != "" {
		// Persist file creation and retained-file renames at clean shutdown too.
		err = errors.Join(err, (fsutil.OSFileSystem{}).SyncDir(filepath.Dir(w.path)))
	}
	return err
}

// DiagnosticsWriter writes RouteEvents to a JSONL file.
type DiagnosticsWriter struct {
	w      *jsonlWriter
	canary atomic.Pointer[CodexCanaryRecorder]
}

var ErrUnsafeCodexDiagnostics = errors.New("unsafe Codex diagnostics event")

const (
	codexDiagnosticsModelGPT       = "model_family_gpt"
	codexDiagnosticsModelCodex     = "model_family_codex"
	codexDiagnosticsModelReasoning = "model_family_reasoning"
	codexDiagnosticsModelUnknown   = "model_family_unknown"

	codexRequestedModelClassSol     = "gpt_5_6_sol"
	codexRequestedModelClassTerra   = "gpt_5_6_terra"
	codexRequestedModelClassLuna    = "gpt_5_6_luna"
	codexRequestedModelClassOther   = "other"
	codexRequestedModelClassUnknown = "unknown"

	codexDiagnosticsBucketBase        = "capacity_base"
	codexDiagnosticsBucketModelScoped = "capacity_model_scoped"
	codexDiagnosticsBucketUnknown     = "capacity_unknown"
)

// projectCodexDiagnostics removes caller-controlled model and capacity-bucket
// bytes before a Codex route event reaches the diagnostics writer. The writer
// deliberately does not call this helper: callers must project trusted runtime
// observations explicitly, while a direct writer bypass remains fail closed.
func projectCodexDiagnostics(event RouteEvent) RouteEvent {
	if event.Provider != "codex" {
		return event
	}
	event.Model = projectCodexDiagnosticsModel(event.Model)
	event.RequestedModelClass = projectCodexRequestedModelClass(event.RequestedModelClass)
	event.Bucket = projectCodexDiagnosticsBucket(event.Bucket)
	return event
}

func projectCodexRequestedModelClass(value string) string {
	switch value {
	case codexRequestedModelClassSol, "gpt-5.6-sol":
		return codexRequestedModelClassSol
	case codexRequestedModelClassTerra, "gpt-5.6-terra":
		return codexRequestedModelClassTerra
	case codexRequestedModelClassLuna, "gpt-5.6-luna":
		return codexRequestedModelClassLuna
	case codexRequestedModelClassOther:
		return codexRequestedModelClassOther
	case "":
		return ""
	case codexRequestedModelClassUnknown:
		return codexRequestedModelClassUnknown
	default:
		return codexRequestedModelClassOther
	}
}

func projectCodexDiagnosticsModel(value string) string {
	switch value {
	case "":
		return ""
	case codexDiagnosticsModelGPT,
		codexDiagnosticsModelCodex,
		codexDiagnosticsModelReasoning,
		codexDiagnosticsModelUnknown:
		return value
	}
	if strings.HasPrefix(value, "gpt-") {
		return codexDiagnosticsModelGPT
	}
	if strings.HasPrefix(value, "codex-") {
		return codexDiagnosticsModelCodex
	}
	for _, prefix := range []string{"o1", "o3", "o4"} {
		if value == prefix || strings.HasPrefix(value, prefix+"-") {
			return codexDiagnosticsModelReasoning
		}
	}
	return codexDiagnosticsModelUnknown
}

func projectCodexDiagnosticsBucket(value string) string {
	switch value {
	case "":
		return ""
	case codexDiagnosticsBucketBase,
		codexDiagnosticsBucketModelScoped,
		codexDiagnosticsBucketUnknown:
		return value
	case string(CapacityBucketBase):
		return codexDiagnosticsBucketBase
	}
	if strings.HasPrefix(value, capacityBucketModelPrefix) {
		return codexDiagnosticsBucketModelScoped
	}
	return codexDiagnosticsBucketUnknown
}

func OpenDiagnosticsWriter(path string) (*DiagnosticsWriter, error) {
	jw, err := openJSONLWriter(path)
	if err != nil {
		return nil, err
	}
	return &DiagnosticsWriter{w: jw}, nil
}

// SetCodexCanary attaches the active canary recorder to the final diagnostics
// output boundary. The writer retains no event values when validation fails.
func (w *DiagnosticsWriter) SetCodexCanary(recorder *CodexCanaryRecorder) {
	if w == nil {
		return
	}
	w.canary.Store(recorder)
}

func (w *DiagnosticsWriter) codexCanary() *CodexCanaryRecorder {
	if w == nil {
		return nil
	}
	return w.canary.Load()
}

func (w *DiagnosticsWriter) Write(event RouteEvent) error {
	if w == nil || w.w == nil {
		return nil
	}
	if err := rejectUnsafeCodexDiagnostics(event, w.canary.Load()); err != nil {
		return err
	}
	if event.StatusCode >= 500 {
		return w.w.encodeAndSync(event)
	}
	return w.w.encode(event)
}

// WriteTrace appends one causal Codex lifecycle event.
func (w *DiagnosticsWriter) WriteTrace(event CodexTraceEvent) error {
	if w == nil || w.w == nil {
		return nil
	}
	if !safeCodexUpstreamErrorDetails(event.UpstreamError) {
		return ErrUnsafeCodexDiagnostics
	}
	return w.w.encode(event)
}

func rejectUnsafeCodexDiagnostics(event RouteEvent, recorder *CodexCanaryRecorder) error {
	if event.Provider != "codex" || safeCodexRouteEvent(event) {
		return nil
	}
	if recorder != nil {
		if err := recorder.RecordSecretLeak(); err != nil {
			return errors.Join(ErrUnsafeCodexDiagnostics, errors.New("record Codex canary leak counter"))
		}
	}
	return ErrUnsafeCodexDiagnostics
}

func safeCodexRouteEvent(event RouteEvent) bool {
	return safeCodexUpstreamErrorDetails(event.UpstreamError) &&
		safeCodexTraceIdentifier(event.TraceID, "trace") &&
		safeCodexTraceIdentifier(event.ConnectionID, "connection") &&
		safeCodexDiagnosticsMethod(event.Method) &&
		safeCodexRouteKind(event.RouteKind) &&
		safeCodexAccountHint(event.AccountHint) &&
		safeCodexSessionCorrelation(event.SessionKey, event.SessionSource) &&
		safeHashedHint(event.ThreadKey, "codex-thread") &&
		safeHashedHint(event.TurnHint, "turn") &&
		safeCodexRequestKind(event.RequestKind) &&
		safeCodexRequestLineage(event.RequestLineage) &&
		safeCodexRequestedReasoningEffort(event.RequestedReasoningEffort) &&
		safeCodexRequestedModelClass(event.RequestedModelClass) &&
		safeCodexCompactionPhase(event.CompactionPhase) &&
		safeCodexLeasePhase(event.LeasePhase) &&
		safeCodexDecision(event.Decision) &&
		safeCodexReason(event.Reason) &&
		safeCodexBucket(event.Bucket) &&
		safeCodexContinuity(event.Continuity) &&
		safeCodexCallerDomain(event.CallerDomain) &&
		safeCodexDiagnosticsError(event.Error) &&
		safeCodexModel(event.Model) &&
		safeCodexDiagnosticsPath(event.Path) &&
		safeCodexTrace(event.CodexTrace)
}

func safeCodexTrace(trace *CodexRequestTrace) bool {
	if trace == nil {
		return true
	}
	if trace.ID == "" || !safeCodexTraceIdentifier(trace.ID, "trace") || !safeCodexServiceTier(trace.RequestedServiceTier) || !safeCodexServiceTier(trace.ResponseServiceTier) {
		return false
	}
	switch trace.Outcome {
	case "", "completed", "incomplete", "failed", "disconnected":
		return true
	default:
		return false
	}
}

func safeCodexTraceIdentifier(value, prefix string) bool {
	if value == "" {
		return true
	}
	wantPrefix := prefix + ":"
	if !strings.HasPrefix(value, wantPrefix) || len(value) != len(wantPrefix)+32 {
		return false
	}
	for _, char := range value[len(wantPrefix):] {
		if (char < '0' || char > '9') && (char < 'a' || char > 'f') {
			return false
		}
	}
	return true
}

func safeCodexDiagnosticsMethod(value string) bool {
	switch value {
	case "", http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions, http.MethodHead:
		return true
	default:
		return false
	}
}

func safeCodexRouteKind(value string) bool {
	switch value {
	case "", "anthropic_count_tokens", "anthropic_messages", "codex_app_server", "codex_compact", "codex_compact_ingress", "codex_images", "codex_legacy_websocket", "codex_live_call", "codex_live_sideband", "codex_native", "codex_native_ingress", "codex_search", "codex_websocket_broker", "codex_websocket_frame", "codex_websocket_response", "openai_unsupported":
		return true
	default:
		return false
	}
}

func safeCodexAccountHint(value string) bool {
	return value == "" || safeHashedHint(value, "codex")
}

func safeCodexSessionCorrelation(key, source string) bool {
	if key == "" {
		return source == "" || source == "none"
	}
	switch source {
	case "x-claude-code-session-id":
		return safeHashedHint(key, "claude-session")
	case "session_id":
		return safeHashedHint(key, "codex-session")
	case "metadata:session_id":
		return safeHashedHint(key, "codex-session")
	case "x-codex-window-id":
		return safeHashedHint(key, "codex-window")
	case "unknown-client":
		return safeHashedHint(key, "unknown-client")
	case "body:conversation_id", "body:thread_id", "body:session_id", "body:response_id", "body:previous_response_id", "body:parent_response_id":
		return safeHashedHint(key, "body-session")
	default:
		return false
	}
}

func safeCodexRequestKind(value string) bool {
	switch value {
	case "", string(CodexRequestTurn), string(CodexRequestPrewarm), string(CodexRequestCompaction), string(CodexRequestMemory):
		return true
	default:
		return false
	}
}

func safeCodexRequestLineage(value string) bool {
	switch value {
	case "", codexRequestLineagePreviousResponseIDAbsent, codexRequestLineagePreviousResponseIDPresent, codexRequestLineageUnknown:
		return true
	default:
		return false
	}
}

func safeCodexRequestedReasoningEffort(value string) bool {
	switch value {
	case "", "none", "minimal", "low", "medium", "high", "xhigh", "max", "ultra", codexRequestedReasoningEffortUnspecified, codexRequestedReasoningEffortUnknown:
		return true
	default:
		return false
	}
}

func safeCodexRequestedModelClass(value string) bool {
	switch value {
	case "", codexRequestedModelClassSol, codexRequestedModelClassTerra, codexRequestedModelClassLuna, codexRequestedModelClassOther, codexRequestedModelClassUnknown:
		return true
	default:
		return false
	}
}

func safeCodexCompactionPhase(value string) bool {
	switch value {
	case "", string(CodexCompactionStandalone), string(CodexCompactionPreTurn), string(CodexCompactionMidTurn), "not_applicable", "unknown":
		return true
	default:
		return false
	}
}

func safeCodexLeasePhase(value string) bool {
	switch value {
	case "", "reserving", "provisional", "bound_active", "continuation_pending", "bound_quiescent", "orphaned", "superseded", "expired", "failed_unadmitted":
		return true
	default:
		return false
	}
}

func safeCodexDecision(value string) bool {
	switch value {
	case "", "affinity_reuse", "broker_failed", "fairness_select", "terminal_default", "plan_failed", "session_failed", "shadow_unknown", "shadow_parsed", "shadow_rejected", "shadow_selected", "shadow_continuity_error", "shadow_admitted", "shadow_sampling_complete", "shadow_unadmitted":
		return true
	default:
		return false
	}
}

func safeCodexReason(value string) bool {
	if safeCodexRequestFailureReason(CodexRequestFailureReason(value)) != CodexRequestFailureUnknown || value == string(CodexRequestFailureUnknown) {
		return true
	}
	switch value {
	case "", "request_decode", "metadata_parse", "turn_identity_missing", "response_event_invalid", "response_event_malformed", "response_event_unknown", "stale_turn", "concurrent_turn", "continuity", "lease_error", "lease_transition", "stale_generation", "upstream_rejected", "unadmitted_end", "upstream_closed", "upstream_outcome_indeterminate", "message_too_big", "invalid_frame", "downstream_read_failed", "response_unavailable", "cancelled", "deadline", "timeout", "dns", "connect", "connection_refused", "connection_reset", "broken_pipe", "server_closed_idle", "unexpected_eof", "eof", "tls", "protocol", "unknown":
		return true
	}
	if suffix, ok := strings.CutPrefix(value, "candidate_attempt_"); ok {
		return safePositiveDecimal(suffix, 10)
	}
	return false
}

func safeCodexBucket(value string) bool {
	switch value {
	case "", codexDiagnosticsBucketBase, codexDiagnosticsBucketModelScoped, codexDiagnosticsBucketUnknown:
		return true
	default:
		return false
	}
}

func safeCodexContinuity(value string) bool {
	switch value {
	case "", "fail_closed_if_enforced", "pinned":
		return true
	default:
		return false
	}
}

func safeCodexCallerDomain(value string) bool {
	switch NormalCallerDomain(value) {
	case "", NormalCallerLocal, NormalCallerClaude, NormalCallerCodex:
		return true
	default:
		return false
	}
}

func safeCodexDiagnosticsError(value string) bool {
	if value == "" {
		return true
	}
	errType, code, hasCode := strings.Cut(value, ":")
	switch errType {
	case "api_error", "authentication_error", "internal_error", "invalid_request_error":
	default:
		return false
	}
	if !hasCode {
		return true
	}
	if code == "" || strings.Contains(code, ":") {
		return false
	}
	switch code {
	case "invalid_proxy_token",
		"no_codex_accounts",
		"unsupported_websocket_transport",
		"unsupported_openai_endpoint",
		"websocket_upgrade_required",
		"method_not_allowed",
		"invalid_codex_upstream",
		"invalid_upstream",
		"codex_upstream_error",
		"request_translation_failed",
		"read_request_body",
		"request_body_too_large",
		"invalid_route_model",
		"stream_collection_failed",
		"response_assembly_failed",
		"decode_count_tokens_response",
		"model_registry_refresher_not_configured",
		"model_registry_not_configured",
		"registry_refresh_failed",
		"upstream_error":
		return true
	default:
		return false
	}
}

func safeCodexModel(value string) bool {
	switch value {
	case "", codexDiagnosticsModelGPT, codexDiagnosticsModelCodex, codexDiagnosticsModelReasoning, codexDiagnosticsModelUnknown:
		return true
	default:
		return false
	}
}

func safeCodexDiagnosticsPath(value string) bool {
	switch value {
	case "",
		"/v1/responses", "/responses",
		"/v1/responses/compact", "/responses/compact",
		"/app-server",
		"/v1/images/generations", "/images/generations",
		"/alpha/search",
		"/live", "/v1/live",
		"/realtime/calls", "/v1/realtime/calls",
		"/realtime", "/v1/realtime",
		"/v1/messages", "/v1/messages/count_tokens",
		"/v1/chat/completions", "/chat/completions",
		"/v1/completions", "/completions",
		"/v1/embeddings", "/embeddings",
		"/v1/moderations", "/moderations",
		"/v1/files", "/files",
		"/v1/uploads", "/uploads",
		"/v1/vector_stores", "/vector_stores",
		"/v1/batches", "/batches",
		"/v1/assistants", "/assistants",
		"/v1/threads", "/threads",
		"/v1/evals", "/evals",
		"/v1/containers", "/containers",
		"/v1/conversations", "/conversations":
		return true
	}
	return false
}

func safePositiveDecimal(value string, maxLength int) bool {
	if value == "" || len(value) > maxLength || value[0] == '0' {
		return false
	}
	for _, char := range value {
		if char < '0' || char > '9' {
			return false
		}
	}
	return true
}

func safeHashedHint(value, prefix string) bool {
	if value == "" {
		return true
	}
	wantPrefix := prefix + ":"
	if !strings.HasPrefix(value, wantPrefix) || len(value) != len(wantPrefix)+12 {
		return false
	}
	for _, char := range value[len(wantPrefix):] {
		if (char < '0' || char > '9') && (char < 'a' || char > 'f') {
			return false
		}
	}
	return true
}

func (w *DiagnosticsWriter) Close() error {
	if w == nil || w.w == nil {
		return nil
	}
	return w.w.close()
}

// PayloadWriter writes PayloadEvents to a JSONL file.
type PayloadWriter struct {
	w *jsonlWriter
}

// OpenPayloadWriter opens (or creates) a JSONL file for payload diagnostics.
func OpenPayloadWriter(path string) (*PayloadWriter, error) {
	jw, err := openJSONLWriter(path)
	if err != nil {
		return nil, err
	}
	return &PayloadWriter{w: jw}, nil
}

// Write appends a PayloadEvent. Nil-safe and zero-value-safe.
func (w *PayloadWriter) Write(event PayloadEvent) error {
	if w == nil || w.w == nil {
		return nil
	}
	return w.w.encode(event)
}

// Close syncs and closes the underlying file. Nil-safe and idempotent.
func (w *PayloadWriter) Close() error {
	if w == nil || w.w == nil {
		return nil
	}
	return w.w.close()
}
