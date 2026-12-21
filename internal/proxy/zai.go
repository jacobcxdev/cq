package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/gorilla/websocket"
	"github.com/jacobcxdev/cq/internal/httputil"
	"github.com/jacobcxdev/cq/internal/modelregistry"
	"github.com/jacobcxdev/cq/internal/provider/zai/zcode"
)

const defaultZAIUpstream = "https://api.z.ai/api/v1"

func (s *Server) hasZAICatalog() bool {
	if s.Catalog == nil {
		return false
	}
	for _, entry := range s.Catalog.Snapshot().Entries {
		if entry.Provider == modelregistry.ProviderZAI {
			return true
		}
	}
	return false
}

func (s *Server) zaiKey() (string, error) {
	accounts, err := s.zaiAccounts()
	if err != nil || len(accounts) == 0 {
		return "", err
	}
	return accounts[0].APIKey, nil
}

func (s *Server) zaiResponsesURL() (string, error) {
	base := s.ZAIUpstream
	if base == "" {
		base = defaultZAIUpstream
	}
	u, err := url.Parse(strings.TrimRight(base, "/") + "/responses")
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", errors.New("invalid Z.ai upstream")
	}
	return u.String(), nil
}

// tryHandleZAI inspects native Responses before any Codex account admission.
// Non-Z.ai requests retain their exact encoded request bytes for Codex.
func (s *Server) tryHandleZAI(w http.ResponseWriter, r *http.Request) (bool, string) {
	zaiEnabled := s.ZAIAPIKey != nil || s.ZAIAccounts != nil || s.hasZAICatalog()
	if !zaiEnabled && s.HarnessObserver == nil {
		return false, ""
	}
	if r.Body == nil {
		return false, ""
	}
	body, err := readCodexNativeHTTPRequest(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "failed to read request body")
		return true, ""
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	encoding, err := parseCodexContentEncoding(r.Header)
	if err != nil {
		return false, ""
	}
	decodedBody := body
	if encoding == "zstd" || (encoding == "" && codexZstdFrame(body)) {
		decoded, err := DecodeCodexRequest(body, encoding, codexHTTPZstdLimits())
		if err != nil {
			return false, ""
		}
		decodedBody = decoded.Decoded()
	}
	model := extractModel(decodedBody)
	s.observeHarness(r.Header, model, decodedBody)
	if !zaiEnabled {
		return false, ""
	}
	if RouteModelWithCatalog(model, s.Catalog) != ProviderZAI {
		return false, ""
	}
	decodedBody, _, err = stripForeignEncryptedHistory(decodedBody, nil)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid Z.ai request")
		return true, model
	}
	compact, err := zaiCompactionRequested(decodedBody)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return true, model
	}
	if compact {
		if accounts, err := s.zaiAccounts(); err == nil && s.zaiAccountsKnownUnavailable(accounts) {
			if selected, ok := s.selectSharedBudgetFallback(r.Context(), decodedBody); ok {
				s.serveSelectedSharedBudgetHTTP(w, r, decodedBody, selected)
				return true, model
			}
		}
		fmt.Fprintf(os.Stderr, "cq: route POST %s model=%q provider=zai (native compaction)\n", r.URL.Path, model)
		s.handleZAICompaction(w, r, decodedBody)
		return true, model
	}
	if strings.HasSuffix(r.URL.Path, "/responses/compact") {
		writeError(w, http.StatusNotImplemented, "not_implemented", "Z.ai does not support Responses compaction")
		return true, model
	}
	originalBody := decodedBody
	if len(body) > maxRequestBody || len(decodedBody) > maxRequestBody {
		decodedBody, _ = boundZAIReplay(decodedBody, zaiMaxReplayInputBytes)
		if decodedBody == nil {
			writeError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "Z.ai request body exceeds 10 MiB")
			return true, model
		}
	}
	decodedBody, err = normaliseZAIRequest(decodedBody)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return true, model
	}
	if len(decodedBody) > maxRequestBody {
		writeError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "Z.ai request body exceeds 10 MiB")
		return true, model
	}
	accounts, err := s.zaiAccounts()
	if err != nil || len(accounts) == 0 {
		if selected, ok := s.selectSharedBudgetFallback(r.Context(), originalBody); ok {
			s.serveSelectedSharedBudgetHTTP(w, r, originalBody, selected)
			return true, model
		}
		writeError(w, http.StatusServiceUnavailable, "api_error", "Z.ai API key unavailable")
		return true, model
	}
	if s.zaiAccountsKnownUnavailable(accounts) {
		if selected, ok := s.selectSharedBudgetFallback(r.Context(), originalBody); ok {
			s.serveSelectedSharedBudgetHTTP(w, r, originalBody, selected)
			return true, model
		}
	}
	upstream, err := s.zaiResponsesURL()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "api_error", "invalid Z.ai upstream")
		return true, model
	}
	fmt.Fprintf(os.Stderr, "cq: route POST %s model=%q provider=zai (native)\n", r.URL.Path, model)
	response, err := s.doZAIRequest(r.Context(), upstream, r.Header, originalBody, decodedBody, false, accounts)
	if err != nil {
		if errors.Is(err, zcode.ErrContextLengthExceeded) {
			writeZAIContextLengthError(w)
			return true, model
		}
		status, kind, _, message := zaiRequestFailure(err)
		writeError(w, status, kind, message)
		return true, model
	}
	if s.zaiRejectedBeforeGeneration(r.Context(), originalBody, response) {
		if selected, ok := s.selectSharedBudgetFallback(r.Context(), originalBody); ok {
			_ = response.Body.Close()
			s.serveSelectedSharedBudgetHTTP(w, r, originalBody, selected)
			return true, model
		}
	}
	defer response.Body.Close()
	mediaType, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
	success := response.StatusCode >= 200 && response.StatusCode < 300
	var responseBody io.Reader = response.Body
	if success && mediaType == "application/json" {
		attempt := observeSubscriptionJSON(response.Body)
		data, readErr := httputil.ReadBody(response.Body)
		if readErr != nil {
			writeError(w, http.StatusBadGateway, "api_error", "failed to read Z.ai response")
			return true, model
		}
		if json.Valid(data) {
			data, err = normaliseZAIResponse(data)
			if err != nil {
				writeError(w, http.StatusBadGateway, "api_error", "invalid Z.ai response")
				return true, model
			}
		}
		attempt.finishJSON(data)
		responseBody = bytes.NewReader(data)
	}
	for _, name := range []string{"Content-Type", "Cache-Control", "Retry-After", "X-Request-Id"} {
		if value := response.Header.Get(name); value != "" {
			w.Header().Set(name, value)
		}
	}
	w.WriteHeader(response.StatusCode)
	if success && mediaType == "text/event-stream" {
		if attempt := subscriptionWorkload(responseBody); attempt != nil {
			responseBody = io.TeeReader(responseBody, &subscriptionCompletionObserver{parser: NewCodexSSEParser(1 << 20), workload: attempt})
		}
		if err := copyZAIResponseSSE(zaiFlushWriter{w}, responseBody); err != nil {
			fmt.Fprintln(os.Stderr, "cq: Z.ai HTTP response stream failed")
		}
	} else {
		_, _ = io.Copy(zaiFlushWriter{w}, responseBody)
	}
	return true, model
}

const zaiMaxReplayInputBytes = maxRequestBody - (1 << 20)

func boundZAIReplay(body []byte, maxInputBytes int) ([]byte, bool) {
	var request map[string]json.RawMessage
	if json.Unmarshal(body, &request) != nil || request == nil {
		return nil, false
	}
	if raw, ok := request["previous_response_id"]; ok {
		var previousID string
		if json.Unmarshal(raw, &previousID) != nil || previousID != "" {
			return nil, false
		}
	}
	input, err := responsesBridgeInput(request["input"], "Z.ai")
	if err != nil || len(input) == 0 {
		return nil, false
	}
	_, trimmed, err := setResponsesBridgeInput(request, input, responsesBridgeCurrentItems(input), maxInputBytes)
	if err != nil {
		return nil, false
	}
	encoded, err := json.Marshal(request)
	if err != nil || len(encoded) > maxRequestBody {
		return nil, false
	}
	return encoded, trimmed
}

func zaiContextLengthError() map[string]string {
	return map[string]string{
		"type": "invalid_request_error", "code": "context_length_exceeded",
		"message": "ZCode prompt exceeds the model context limit",
	}
}

// Classify failures before a stream starts. Never forward raw transport errors.
func zaiRequestFailure(err error) (status int, kind, code, message string) {
	var failure *zcode.Error
	if errors.As(err, &failure) {
		if failure.Code == "gateway_projection_failed" {
			return http.StatusBadRequest, "invalid_request_error", "zai_unsupported_input", "CQ could not convert this request for Z.ai. No prompt was sent."
		}
		if strings.HasPrefix(failure.Code, "model_catalogue_") {
			return http.StatusBadGateway, "api_error", "zai_model_catalogue_unavailable", "CQ could not load the ZCode model catalogue. No prompt was sent."
		}
	}
	return http.StatusBadGateway, "api_error", "zai_upstream_error", "Z.ai upstream request failed"
}

func writeZAIContextLengthError(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(map[string]any{"type": "error", "error": zaiContextLengthError()})
}

func writeZAIWebSocketContextLengthError(downstream *websocket.Conn) {
	_ = downstream.WriteJSON(map[string]any{"type": "error", "status": http.StatusBadRequest, "error": zaiContextLengthError()})
}

// Build headers afresh: local bearer, cookies and ChatGPT account identities
// must never cross into a different provider's trust boundary.
func setZAIHeaders(dst, src http.Header, key string) {
	dst.Set("Authorization", "Bearer "+key)
	dst.Set("Content-Type", "application/json")
	for _, name := range []string{"Accept", "User-Agent"} {
		if value := src.Get(name); value != "" {
			dst.Set(name, value)
		}
	}
}

type zaiFlushWriter struct{ http.ResponseWriter }

func (w zaiFlushWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
	return n, err
}

// Z.ai accepts a WebSocket handshake but rejects native response.create
// frames. Execute each Codex frame over HTTP SSE and retain connection history
// because Coding Plan responses with store:false cannot be resumed upstream.
func (s *Server) zaiRejectedBeforeGeneration(ctx context.Context, body []byte, response *http.Response) bool {
	return firstPartyRejectedBeforeGeneration(response.StatusCode) ||
		s.hasSharedBudgetFallback(ctx, body) && zaiInitialSSERejection(response)
}

func (s *Server) serveZAIWebSocket(ctx context.Context, downstream *websocket.Conn, header http.Header, kind int, first []byte) error {
	ctx = context.WithValue(ctx, zaiPeakHoldPingKey{}, func() error {
		return downstream.WriteControl(websocket.PingMessage, nil, time.Now().Add(time.Second))
	})
	return s.serveResponsesHTTPWebSocket(ctx, downstream, header, kind, first, responsesHTTPBridge{
		Name: "Z.ai", PrewarmPrefix: "cq_zai_prewarm_", MaxInputBytes: zaiMaxReplayInputBytes,
		AcceptsModel: func(model string) bool { return RouteModelWithCatalog(model, s.Catalog) == ProviderZAI },
		Stream:       s.withSharedBudgetWebSocketFallback(s.streamZAIWebSocketResponse), Compaction: zaiCompactionRequested,
	})
}

func (s *Server) streamZAIWebSocketResponse(ctx context.Context, downstream *websocket.Conn, header http.Header, body []byte) (string, []json.RawMessage, error) {
	s.observeHarness(header, extractModel(body), body)
	body, _, err := normaliseCQCompactionInput(header, body, s.cqCompactionToken())
	if err != nil {
		return "", nil, err
	}
	body, _, err = stripForeignEncryptedHistory(body, nil)
	if err != nil {
		return "", nil, err
	}
	compact, err := zaiCompactionRequested(body)
	if err != nil {
		return "", nil, err
	}
	if compact {
		fmt.Fprintln(os.Stderr, "cq: Z.ai native WebSocket compaction")
		response, err := s.compactZAI(ctx, header, body)
		if err != nil {
			if errors.Is(err, zcode.ErrContextLengthExceeded) {
				writeZAIWebSocketContextLengthError(downstream)
			}
			return "", nil, err
		}
		for _, event := range zaiCompactionEvents(response) {
			data, _ := json.Marshal(event)
			if err := downstream.WriteMessage(websocket.TextMessage, data); err != nil {
				return "", nil, err
			}
		}
		return response.ID, response.Output, nil
	}
	originalBody := body
	body, err = normaliseZAIRequest(body)
	if err != nil {
		if !errors.Is(err, errEncryptedSubscriptionAgentMessage) {
			data, _ := json.Marshal(map[string]any{"type": "error", "status": http.StatusBadRequest, "error": map[string]string{"type": "invalid_request_error", "code": "zai_invalid_request", "message": err.Error()}})
			_ = downstream.WriteMessage(websocket.TextMessage, data)
		}
		return "", nil, err
	}
	if len(body) > maxRequestBody {
		const message = "Z.ai request body exceeds 10 MiB"
		data, _ := json.Marshal(map[string]any{"type": "error", "status": http.StatusRequestEntityTooLarge, "error": map[string]string{"type": "invalid_request_error", "code": "zai_request_too_large", "message": message}})
		_ = downstream.WriteMessage(websocket.TextMessage, data)
		return "", nil, errors.New(message)
	}
	accounts, err := s.zaiAccounts()
	if err != nil || len(accounts) == 0 {
		if s.canFallbackToSharedBudget(ctx, originalBody) {
			return "", nil, errSharedBudgetFallback
		}
		return "", nil, errors.New("Z.ai API key unavailable")
	}
	target, err := s.zaiResponsesURL()
	if err != nil {
		return "", nil, err
	}
	header = header.Clone()
	if header == nil {
		header = make(http.Header)
	}
	header.Set("Accept", "text/event-stream")
	ctx = context.WithValue(ctx, zaiPortableWebSocketKey{}, true)
	response, err := s.doZAIRequest(ctx, target, header, originalBody, body, false, accounts)
	if err != nil {
		if errors.Is(err, zcode.ErrContextLengthExceeded) {
			writeZAIWebSocketContextLengthError(downstream)
			return "", nil, err
		}
		status, kind, code, message := zaiRequestFailure(err)
		_ = downstream.WriteJSON(map[string]any{
			"type": "error", "status": status,
			"error": map[string]string{"type": kind, "code": code, "message": message},
		})
		return "", nil, errors.New(message)
	}
	defer func() { _ = response.Body.Close() }()
	if s.zaiRejectedBeforeGeneration(ctx, originalBody, response) && s.canFallbackToSharedBudget(ctx, originalBody) {
		return "", nil, errSharedBudgetFallback
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		data, _ := json.Marshal(map[string]any{"type": "error", "status": response.StatusCode, "error": map[string]string{"type": "api_error", "code": "zai_upstream_error", "message": "Z.ai request failed"}})
		_ = downstream.WriteMessage(websocket.TextMessage, data)
		return "", nil, fmt.Errorf("Z.ai HTTP stream returned status %d", response.StatusCode)
	}
	return relayResponsesSSE(response.Body, "Z.ai", normaliseZAIResponse, func(_ string, data []byte) error {
		return downstream.WriteMessage(websocket.TextMessage, data)
	})
}

// A consumed frame is replayed exactly once before reading the connection.
type prefetchedWebSocketConn struct {
	websocketRelayConn
	kind    int
	payload []byte
	pending bool
}

func (c *prefetchedWebSocketConn) ReadMessage() (int, []byte, error) {
	if c.pending {
		c.pending = false
		return c.kind, c.payload, nil
	}
	return c.websocketRelayConn.ReadMessage()
}

type initialCodexWebSocketRoutingHandler interface {
	ServeInitial(context.Context, *websocket.Conn, http.Header, int, []byte, func(string) bool) error
}

// Model switches across providers require a fresh connection. Reject the frame
// before either account planner or upstream transport can consume it.
type providerBoundWebSocketConn struct {
	websocketRelayConn
	acceptsModel func(string) bool
	normalise    func([]byte) ([]byte, error)
}

func (c *providerBoundWebSocketConn) ReadMessage() (int, []byte, error) {
	kind, payload, err := c.websocketRelayConn.ReadMessage()
	if err != nil {
		return kind, payload, err
	}
	if kind == websocket.TextMessage {
		if c.normalise != nil {
			payload, err = c.normalise(payload)
			if err != nil {
				return 0, nil, err
			}
		}
		model := extractCodexWebSocketFrameModel(payload)
		if model != "" && c.acceptsModel != nil && !c.acceptsModel(model) {
			_ = c.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseServiceRestart, "model provider changed; reconnect"), time.Now().Add(time.Second))
			_ = c.Close()
			return 0, nil, errors.New("model provider changed; reconnect WebSocket")
		}
	}
	return kind, payload, nil
}
