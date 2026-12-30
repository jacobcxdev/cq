package proxy

import (
	"context"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jacobcxdev/cq/internal/history"
	"github.com/jacobcxdev/cq/internal/provider/codex"
)

type workloadSink interface {
	Start(time.Time, history.WorkloadTurn) uint64
	Finish(time.Time, uint64, string)
}

type workloadRecorderKey struct{}
type anonymousWorkloadTurnKey struct{}
type workloadHeaderSessionKey struct{}
type legacyWorkloadTurnKey struct{}

var workloadRequestSequence atomic.Uint64

func withHTTPRequestWorkload(r *http.Request, sink workloadSink) *http.Request {
	ctx := withWorkloadRecorder(r.Context(), sink)
	if session := workloadSessionFromHeader(r.Header); session != "" {
		ctx = context.WithValue(ctx, workloadHeaderSessionKey{}, session)
	}
	// An HTTP request is one logical operation even when CQ internally retries
	// it. A WebSocket can carry any number of operations, including zero.
	if r.Method == http.MethodPost {
		ctx = withAnonymousWorkloadTurn(ctx)
	}
	return r.WithContext(ctx)
}

func withAnonymousWorkloadTurn(ctx context.Context) context.Context {
	if workloadRecorder(ctx) == nil {
		return ctx
	}
	return context.WithValue(ctx, anonymousWorkloadTurnKey{}, workloadRequestSequence.Add(1))
}

func workloadSessionFromHeader(headers http.Header) string {
	for _, name := range []string{"Session_id", "X-Claude-Code-Session-Id"} {
		if session := headers.Get(name); session != "" && len(session) <= codexTurnIDMaxBytes {
			return session
		}
	}
	return ""
}

func withLegacyWorkload(ctx context.Context, protocol CodexProtocolRequest, compact bool) context.Context {
	if workloadRecorder(ctx) == nil {
		return ctx
	}
	turn := workloadFromProtocol(protocol, workloadRequestKind(compact), RouteChoice{})
	return context.WithValue(ctx, legacyWorkloadTurnKey{}, turn)
}

// Estimate where future work can run. A bound continuation stays on its
// current account, but the next full request can use compatible reset routes.
// Portable retries already have the remaining dispatch candidates in order.
func workloadEligibleAccounts(accounts []CodexFrozenDispatchAccount, actual RouteChoice, portable bool, resetCandidates []codex.AccountKey) []string {
	if !portable {
		if actual.AccountKey == "" {
			return nil
		}
		keys := []string{string(actual.AccountKey)}
		for _, key := range resetCandidates {
			keys = append(keys, string(key))
		}
		return keys
	}
	keys := make([]string, 0, len(accounts))
	for _, account := range accounts {
		if key := account.choice.AccountKey; key != "" {
			keys = append(keys, string(key))
		}
	}
	return keys
}

func workloadRequestKind(compact bool) string {
	if compact {
		return "compaction"
	}
	return "turn"
}

func startLegacyWorkload(ctx context.Context, choice RouteChoice) *workloadAttempt {
	turn, ok := ctx.Value(legacyWorkloadTurnKey{}).(history.WorkloadTurn)
	if !ok {
		return nil
	}
	turn.Model, turn.Account = choice.EffectiveModel, string(choice.AccountKey)
	return startWorkload(ctx, time.Now(), turn)
}

// A cached quota rejection carries demand without a dispatched account or model.
func observeCachedWorkload(request *http.Request, encoded []byte, compact bool) {
	ctx := request.Context()
	if workloadRecorder(ctx) == nil {
		return
	}
	body := encoded
	if request.Header.Get("Content-Encoding") != "" || codexZstdFrame(encoded) {
		encoding, err := parseCodexContentEncoding(request.Header)
		if err != nil {
			return
		}
		decoded, err := DecodeCodexRequest(encoded, encoding, codexHTTPZstdLimits())
		if err != nil {
			return
		}
		body = decoded.decoded
	}
	protocol, _ := parseCodexObservationRequest(body, request.Header)
	at := time.Now()
	startWorkload(ctx, at, workloadFromProtocol(protocol, workloadRequestKind(compact), RouteChoice{})).finish(at, "blocked")
}

func withWorkloadRecorder(ctx context.Context, sink workloadSink) context.Context {
	if sink == nil {
		return ctx
	}
	return context.WithValue(ctx, workloadRecorderKey{}, sink)
}

func workloadRecorder(ctx context.Context) workloadSink {
	sink, _ := ctx.Value(workloadRecorderKey{}).(workloadSink)
	return sink
}

type workloadAttempt struct {
	sink workloadSink
	id   uint64
	once sync.Once
}

func startWorkload(ctx context.Context, at time.Time, turn history.WorkloadTurn) *workloadAttempt {
	sink := workloadRecorder(ctx)
	if sink == nil {
		return nil
	}
	if turn.Session == "" {
		turn.Session, _ = ctx.Value(workloadHeaderSessionKey{}).(string)
	}
	if turn.Turn == "" {
		if id, ok := ctx.Value(anonymousWorkloadTurnKey{}).(uint64); ok {
			turn.Turn = "\x00" + strconv.FormatUint(id, 10)
		}
	}
	return &workloadAttempt{sink: sink, id: sink.Start(at, turn)}
}

func (a *workloadAttempt) confirmSpeed(at time.Time, tier string) {
	if a == nil {
		return
	}
	switch tier {
	case "default", "flex", "scale", "priority", "fast", "ultrafast":
		if sink, ok := a.sink.(interface {
			ConfirmSpeed(time.Time, uint64, string)
		}); ok {
			sink.ConfirmSpeed(at, a.id, tier)
		}
	}
}

func (a *workloadAttempt) finish(at time.Time, outcome string) {
	if a != nil {
		a.once.Do(func() { a.sink.Finish(at, a.id, outcome) })
	}
}

func workloadFromProtocol(req CodexProtocolRequest, kind string, choice RouteChoice) history.WorkloadTurn {
	pool := "Codex"
	if req.CyberEnabled() {
		pool = "Cyber"
	}
	meta := req.Metadata.Metadata
	if kind == "" || kind == "turn" {
		if meta.RequestKind != "" {
			kind = string(meta.RequestKind)
		} else {
			kind = "turn"
		}
	}
	return history.WorkloadTurn{Provider: "codex", Pool: pool, Account: string(choice.AccountKey), Model: choice.EffectiveModel,
		Effort: codexRequestedReasoningEffort(req), Speed: req.RequestedServiceTier, Kind: kind, Session: meta.SessionID, Turn: meta.TurnID}
}

// Other Responses providers share their dispatchers between HTTP and WebSocket.
// Observe the selected upstream and close the observation with the response body.
func providerWorkload(ctx context.Context, headers http.Header, body []byte, provider, model, account string, compact bool) *workloadAttempt {
	if workloadRecorder(ctx) == nil {
		return nil
	}
	req, _ := parseCodexObservationRequest(body, headers)
	t := workloadFromProtocol(req, workloadRequestKind(compact), RouteChoice{})
	t.Provider, t.Pool, t.Model, t.Account = provider, provider, model, account
	if t.Session == "" {
		t.Session = workloadSessionFromHeader(headers)
	}
	return startWorkload(ctx, time.Now(), t)
}

func (a *workloadAttempt) observeResponse(response *http.Response, err error) {
	if a == nil {
		return
	}
	if err != nil || response == nil || response.Body == nil {
		a.finish(time.Now(), "failed")
		return
	}
	if response.StatusCode == http.StatusTooManyRequests {
		a.finish(time.Now(), "blocked")
		return
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		a.finish(time.Now(), "failed")
		return
	}
	mediaType, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
	response.Body = &workloadBody{ReadCloser: response.Body, attempt: a, awaitTerminal: mediaType == "text/event-stream"}
}

type workloadBody struct {
	io.ReadCloser
	attempt       *workloadAttempt
	awaitTerminal bool
}

func (b *workloadBody) subscriptionWorkload() *workloadAttempt { return b.attempt }

func subscriptionWorkload(body io.Reader) *workloadAttempt {
	if observed, ok := body.(interface{ subscriptionWorkload() *workloadAttempt }); ok {
		return observed.subscriptionWorkload()
	}
	return nil
}

// These relays validate JSON after reading it. Keep the attempt open across EOF
// so a complete error document or malformed response cannot count as served.
func observeSubscriptionJSON(body io.Reader) *workloadAttempt {
	b, ok := body.(*workloadBody)
	if !ok {
		return nil
	}
	b.awaitTerminal = true
	return b.attempt
}

func (a *workloadAttempt) finishJSON(data []byte) {
	if a == nil {
		return
	}
	var response struct {
		ID          string          `json:"id"`
		Status      string          `json:"status"`
		ServiceTier json.RawMessage `json:"service_tier"`
		Error       *struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	outcome := "failed"
	if json.Unmarshal(data, &response) == nil {
		a.confirmSpeed(time.Now(), decodeCodexServiceTier(response.ServiceTier))
		switch {
		case response.Error != nil:
			outcome = subscriptionFailureOutcome(CodexSSEObservation{Error: CodexWrappedError{Code: response.Error.Code}})
		case response.ID != "" && (response.Status == "" || response.Status == "completed"):
			outcome = "served"
		}
	}
	a.finish(time.Now(), outcome)
}

func subscriptionFailureOutcome(event CodexSSEObservation) string {
	if event.Error.Status == http.StatusTooManyRequests || event.Error.HardUsageLimit || event.Error.Code == "insufficient_quota" || event.Error.Code == "rate_limit_exceeded" {
		return "blocked"
	}
	return "failed"
}

func (b *workloadBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err == io.EOF && !b.awaitTerminal {
		b.attempt.finish(time.Now(), "served")
	} else if err != nil && err != io.EOF {
		b.attempt.finish(time.Now(), "failed")
	}
	return n, err
}

func (b *workloadBody) Close() error {
	err := b.ReadCloser.Close()
	b.attempt.finish(time.Now(), "failed")
	return err
}
