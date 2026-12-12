package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/gorilla/websocket"
	"github.com/jacobcxdev/cq/internal/platformcredits"
	codex "github.com/jacobcxdev/cq/internal/provider/codex"
)

type codexHTTPAPIFallbackKey struct{}
type codexWSOpenAIAPIFallbackKey struct{}

func codexAPIFallbackQuotaExhausted(capacity *CodexCapacityLedger, accounts, rejected []codex.AccountKey) bool {
	if len(accounts) == 0 {
		return false
	}
	if capacity != nil {
		capacity.mu.RLock()
		defer capacity.mu.RUnlock()
	}
	for _, account := range accounts {
		if slices.Contains(rejected, account) {
			continue
		}
		if capacity == nil {
			return false
		}
		// Read the raw authoritative observation. The public route view also
		// reports zero when the local system reserve is protecting allowance.
		view, known := capacity.capacityLocked(account, CapacityBucketBase)
		if !known || view.State != CapacityZero {
			return false
		}
	}
	return true
}

func portableOpenAIAPIInput(body []byte) bool {
	if !standardResponsesAccessPrograms(body) {
		return false
	}
	// Use the same projection as token counting and generation. Subscription
	// portability rejects annotations that are safe to omit on readable items.
	_, _, err := platformcredits.PrepareResponse(body)
	return err == nil
}

func (s *Server) tryOpenAIAPIFallbackHTTP(w http.ResponseWriter, r *http.Request, encoded []byte) (bool, string) {
	body := decodeSharedBudgetFallbackRequest(encoded, r.Header)
	if r.Context().Err() != nil || !portableOpenAIAPIInput(body) {
		return false, ""
	}
	response := dispatchOpenAIAPIFallback(r.Context(), body, s.OpenAIAPIFallback)
	if response == nil {
		return false, ""
	}
	model := extractModel(body)
	if response.Body == nil {
		writeError(w, http.StatusBadGateway, "api_error", "OpenAI API fallback response unavailable")
		return true, model
	}
	defer closeCodexHTTPResponseBody(response.Body)
	if status := response.StatusCode; status < 200 || status >= 300 {
		// Upstream error bodies can include the key or project identity.
		if status < 400 || status > 599 {
			status = http.StatusBadGateway
		}
		writeError(w, status, "api_error", "OpenAI API fallback request failed")
		return true, model
	}
	// A paid response may include project-specific headers. The caller only
	// needs its content type to interpret the standard Responses payload.
	headers := make(http.Header)
	contentType := response.Header.Get("Content-Type")
	if contentType != "" {
		headers.Set("Content-Type", contentType)
	}
	response.Header = headers
	_, _ = relayCodexHTTPResponse(w, r, response, strings.HasPrefix(contentType, "text/event-stream"))
	return true, model
}

// Trace only known classifications. Upstream errors can contain private identifiers.
var (
	ErrFallbackConfiguration = errors.New("fallback_not_configured")
	ErrFallbackProjectKey    = errors.New("project_key_unavailable")
	ErrFallbackCoordinator   = errors.New("coordinator_unavailable")
	ErrFallbackBalance       = errors.New("balance_unavailable_or_insufficient")
	ErrFallbackCount         = errors.New("input_count_failed")
	ErrFallbackReservation   = errors.New("reservation_declined")
)

func dispatchOpenAIAPIFallback(ctx context.Context, body []byte, dispatch func(context.Context, []byte) (*http.Response, error)) *http.Response {
	response, err := dispatch(ctx, body)
	event := CodexTraceEvent{Phase: "failover", Stage: "openai_api_fallback", Outcome: "declined"}
	if response != nil {
		event.Outcome = "dispatched"
		event.Failover = true
		event.UpstreamStatus = response.StatusCode
	} else {
		for _, reason := range []error{ErrFallbackConfiguration, ErrFallbackProjectKey, ErrFallbackCoordinator, ErrFallbackBalance, ErrFallbackCount, ErrFallbackReservation} {
			if errors.Is(err, reason) {
				event.Reason = reason.Error()
				break
			}
		}
	}
	emitCodexTrace(ctx, event)
	return response
}

type codexWSOpenAIAPIFallback struct {
	selected, nativeTurn, dispatched bool
	bridge                           responsesHTTPBridge
	state                            responsesHTTPBridgeState
	client                           *websocket.Conn
	accounts, rejected               []codex.AccountKey
	capacity                         *CodexCapacityLedger
	plans                            CodexNativeHTTPRequestPlanner
	model                            string
}

var errOpenAIAPIFallbackDeclined = errors.New("OpenAI API fallback credit unavailable")
var errOpenAIAPIFallbackResponded = errors.New("OpenAI API fallback sent an error frame")
var errOpenAIAPIReplan = errors.New("OpenAI API fallback requires a new route")

var codexOpenAIAPIReplanFrame = []byte(
	`{"type":"error","status":409,"error":{"type":"invalid_request_error","message":"OpenAI API fallback continuation unavailable; retry with full readable input"}}`)

func newCodexWSOpenAIAPIFallback(client *websocket.Conn, dispatch func(context.Context, []byte) (*http.Response, error)) *codexWSOpenAIAPIFallback {
	fallback := &codexWSOpenAIAPIFallback{client: client}
	fallback.bridge = responsesHTTPBridge{
		Name:          "OpenAI API fallback",
		PrewarmPrefix: "cq_openai_api_prewarm_",
		Compaction:    zaiCompactionRequested,
		Stream: func(ctx context.Context, downstream *websocket.Conn, _ http.Header, body []byte) (string, []json.RawMessage, error) {
			if ctx.Err() != nil || !portableOpenAIAPIInput(body) {
				return "", nil, errOpenAIAPIFallbackDeclined
			}
			if fallback.selected && fallback.subscriptionRecoveryAvailable(ctx, downstream, body) {
				return "", nil, errOpenAIAPIReplan
			}
			response := dispatchOpenAIAPIFallback(ctx, body, dispatch)
			if response == nil {
				return "", nil, errOpenAIAPIFallbackDeclined
			}
			fallback.dispatched = true
			if response.Body != nil {
				defer closeCodexHTTPResponseBody(response.Body)
			}
			status := response.StatusCode
			if response.Body == nil {
				status = http.StatusBadGateway
			}
			if status < http.StatusOK || status >= http.StatusMultipleChoices {
				frame, _ := json.Marshal(map[string]any{
					"type": "error", "status": status,
					"error": map[string]string{"type": "api_error", "message": "OpenAI API fallback request failed"},
				})
				if err := writeCodexWSMessage(ctx, downstream, websocket.TextMessage, frame); err != nil {
					return "", nil, err
				}
				return "", nil, errOpenAIAPIFallbackResponded
			}
			return relayResponsesSSE(response.Body, "OpenAI API fallback", func(data []byte) ([]byte, error) {
				return data, nil
			}, func(_ string, data []byte) error {
				return writeCodexWSMessage(ctx, downstream, websocket.TextMessage, data)
			})
		},
	}
	return fallback
}

// tryFrame can switch a fresh socket before any successful native turn with
// no native-only history. After switching, only this bridge can replay the
// response IDs it issued, and each continuation has to qualify for spending.
func (fallback *codexWSOpenAIAPIFallback) tryFrame(ctx context.Context, pending *codexWSPendingFrame) (bool, error) {
	if fallback == nil || fallback.nativeTurn || !pending.portable || pending.prewarm ||
		!portableOpenAIAPIInput(pending.encoded) {
		return false, nil
	}
	fallback.dispatched = false
	err := fallback.state.serveFrame(ctx, fallback.client, nil, pending.messageType, pending.encoded, fallback.bridge)
	if !fallback.dispatched {
		return false, nil
	}
	fallback.selected = fallback.state.previousID != ""
	fallback.model = pending.request.Model
	if errors.Is(err, errOpenAIAPIFallbackResponded) {
		err = nil
	}
	return true, err
}

func (fallback *codexWSOpenAIAPIFallback) serveContinuation(ctx context.Context, pending *codexWSPendingFrame) error {
	if pending.request.PreviousResponseID != fallback.state.previousID ||
		pending.request.HasTurnState || pending.request.HasEncryptedState ||
		!strings.EqualFold(pending.request.Model, fallback.model) ||
		!codexAPIFallbackQuotaExhausted(fallback.capacity, fallback.accounts, nil) {
		return writeCodexWSMessage(ctx, fallback.client, websocket.TextMessage, codexOpenAIAPIReplanFrame)
	}
	err := fallback.state.serveFrame(ctx, fallback.client, nil, pending.messageType, pending.encoded, fallback.bridge)
	switch {
	case errors.Is(err, errOpenAIAPIFallbackResponded):
		return nil
	case errors.Is(err, errOpenAIAPIReplan):
		return writeCodexWSMessage(ctx, fallback.client, websocket.TextMessage, codexOpenAIAPIReplanFrame)
	case errors.Is(err, errOpenAIAPIFallbackDeclined):
		return writeCodexWSMessage(ctx, fallback.client, websocket.TextMessage, codexReserveWSLimitFrame)
	default:
		return err
	}
}

func (fallback *codexWSOpenAIAPIFallback) subscriptionRecoveryAvailable(ctx context.Context, conn *websocket.Conn, body []byte) bool {
	retry := newCodexScheduledQuotaRetry(fallback.plans)
	if retry != nil {
		retry.scope(fallback.accounts)
		retry.record(fallback.accounts...)
		retry.keepAlive = func() error {
			return conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(codexWSControlWriteTimeout))
		}
		if retry.try(ctx) {
			return true
		}
	}
	if free, _ := ctx.Value(codexWSSubscriptionFallbackKey{}).(*codexWSSubscriptionFallback); free != nil && free.canUse(ctx, body) {
		return true
	}
	return retry.hold(ctx) || !codexAPIFallbackQuotaExhausted(fallback.capacity, fallback.accounts, nil)
}

func codexWSOpenAIAPIFallbackFromContext(ctx context.Context) *codexWSOpenAIAPIFallback {
	fallback, _ := ctx.Value(codexWSOpenAIAPIFallbackKey{}).(*codexWSOpenAIAPIFallback)
	return fallback
}
