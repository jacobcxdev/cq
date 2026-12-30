package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	codex "github.com/jacobcxdev/cq/internal/provider/codex"
)

var errCodexWSQuotaReplan = errors.New("Codex WebSocket quota rejection requires replanning")
var errCodexWSScheduledQuotaRetry = errors.New("Codex WebSocket scheduled reset restored quota")

type codexWSScheduledQuotaRetryKey struct{}

func codexWSScheduledQuotaRetry(ctx context.Context) *codexScheduledQuotaRetry {
	retry, _ := ctx.Value(codexWSScheduledQuotaRetryKey{}).(*codexScheduledQuotaRetry)
	return retry
}

// CodexWebSocketRoutingHandler owns one accepted downstream WebSocket while
// readiness-gated routing selects and supervises account-bound upstreams.
type CodexWebSocketRoutingHandler interface {
	Serve(context.Context, *websocket.Conn, http.Header) error
}

type codexWebSocketFailureStage string

const (
	codexWebSocketFailureStageUnknown        codexWebSocketFailureStage = "unknown"
	codexWebSocketFailureStageDownstreamRead codexWebSocketFailureStage = "downstream_read"
	codexWebSocketFailureStageFrameDecode    codexWebSocketFailureStage = "frame_decode"
	codexWebSocketFailureStageUpstreamIdle   codexWebSocketFailureStage = "upstream_idle"
	codexWebSocketFailureStageUpstreamWrite  codexWebSocketFailureStage = "upstream_write"
	codexWebSocketFailureStageUpstreamRead   codexWebSocketFailureStage = "upstream_read"
)

type codexWebSocketFailureReason string

const (
	codexWebSocketFailureReasonUnknown                      codexWebSocketFailureReason = "unknown"
	codexWebSocketFailureReasonWriteFailed                  codexWebSocketFailureReason = "write_failed"
	codexWebSocketFailureReasonWriteTimeout                 codexWebSocketFailureReason = "write_timeout"
	codexWebSocketFailureReasonUpstreamClosed               codexWebSocketFailureReason = "upstream_closed"
	codexWebSocketFailureReasonUpstreamOutcomeIndeterminate codexWebSocketFailureReason = "upstream_outcome_indeterminate"
	codexWebSocketFailureReasonInvalidFrame                 codexWebSocketFailureReason = "invalid_frame"
	codexWebSocketFailureReasonDownstreamReadFailed         codexWebSocketFailureReason = "downstream_read_failed"
	codexWebSocketFailureReasonLeaseTransition              codexWebSocketFailureReason = "lease_transition"
	codexWebSocketFailureReasonStaleGeneration              codexWebSocketFailureReason = "stale_generation"
	codexWebSocketFailureReasonMessageTooBig                codexWebSocketFailureReason = "message_too_big"
)

type codexWebSocketFailure struct {
	Stage       codexWebSocketFailureStage
	Reason      codexWebSocketFailureReason
	Origin      codexWSInvalidFrameOrigin
	FrameType   codexWSFrameType
	FrameSize   codexWSFrameSize
	FrameDetail codexWSInvalidFrameDetail
	EventType   codexWSEventType
	ErrorStatus string
	ErrorType   codexWSEventType
	ErrorCode   codexWSEventType
	plan        bool
}

type codexWebSocketBrokerError struct {
	failure codexWebSocketFailure
	cause   error
}

func (err *codexWebSocketBrokerError) Error() string {
	return "Codex WebSocket broker failed"
}

func (err *codexWebSocketBrokerError) Unwrap() error {
	if err == nil {
		return nil
	}
	return err.cause
}

func newCodexWebSocketBrokerError(stage codexWebSocketFailureStage, reason codexWebSocketFailureReason) error {
	return &codexWebSocketBrokerError{failure: codexWebSocketFailure{
		Stage:  safeCodexWebSocketFailureStage(stage),
		Reason: safeCodexWebSocketFailureReason(reason),
	}}
}

func classifyCodexWebSocketFailure(err error) codexWebSocketFailure {
	if errors.Is(err, errCodexIncludedUsageUnavailable) {
		return codexWebSocketFailure{Stage: "admission", Reason: "included_quota_check_unavailable"}
	}
	var planErr *CodexHTTPRequestPlanError
	if errors.As(err, &planErr) {
		return codexWebSocketFailure{
			Stage:  codexWebSocketFailureStage(safeCodexHTTPRequestPlanErrorCode(planErr.Code)),
			Reason: codexWebSocketFailureReason(safeCodexRequestFailureReason(planErr.Reason)),
			plan:   true,
		}
	}
	var transport *codexWSDialTransportError
	if errors.As(err, &transport) {
		return codexWebSocketFailure{Stage: "upstream_dial", Reason: codexWebSocketFailureReason(transport.reason)}
	}
	var brokerErr *codexWebSocketBrokerError
	if errors.As(err, &brokerErr) {
		return codexWebSocketFailure{
			Stage:  safeCodexWebSocketFailureStage(brokerErr.failure.Stage),
			Reason: safeCodexWebSocketFailureReason(brokerErr.failure.Reason),
		}
	}
	var frameErr *codexWSInvalidFrameError
	if errors.As(err, &frameErr) {
		return codexWebSocketFailure{
			Stage:       codexWebSocketFailureStageFrameDecode,
			Reason:      codexWebSocketFailureReasonInvalidFrame,
			Origin:      frameErr.Origin,
			FrameType:   frameErr.Type,
			FrameSize:   frameErr.Size,
			FrameDetail: frameErr.Detail,
			EventType:   frameErr.Event,
			ErrorStatus: frameErr.Status,
			ErrorType:   frameErr.Kind,
			ErrorCode:   frameErr.Code,
		}
	}
	if errors.Is(err, ErrCodexWSInvalidFrame) {
		return codexWebSocketFailure{Stage: codexWebSocketFailureStageFrameDecode, Reason: codexWebSocketFailureReasonInvalidFrame}
	}
	if errors.Is(err, ErrCodexLeaseTransition) {
		return codexWebSocketFailure{Stage: codexWebSocketFailureStageUnknown, Reason: codexWebSocketFailureReasonLeaseTransition}
	}
	if errors.Is(err, ErrCodexWSStaleGeneration) {
		return codexWebSocketFailure{Stage: codexWebSocketFailureStageUnknown, Reason: codexWebSocketFailureReasonStaleGeneration}
	}
	if reason := codexRequestFailureReason(err); reason != CodexRequestFailureUnknown {
		return codexWebSocketFailure{Stage: codexWebSocketFailureStageUnknown, Reason: codexWebSocketFailureReason(reason)}
	}
	return codexWebSocketFailure{Stage: codexWebSocketFailureStageUnknown, Reason: codexWebSocketFailureReasonUnknown}
}

func safeCodexWebSocketFailureStage(stage codexWebSocketFailureStage) codexWebSocketFailureStage {
	switch stage {
	case codexWebSocketFailureStageUnknown,
		codexWebSocketFailureStageDownstreamRead,
		codexWebSocketFailureStageFrameDecode,
		codexWebSocketFailureStageUpstreamIdle,
		codexWebSocketFailureStageUpstreamWrite,
		codexWebSocketFailureStageUpstreamRead:
		return stage
	default:
		return codexWebSocketFailureStageUnknown
	}
}

func safeCodexWebSocketFailureReason(reason codexWebSocketFailureReason) codexWebSocketFailureReason {
	switch reason {
	case codexWebSocketFailureReasonUnknown,
		codexWebSocketFailureReasonUpstreamClosed,
		codexWebSocketFailureReasonWriteFailed,
		codexWebSocketFailureReasonWriteTimeout,
		codexWebSocketFailureReasonUpstreamOutcomeIndeterminate,
		codexWebSocketFailureReasonInvalidFrame,
		codexWebSocketFailureReasonDownstreamReadFailed,
		codexWebSocketFailureReasonLeaseTransition,
		codexWebSocketFailureReasonStaleGeneration,
		codexWebSocketFailureReasonMessageTooBig:
		return reason
	default:
		requestReason := safeCodexRequestFailureReason(CodexRequestFailureReason(reason))
		if requestReason != CodexRequestFailureUnknown {
			return codexWebSocketFailureReason(requestReason)
		}
		return codexWebSocketFailureReasonUnknown
	}
}

type codexTerminatingWebSocketHandler struct {
	plans          CodexNativeHTTPRequestPlanner
	upstream       codexWSUpstreamDialer
	refresher      codex.CredentialReferenceRefresher
	capacity       *CodexCapacityLedger
	cyber          *CyberEligibilityStore
	upstreamURL    string
	prewarmTimeout time.Duration
	generation     atomic.Uint64
	drainOnce      sync.Once
	drain          chan struct{}
	upgrade        *RuntimeUpgradeAdmission
}

// NewCodexTerminatingWebSocketHandler constructs readiness-gated WebSocket
// enforcement. Downstream acceptance remains local; this handler performs
// provider admission only after inspecting the first strong request frame.
func NewCodexTerminatingWebSocketHandler(plans CodexNativeHTTPRequestPlanner, executor ExplicitWebSocketExecutor, refresher codex.CredentialReferenceRefresher, capacity *CodexCapacityLedger, upstream string) (CodexWebSocketRoutingHandler, error) {
	if plans == nil || executor == nil || refresher == nil || capacity == nil {
		return nil, errors.New("Codex WebSocket routing handler unavailable")
	}
	upstreamURL, err := codexAppServerWebSocketURL(upstream)
	if err != nil {
		return nil, errors.New("Codex WebSocket upstream is invalid")
	}
	var cyber *CyberEligibilityStore
	if provider, ok := plans.(interface{ CyberEligibilityStore() *CyberEligibilityStore }); ok {
		cyber = provider.CyberEligibilityStore()
	}
	return &codexTerminatingWebSocketHandler{
		plans:          plans,
		upstream:       codexExplicitWSUpstreamDialer{executor: executor},
		refresher:      refresher,
		capacity:       capacity,
		cyber:          cyber,
		upstreamURL:    upstreamURL,
		prewarmTimeout: codexWSPrewarmResponseTimeout,
		drain:          make(chan struct{}),
	}, nil
}

func (handler *codexTerminatingWebSocketHandler) SetRuntimeUpgradeAdmission(gate *RuntimeUpgradeAdmission) {
	handler.upgrade = gate
}

func (handler *codexTerminatingWebSocketHandler) BeginDrain() {
	if handler != nil && handler.drain != nil {
		handler.drainOnce.Do(func() { close(handler.drain) })
	}
}

func (handler *codexTerminatingWebSocketHandler) Serve(ctx context.Context, downstream *websocket.Conn, header http.Header) error {
	if downstream == nil {
		return ErrCodexLeaseWriterUnavailable
	}
	token := ""
	if ctx != nil {
		token, _ = ctx.Value(cqCompactionTokenContextKey{}).(string)
	}
	downstream.SetReadLimit(codexWebSocketUpstreamRequestMaxBytes)
	bound := &providerBoundWebSocketConn{websocketRelayConn: codexWSRequestConn{Conn: downstream}, normalise: func(body []byte) ([]byte, error) {
		restored, _, err := normaliseCQCompactionInput(header, body, token)
		return restored, err
	}}
	return handler.serve(ctx, bound, header)
}

func (handler *codexTerminatingWebSocketHandler) ServeInitial(ctx context.Context, downstream *websocket.Conn, header http.Header, kind int, payload []byte, acceptsModel func(string) bool) error {
	if downstream == nil {
		return ErrCodexLeaseWriterUnavailable
	}
	bound := &providerBoundWebSocketConn{websocketRelayConn: codexWSRequestConn{Conn: downstream}, acceptsModel: acceptsModel}
	token := ""
	if ctx != nil {
		token, _ = ctx.Value(cqCompactionTokenContextKey{}).(string)
	}
	bound.normalise = func(body []byte) ([]byte, error) {
		restored, _, err := normaliseCQCompactionInput(header, body, token)
		return restored, err
	}
	return handler.serve(ctx, &prefetchedWebSocketConn{websocketRelayConn: bound, kind: kind, payload: payload, pending: true}, header)
}

func (handler *codexTerminatingWebSocketHandler) serve(ctx context.Context, downstream websocketRelayConn, header http.Header) error {
	if handler == nil || downstream == nil || handler.plans == nil || handler.upstream == nil || handler.upstreamURL == "" {
		return ErrCodexLeaseWriterUnavailable
	}
	generation := handler.generation.Add(1)
	if generation == 0 {
		return ErrCodexLeaseWriterUnavailable
	}
	stallProbe := false
	if ctx != nil {
		stallProbe, _ = ctx.Value(codexWSStallProbeKey{}).(bool)
	}
	broker, err := newCodexTerminatingWSBroker(codexTerminatingWSBrokerConfig{
		Plans:                handler.plans,
		Upstream:             handler.upstream,
		Refresher:            handler.refresher,
		Capacity:             handler.capacity,
		CyberEligibility:     handler.cyber,
		UpstreamURL:          handler.upstreamURL,
		Headers:              header,
		DownstreamGeneration: generation,
		PrewarmTimeout:       handler.prewarmTimeout,
		stallProbe:           stallProbe,
		Drain:                handler.drain,
		UpgradeAdmission:     handler.upgrade,
	})
	if err != nil {
		return err
	}
	return broker.Serve(ctx, downstream)
}

type codexWSUpstreamDialer interface {
	Dial(context.Context, RouteChoice, CandidateAttempt, string, http.Header, func(CandidateAttempt)) (websocketRelayConn, *http.Response, []byte, CandidateAttempt, error)
}

type codexWebSocketPrewarmPlanner interface {
	planWebSocketPrewarm(context.Context, CodexHTTPRequestPlanInput) (CodexFrozenDispatchPlan, error)
	beginWebSocketPrewarm(CodexHTTPRequestPlanInput) (CodexPrewarmReservation, error)
	bindWebSocketPrewarm(CodexPrewarmReservation, codex.AccountKey, uint64, uint64) (CodexPrewarmReservation, error)
	readyWebSocketPrewarm(CodexPrewarmReservation, string, string) (CodexPrewarmReservation, error)
	cancelWebSocketPrewarm(CodexPrewarmReservation) error
	adoptWebSocketPrewarm(context.Context, CodexHTTPRequestPlanInput, CodexPrewarmReservation, CodexPrewarmAdoptionRevalidator) (CodexPreparedHTTPRequest, error)
}

type codexExplicitWSUpstreamDialer struct {
	executor ExplicitWebSocketExecutor
}

func (dialer codexExplicitWSUpstreamDialer) reserveDispatchError(account codex.AccountKey) error {
	if checker, ok := dialer.executor.(interface{ reserveDispatchError(codex.AccountKey) error }); ok {
		return checker.reserveDispatchError(account)
	}
	return nil
}

func (dialer codexExplicitWSUpstreamDialer) Dial(ctx context.Context, choice RouteChoice, attempt CandidateAttempt, upstreamURL string, header http.Header, onDispatch func(CandidateAttempt)) (websocketRelayConn, *http.Response, []byte, CandidateAttempt, error) {
	if dialer.executor == nil {
		return nil, nil, nil, attempt, ErrCodexLeaseWriterUnavailable
	}
	conn, response, body, actual, err := executeCodexWebSocketAttempt(dialer.executor, ctx, choice, attempt, upstreamURL, header, onDispatch)
	if conn == nil {
		return nil, response, body, actual, err
	}
	return conn, response, body, actual, err
}

type codexWSStallProbeKey struct{}

type codexTerminatingWSBrokerConfig struct {
	UpgradeAdmission     *RuntimeUpgradeAdmission
	Plans                CodexNativeHTTPRequestPlanner
	Upstream             codexWSUpstreamDialer
	Refresher            codex.CredentialReferenceRefresher
	Capacity             *CodexCapacityLedger
	CyberEligibility     *CyberEligibilityStore
	UpstreamURL          string
	Headers              http.Header
	AcceptedRevision     codex.Revision
	DownstreamGeneration uint64
	PrewarmTimeout       time.Duration
	ResponseIdleTimeout  time.Duration
	traceStallAfter      time.Duration
	stallProbe           bool
	Drain                <-chan struct{}
}

type codexTerminatingWSBroker struct {
	config             codexTerminatingWSBrokerConfig
	upstreamGeneration uint64
}

const (
	codexWSIdleKeepAliveInterval  = 30 * time.Second
	codexWSControlWriteTimeout    = time.Second
	codexWSPrewarmResponseTimeout = 10 * time.Second
	codexWSResponseIdleTimeout    = 5 * time.Minute
	codexWSTraceStallAfter        = 30 * time.Second
)

type codexWSFrameObservationSinkContextKey struct{}

type codexWSFrameObservationSink func(*routeDiagnostics)

func withCodexWSFrameObservationSink(ctx context.Context, sink codexWSFrameObservationSink) context.Context {
	return context.WithValue(ctx, codexWSFrameObservationSinkContextKey{}, sink)
}

func emitAcceptedCodexWSFrameObservation(ctx context.Context, diagnostics *routeDiagnostics) {
	if ctx == nil || diagnostics == nil {
		return
	}
	sink, _ := ctx.Value(codexWSFrameObservationSinkContextKey{}).(codexWSFrameObservationSink)
	if sink != nil {
		sink(diagnostics)
	}
}

type codexWSActiveUpstream struct {
	traceID              string
	probe                *codexWSPeerProbe
	conn                 websocketRelayConn
	account              codex.AccountKey
	interruptResponseID  string
	attempt              CandidateAttempt
	generation           uint64
	usesCallerCredential bool
	readCancel           context.CancelFunc
	readFrames           <-chan codexWSUpstreamRead
	readDone             <-chan struct{}
	idleCancel           context.CancelFunc
	idleDone             <-chan error
	prewarm              CodexPrewarmReservation
}

func codexWSActiveUpstreamMatchesFirstAttempt(active *codexWSActiveUpstream, account CodexFrozenDispatchAccount) bool {
	if active == nil || active.conn == nil || active.account != account.Choice().AccountKey {
		return false
	}
	attempts := account.Attempts()
	return len(attempts) != 0 && active.attempt == attempts[0]
}

func codexWSActiveUpstreamMatchesAnchoredCandidate(active *codexWSActiveUpstream, account CodexFrozenDispatchAccount) bool {
	if active == nil || active.conn == nil || active.account != account.Choice().AccountKey || active.attempt.Candidate.CandidateID == "" {
		return false
	}
	// Response anchors belong to the established provider socket. Inventory may
	// publish a newer revision while that socket remains authenticated, so an
	// anchored successor keeps it only while credential identity is unchanged.
	for _, attempt := range account.Attempts() {
		if active.attempt.Candidate == attempt.Candidate && active.attempt.Source == attempt.Source {
			return true
		}
	}
	return false
}

type codexWSDialResult struct {
	connectionID   string
	connectionUse  string
	lifecycle      *codexWSLifecycle
	preparedHandle *CodexLeaseRequestHandle
	wrapped        CodexWrappedError
	response       *http.Response
	body           []byte
	err            error
}

type codexWSUpstreamRead struct {
	readAt      time.Time
	messageType int
	payload     []byte
	err         error
}

type codexWSDownstreamReader struct {
	conn     websocketRelayConn
	cancel   context.CancelFunc
	frames   <-chan codexWSUpstreamRead
	deferred *codexWSUpstreamRead
	terminal <-chan error
	done     <-chan struct{}
}

type codexWSTerminalTraceKey struct{}

type codexWSTerminalTrace struct {
	event *CodexTraceEvent
}

func newCodexTerminatingWSBroker(config codexTerminatingWSBrokerConfig) (*codexTerminatingWSBroker, error) {
	if config.Plans == nil || config.Upstream == nil || config.UpstreamURL == "" || config.DownstreamGeneration == 0 {
		return nil, fmt.Errorf("%w: incomplete terminating WebSocket broker", ErrCodexLeaseWriterUnavailable)
	}
	if config.PrewarmTimeout <= 0 {
		config.PrewarmTimeout = codexWSPrewarmResponseTimeout
	}
	if config.ResponseIdleTimeout <= 0 {
		config.ResponseIdleTimeout = codexWSResponseIdleTimeout
	}
	if config.traceStallAfter <= 0 {
		config.traceStallAfter = codexWSTraceStallAfter
	}
	config.Headers = config.Headers.Clone()
	return &codexTerminatingWSBroker{config: config}, nil
}

func (broker *codexTerminatingWSBroker) Serve(ctx context.Context, downstream websocketRelayConn) error {
	if broker == nil || downstream == nil {
		return ErrCodexLeaseWriterUnavailable
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var upgrade <-chan struct{}
	if gate := broker.config.UpgradeAdmission; gate != nil {
		release, err := gate.beginSession()
		if err != nil {
			_ = downstream.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseServiceRestart, "proxy upgrading"), time.Now().Add(time.Second))
			return nil
		}
		defer release()
		upgrade = gate.PauseSignal()
	}
	serveCtx, cancelServe := context.WithCancel(ctx)
	downstreamReader := startCodexWSDownstreamReader(serveCtx, cancelServe, downstream)
	serveCtx = context.WithValue(serveCtx, codexWSDownstreamReaderKey{}, downstreamReader)
	defer downstreamReader.close()
	wsFallback, _ := ctx.Value(codexWSSubscriptionFallbackKey{}).(*codexWSSubscriptionFallback)
	paidFallback := codexWSOpenAIAPIFallbackFromContext(ctx)
	if paidFallback != nil {
		paidFallback.capacity = broker.config.Capacity
		paidFallback.plans = broker.config.Plans
	}
	var active codexWSActiveUpstream
	lastFrameStart := CodexTraceStart{Transport: "websocket"}
	responseSink, _ := ctx.Value(codexWSResponseMetricsSinkKey{}).(codexWSResponseMetricsSink)
	defer func() {
		broker.cancelActivePrewarm(&active)
		closeCodexWSActiveUpstream(&active)
	}()
	for {
		select {
		case <-upgrade:
			_ = downstream.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseServiceRestart, "proxy upgrading"), time.Now().Add(time.Second))
			return nil
		case <-broker.config.Drain:
			_ = downstream.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseGoingAway, "proxy restarting"), time.Now().Add(time.Second))
			return nil
		default:
		}
		messageType, encoded, receivedAt, err := downstreamReader.readTimed(ctx, serveCtx, broker.config.Drain, upgrade)
		if errors.Is(err, errCodexWSUpgrading) {
			_ = downstream.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseServiceRestart, "proxy upgrading"), time.Now().Add(time.Second))
			return nil
		}
		if errors.Is(err, errCodexWSDraining) {
			_ = downstream.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseGoingAway, "proxy restarting"), time.Now().Add(time.Second))
			return nil
		}
		if err != nil {
			return classifyCodexWSDownstreamReadError(err)
		}
		if codexWSInterruptResponseID(messageType, encoded) != "" {
			clearBytes(encoded)
			emitCodexTrace(withCodexTraceSpan(serveCtx, lastFrameStart), CodexTraceEvent{
				Phase: "downstream_frame", EventName: codexWSInterruptEvent, Outcome: "ignored", Reason: "no_active_response",
			})
			continue
		}
		releaseTurn := func() {}
		if gate := broker.config.UpgradeAdmission; gate != nil {
			release, err := gate.BeginTurn()
			if err != nil {
				clearBytes(encoded)
				_ = downstream.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseServiceRestart, "proxy upgrading"), time.Now().Add(time.Second))
				return nil
			}
			releaseTurn = release
		}
		pending, err := newCodexWSPendingFrameOwned(messageType, encoded)
		if err != nil {
			releaseTurn()
			failure := classifyCodexWebSocketFailure(err)
			emitCodexTrace(withCodexTraceSpan(serveCtx, lastFrameStart), CodexTraceEvent{
				Phase: "downstream_frame", Stage: string(failure.Stage), Outcome: "rejected",
				Reason: string(failure.Reason), FrameType: string(failure.FrameType),
				FrameBytes: len(encoded), EventName: string(failure.EventType), ErrorClass: string(failure.FrameDetail),
			})
			return err
		}
		lastFrameStart = codexTraceStartFromRouteDiagnostics(pending.diagnostics, "websocket")
		frameCtx := withCodexTraceSpan(serveCtx, lastFrameStart)
		terminalTrace := &codexWSTerminalTrace{}
		frameCtx = context.WithValue(frameCtx, codexWSTerminalTraceKey{}, terminalTrace)
		pending.diagnostics.applyCodexTrace(frameCtx)
		if responseSink != nil {
			pending.diagnostics.startCodexTrace(receivedAt)
			tier, _ := codexRequestTierAndStream(encoded)
			pending.diagnostics.trace.setRequestedTier(tier)
			frameCtx = context.WithValue(frameCtx, codexWSRequestDialTraceKey{}, pending.diagnostics.trace)
		}
		mergeRouteDiagnostics(frameCtx, pending.diagnostics)
		emitAcceptedCodexWSFrameObservation(frameCtx, pending.diagnostics)
		emitCodexTrace(frameCtx, CodexTraceEvent{
			Phase: "downstream_frame", Outcome: "accepted", FrameType: codexTraceWebSocketFrameType(messageType), FrameBytes: len(encoded),
		})
		emitCodexRawTracePayload(frameCtx, PayloadEvent{
			Provider: "codex", RouteKind: "codex_websocket_frame", Direction: "downstream_request",
			FrameType: codexTraceWebSocketFrameType(messageType), Complete: true,
		}, encoded)
		if wsFallback != nil && wsFallback.selected {
			err = wsFallback.serve(frameCtx, messageType, pending.encoded)
		} else if paidFallback != nil && paidFallback.selected && pending.request.HasPreviousResponseID {
			err = paidFallback.serveContinuation(frameCtx, pending)
		} else if wsFallback != nil && wsFallback.hasState(pending.encoded) {
			err = errSharedBudgetContinuation
		} else {
			if paidFallback != nil {
				paidFallback.selected = false
				paidFallback.dispatched = false
				paidFallback.state = responsesHTTPBridgeState{}
				paidFallback.accounts, paidFallback.rejected = nil, nil
			}
			err = broker.serveFrame(frameCtx, downstream, pending, &active)
			var limit *CachedUsageLimitError
			if wsFallback != nil {
				if (errors.Is(err, errSharedBudgetFallback) || errors.As(err, &limit)) &&
					wsFallback.eligible(frameCtx, pending) {
					wsFallback.selected = true
					broker.cancelActivePrewarm(&active)
					closeCodexWSActiveUpstream(&active)
					err = wsFallback.serve(frameCtx, messageType, pending.encoded)
				} else if err == nil && !pending.prewarm && (paidFallback == nil || !paidFallback.dispatched) {
					wsFallback.nativeTurn = true
				}
			}
			if paidFallback != nil && (wsFallback == nil || !wsFallback.selected) {
				if errors.As(err, &limit) && len(limit.openAIAPIFallbackAccounts) != 0 {
					paidFallback.accounts = limit.openAIAPIFallbackAccounts
					if handled, fallbackErr := paidFallback.tryFrame(frameCtx, pending); handled {
						err = fallbackErr
					}
				}
				if paidFallback.dispatched {
					broker.cancelActivePrewarm(&active)
					closeCodexWSActiveUpstream(&active)
				} else if err == nil && terminalTrace.event == nil && !pending.prewarm {
					paidFallback.nativeTurn = true
				}
			}
		}
		finishCacheProfileWebSocket(frameCtx, "interrupted")
		if responseSink != nil {
			if err != nil || terminalTrace.event != nil {
				pending.diagnostics.trace.endWithoutResponse("failed")
			}
			responseSink(pending.diagnostics, pending.diagnostics.responseMetrics)
		}
		pending.Release()
		var limit *CachedUsageLimitError
		if errors.As(err, &limit) {
			if writeErr := writeCodexWSMessage(serveCtx, downstream, websocket.TextMessage, []byte(`{"type":"error","status":429,"error":{"type":"usage_limit_reached","message":"The usage limit has been reached"}}`)); writeErr != nil {
				releaseTurn()
				return writeErr
			}
			releaseTurn()
			continue
		}
		if err != nil {
			releaseTurn()
			failure := classifyCodexWebSocketFailure(err)
			if failure.Stage == "upstream_dial" {
				noteCodexObservation(frameCtx, codexObservationFields{Decision: "broker_failed", Reason: string(failure.Reason)})
			}
			closeCode, closeReason := codexTraceWebSocketClose(err)
			emitCodexTrace(frameCtx, CodexTraceEvent{
				Phase: "terminal", Stage: string(failure.Stage), Outcome: "error", Reason: string(failure.Reason),
				ErrorClass: string(failure.ErrorType), UpstreamStatus: parseCodexTraceStatus(failure.ErrorStatus), CloseCode: closeCode, CloseReason: closeReason,
			})
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if serveCtx.Err() != nil && errors.Is(err, context.Canceled) {
				return classifyCodexWSDownstreamReadError(downstreamReader.terminalError())
			}
			return err
		}
		if terminalTrace.event != nil {
			emitCodexTrace(frameCtx, *terminalTrace.event)
		} else {
			emitCodexTrace(frameCtx, CodexTraceEvent{Phase: "terminal", Outcome: "success"})
		}
		releaseTurn()
	}
}

func markCodexWSProviderTerminal(ctx context.Context, eventName, reason, errorClass, accountHint string, status int) {
	trace, _ := ctx.Value(codexWSTerminalTraceKey{}).(*codexWSTerminalTrace)
	if trace == nil {
		return
	}
	trace.event = &CodexTraceEvent{
		Phase: "terminal", Stage: "upstream_response", Outcome: "error", EventName: eventName,
		Reason: reason, ErrorClass: errorClass, AccountHint: accountHint, UpstreamStatus: status,
	}
}

func codexWSProviderFailureClassification(hardLimit, authFailure bool) (string, string) {
	if hardLimit {
		return "capacity_exhausted", "capacity_exhausted"
	}
	if authFailure {
		return "auth_rejected", "auth_rejected"
	}
	return "provider_failed", "provider_error"
}

func startCodexWSDownstreamReader(ctx context.Context, cancel context.CancelFunc, conn websocketRelayConn) *codexWSDownstreamReader {
	frames := make(chan codexWSUpstreamRead, 1)
	terminal := make(chan error, 1)
	done := make(chan struct{})
	reader := &codexWSDownstreamReader{conn: conn, cancel: cancel, frames: frames, terminal: terminal, done: done}
	go func() {
		defer close(done)
		defer close(frames)
		defer func() {
			if recover() != nil {
				terminal <- errors.New("Codex downstream WebSocket read failed")
				cancel()
			}
		}()
		for {
			messageType, payload, err := readCodexWSMessage(ctx, conn)
			if err != nil {
				terminal <- err
				cancel()
				return
			}
			select {
			case frames <- codexWSUpstreamRead{messageType: messageType, payload: payload, readAt: time.Now()}:
			case <-ctx.Done():
				clearBytes(payload)
				return
			}
		}
	}()
	return reader
}

var errCodexWSDraining = errors.New("Codex WebSocket draining")

var errCodexWSUpgrading = errors.New("Codex WebSocket upgrading")

func (reader *codexWSDownstreamReader) read(parent, ctx context.Context, drain, upgrade <-chan struct{}) (int, []byte, error) {
	messageType, payload, _, err := reader.readTimed(parent, ctx, drain, upgrade)
	return messageType, payload, err
}

func (reader *codexWSDownstreamReader) readTimed(parent, ctx context.Context, drain, upgrade <-chan struct{}) (int, []byte, time.Time, error) {
	if reader == nil {
		return 0, nil, time.Time{}, ErrCodexLeaseWriterUnavailable
	}
	if reader.deferred != nil {
		frame := reader.deferred
		reader.deferred = nil
		return frame.messageType, frame.payload, frame.readAt, nil
	}
	select {
	case <-upgrade:
		return 0, nil, time.Time{}, errCodexWSUpgrading
	case <-drain:
		return 0, nil, time.Time{}, errCodexWSDraining
	case frame, ok := <-reader.frames:
		if ok {
			return frame.messageType, frame.payload, frame.readAt, nil
		}
		return 0, nil, time.Time{}, reader.terminalError()
	case <-ctx.Done():
		if parent != nil && parent.Err() != nil {
			return 0, nil, time.Time{}, parent.Err()
		}
		return 0, nil, time.Time{}, reader.terminalError()
	}
}

func (reader *codexWSDownstreamReader) terminalError() error {
	if reader == nil {
		return ErrCodexLeaseWriterUnavailable
	}
	select {
	case err := <-reader.terminal:
		return err
	default:
		return context.Canceled
	}
}

func (reader *codexWSDownstreamReader) close() {
	if reader == nil {
		return
	}
	reader.cancel()
	_ = reader.conn.SetReadDeadline(time.Now())
	<-reader.done
	if reader.deferred != nil {
		clearBytes(reader.deferred.payload)
		reader.deferred = nil
	}
	for frame := range reader.frames {
		clearBytes(frame.payload)
	}
}

func classifyCodexWSDownstreamReadError(err error) error {
	if errors.Is(err, websocket.ErrReadLimit) {
		return newCodexWebSocketBrokerError(codexWebSocketFailureStageDownstreamRead, codexWebSocketFailureReasonMessageTooBig)
	}
	var closeErr *websocket.CloseError
	if errors.Is(err, io.EOF) || errors.As(err, &closeErr) {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrCodexWSInvalidFrame) {
		return err
	}
	return newCodexWebSocketBrokerError(codexWebSocketFailureStageDownstreamRead, codexWebSocketFailureReasonDownstreamReadFailed)
}

func startCodexWSUpstreamReader(ctx context.Context, active *codexWSActiveUpstream) {
	if active == nil || active.conn == nil || active.readCancel != nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	readCtx, cancel := context.WithCancel(ctx)
	frames := make(chan codexWSUpstreamRead)
	done := make(chan struct{})
	conn := active.conn
	active.readCancel = cancel
	active.readFrames = frames
	active.readDone = done
	go func() {
		defer close(done)
		defer close(frames)
		defer func() {
			if recover() != nil {
				select {
				case frames <- codexWSUpstreamRead{err: errors.New("Codex upstream WebSocket read failed")}:
				case <-readCtx.Done():
				}
			}
		}()
		for {
			messageType, payload, err := conn.ReadMessage()
			select {
			case frames <- codexWSUpstreamRead{messageType: messageType, payload: payload, err: err, readAt: time.Now()}:
			case <-readCtx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
}

func readCodexWSActiveMessage(ctx context.Context, active *codexWSActiveUpstream) codexWSUpstreamRead {
	if active == nil || active.conn == nil {
		return codexWSUpstreamRead{err: ErrCodexLeaseWriterUnavailable}
	}
	if active.readFrames == nil {
		messageType, payload, err := readCodexWSMessage(ctx, active.conn)
		return codexWSUpstreamRead{messageType: messageType, payload: payload, err: err, readAt: time.Now()}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case result, ok := <-active.readFrames:
		if !ok {
			return codexWSUpstreamRead{err: errors.New("Codex upstream WebSocket read failed")}
		}
		return result
	case <-ctx.Done():
		return codexWSUpstreamRead{err: ctx.Err()}
	}
}

func codexWSIdleUpstreamError(active *codexWSActiveUpstream) error {
	if active == nil || active.readFrames == nil {
		return nil
	}
	for {
		select {
		case result, ok := <-active.readFrames:
			if !ok || result.err != nil {
				return newCodexWebSocketBrokerError(codexWebSocketFailureStageUpstreamIdle, codexWebSocketFailureReasonUpstreamClosed)
			}
			if active.interruptResponseID != "" && codexWSInterruptAcknowledgementID(result) == active.interruptResponseID {
				active.interruptResponseID = ""
				continue
			}
			if !codexWSIdleMaintenanceFrame(result) {
				return newCodexWebSocketBrokerError(codexWebSocketFailureStageUpstreamIdle, codexWebSocketFailureReasonUpstreamClosed)
			}
		default:
			return nil
		}
	}
}

func codexWSIdleMaintenanceFrame(result codexWSUpstreamRead) bool {
	if result.messageType != websocket.TextMessage {
		return false
	}
	observation := classifyCodexSSEData(result.payload)
	switch observation.Type {
	case "codex.rate_limits":
		if observation.Kind != CodexSSERateLimits {
			return false
		}
		_, err := ParseCodexRateLimitEvent(result.payload)
		return err == nil
	case "keepalive", "responsesapi.websocket_timing":
		return observation.Kind == CodexSSEIgnored
	default:
		return false
	}
}

func closeCodexWSActiveConnection(active *codexWSActiveUpstream) {
	if active == nil {
		return
	}
	if active.idleCancel != nil {
		active.idleCancel()
		if active.idleDone != nil {
			<-active.idleDone
		}
	}
	active.idleCancel = nil
	active.idleDone = nil
	if active.readCancel != nil {
		active.readCancel()
	}
	if active.conn != nil {
		_ = active.conn.Close()
	}
	if active.readDone != nil {
		<-active.readDone
	}
	active.conn = nil
	active.readCancel = nil
	active.readFrames = nil
	active.readDone = nil
}

func closeCodexWSActiveUpstream(active *codexWSActiveUpstream) {
	if active == nil {
		return
	}
	closeCodexWSActiveConnection(active)
	*active = codexWSActiveUpstream{}
}

func serveCodexWSIdleKeepalive(ctx context.Context, upstream websocketRelayConn, ticks <-chan time.Time) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if upstream == nil {
		return ErrCodexLeaseWriterUnavailable
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticks:
			if err := upstream.WriteControl(websocket.PingMessage, nil, time.Now().Add(codexWSControlWriteTimeout)); err != nil {
				return fmt.Errorf("Codex upstream WebSocket idle keepalive failed")
			}
		}
	}
}

func (broker *codexTerminatingWSBroker) startIdleUpstreamKeepalive(ctx context.Context, active *codexWSActiveUpstream) {
	if broker == nil || active == nil || active.conn == nil || active.idleCancel != nil {
		return
	}
	idleCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	upstream := active.conn
	active.idleCancel = cancel
	active.idleDone = done
	go func() {
		var err error
		defer func() {
			if recover() != nil {
				err = fmt.Errorf("Codex upstream WebSocket idle keepalive failed")
			}
			done <- err
		}()
		ticker := time.NewTicker(codexWSIdleKeepAliveInterval)
		defer ticker.Stop()
		err = serveCodexWSIdleKeepalive(idleCtx, upstream, ticker.C)
	}()
}

func (broker *codexTerminatingWSBroker) stopIdleUpstreamKeepalive(active *codexWSActiveUpstream) error {
	if broker == nil || active == nil || active.idleCancel == nil || active.idleDone == nil {
		return nil
	}
	active.idleCancel()
	err := <-active.idleDone
	active.idleCancel = nil
	active.idleDone = nil
	return err
}

func (broker *codexTerminatingWSBroker) serveFrame(ctx context.Context, downstream websocketRelayConn, pending *codexWSPendingFrame, active *codexWSActiveUpstream) error {
	if retry := newCodexScheduledQuotaRetry(broker.config.Plans); retry != nil {
		retry.keepAlive = func() error {
			if err := downstream.WriteControl(websocket.PingMessage, nil, time.Now().Add(codexWSControlWriteTimeout)); err != nil {
				return err
			}
			if active != nil && active.conn != nil {
				return active.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(codexWSControlWriteTimeout))
			}
			return nil
		}
		ctx = context.WithValue(ctx, codexWSScheduledQuotaRetryKey{}, retry)
	}
	return broker.serveFrameReserveAttempt(ctx, downstream, pending, active, -1)
}

func (broker *codexTerminatingWSBroker) serveFrameReserveAttempt(ctx context.Context, downstream websocketRelayConn, pending *codexWSPendingFrame, active *codexWSActiveUpstream, reserveRetries int) error {
	if err := broker.stopIdleUpstreamKeepalive(active); err != nil {
		emitCodexTrace(ctx, CodexTraceEvent{Phase: "upstream_idle", Outcome: "error", Reason: codexTraceErrorReason(err)})
		closeCodexWSActiveUpstream(active)
		if pending != nil && !pending.portable {
			return writeCodexWSAccountUnavailableClose(downstream)
		}
	}
	if idleErr := codexWSIdleUpstreamError(active); idleErr != nil {
		emitCodexTrace(ctx, CodexTraceEvent{Phase: "upstream_idle", Outcome: "closed", Reason: codexTraceErrorReason(idleErr)})
		closeCodexWSActiveUpstream(active)
		if codexWSIdleUpstreamClosed(idleErr) && pending != nil && !pending.portable {
			return writeCodexWSAccountUnavailableClose(downstream)
		}
		if !codexWSIdleUpstreamClosed(idleErr) {
			return idleErr
		}
	}
	if pending.prewarm {
		return broker.servePrewarm(ctx, downstream, pending, active)
	}
	if pending != nil && !pending.portable && (active == nil || active.prewarm.State != CodexPrewarmReady) {
		account := codex.AccountKey("")
		if active != nil {
			account = active.account
		}
		if planner, ok := broker.config.Plans.(interface {
			ShouldRedistribute(context.Context, CodexProtocolRequest, codex.AccountKey) bool
		}); ok && planner.ShouldRedistribute(ctx, pending.request, account) {
			closeCodexWSActiveUpstream(active)
			emitCodexTrace(ctx, CodexTraceEvent{Phase: "failover", Outcome: "resynchronise", Reason: "quota_redistribution", Retry: true})
			return writeCodexWSAccountUnavailableClose(downstream)
		}
	}
	// A ready prewarm is this turn's anchor, not a prior Cyber turn.
	if pending != nil && !pending.portable && active != nil && active.account != "" && active.prewarm.State != CodexPrewarmReady {
		if planner, ok := broker.config.Plans.(interface {
			ShouldResetCyberOff(context.Context, CodexProtocolRequest, codex.AccountKey) bool
		}); ok && planner.ShouldResetCyberOff(ctx, pending.request, active.account) {
			closeCodexWSActiveUpstream(active)
			emitCodexTrace(ctx, CodexTraceEvent{Phase: "failover", Outcome: "resynchronise", Reason: "cyber_disabled", Retry: true})
			return writeCodexWSAccountUnavailableClose(downstream)
		}
	}
	input := CodexHTTPRequestPlanInput{
		Encoded:          pending.encoded,
		AcceptedRevision: broker.config.AcceptedRevision,
	}
	var prepared CodexPreparedHTTPRequest
	var err error
	adoptedPrewarm := false
	if active.prewarm.State == CodexPrewarmReady {
		planner, ok := broker.config.Plans.(codexWebSocketPrewarmPlanner)
		if !ok {
			return ErrCodexLeaseWriterUnavailable
		}
		if pending.request.PreviousResponseID != active.prewarm.ResponseAnchor {
			err = planner.cancelWebSocketPrewarm(active.prewarm)
			if err == nil {
				active.prewarm = CodexPrewarmReservation{}
				prepared, err = broker.config.Plans.Build(ctx, input)
			}
		} else {
			prepared, err = planner.adoptWebSocketPrewarm(ctx, input, active.prewarm, func(ctx context.Context, account codex.AccountKey, fence CodexPrewarmAdoptionFence) error {
				if active.conn == nil || active.account != account || active.generation != fence.UpstreamSocketGeneration ||
					broker.config.DownstreamGeneration != fence.DownstreamSocketGeneration || active.prewarm.Generation != fence.ReservationGeneration {
					return ErrCodexContinuity
				}
				return ctx.Err()
			})
			if err == nil {
				adoptedPrewarm = true
				active.prewarm = CodexPrewarmReservation{}
			} else {
				var planErr *CodexHTTPRequestPlanError
				if errors.As(err, &planErr) && planErr.Code == CodexHTTPRequestPlanDispatch &&
					(planErr.Reason == CodexRequestFailureSessionPolicyContinuity || planErr.Reason == CodexRequestFailureCapabilityRouteUnavailable) {
					// The provisional anchor belongs to an account this request
					// cannot use. Ask for full history before creating a durable lease.
					if cancelErr := planner.cancelWebSocketPrewarm(active.prewarm); cancelErr != nil {
						return newCodexHTTPRequestPlanError(CodexHTTPRequestPlanBegin, cancelErr)
					}
					closeCodexWSActiveUpstream(active)
					emitCodexTrace(ctx, CodexTraceEvent{Phase: "failover", Outcome: "resynchronise", Reason: "prewarm_policy_changed", Retry: true})
					return writeCodexWSAccountUnavailableClose(downstream)
				}
			}
		}
	} else {
		prepared, err = broker.config.Plans.Build(ctx, input)
	}
	if err != nil {
		var limit *CachedUsageLimitError
		if errors.As(err, &limit) {
			now := time.Now()
			startWSWorkload(ctx, now, pending, nil, 0, nil).finish(now, "blocked")
			retry := codexWSScheduledQuotaRetry(ctx)
			retry.scope(limit.weeklyRefillAccounts)
			fallback, _ := ctx.Value(codexWSSubscriptionFallbackKey{}).(*codexWSSubscriptionFallback)
			if retry.try(ctx) || ((fallback == nil || !fallback.eligible(ctx, pending)) && retry.hold(ctx)) {
				return broker.serveFrameReserveAttempt(ctx, downstream, pending, active, reserveRetries)
			}
		}
		if broker.shouldResetCyberPlanFailure(err, pending, active) {
			closeCodexWSActiveUpstream(active)
			emitCodexTrace(ctx, CodexTraceEvent{Phase: "failover", Outcome: "resynchronise", Reason: "cyber_access_unavailable", Retry: true})
			return writeCodexWSAccountUnavailableClose(downstream)
		}
		return err
	}
	if prepared.Frozen != nil {
		defer prepared.Frozen.Release()
	}
	if prepared.leaseHandle == nil {
		return codexWSAbandonPrepared(ctx, prepared.Lifecycle, ErrCodexLeaseWriterUnavailable)
	}
	requestFrame, err := codexWSPreparedPendingFrame(prepared.Frozen, pending)
	if err != nil {
		return codexWSAbandonPrepared(ctx, prepared.Lifecycle, err)
	}
	if requestFrame != pending {
		defer requestFrame.Release()
		requestFrame.diagnostics = pending.diagnostics
	}
	if displaced := prepared.leaseHandle.displacedWebSocketTurnState(); displaced != "" {
		store := prepared.leaseHandle.runtime.store
		clean, err := codexWSWithoutDisplacedTurnState(requestFrame, store, displaced)
		if err != nil {
			return codexWSAbandonPrepared(ctx, prepared.Lifecycle, err)
		}
		if clean != requestFrame {
			defer clean.Release()
			requestFrame = clean
		}
		headers := broker.config.Headers
		state, found, err := ParseCodexTurnStateHeader(headers)
		if err != nil {
			return codexWSAbandonPrepared(ctx, prepared.Lifecycle, err)
		}
		if found && constantTimeCodexLeaseDigestEqual(displaced, store.hash("turn-state", state)) {
			broker.config.Headers = headers.Clone()
			deleteCodexTurnStateHeader(broker.config.Headers)
			defer func() { broker.config.Headers = headers }()
		}
	}
	codexWSScheduledQuotaRetry(ctx).scope(prepared.Dispatch.weeklyRefillAccounts)
	if paid := codexWSOpenAIAPIFallbackFromContext(ctx); paid != nil {
		paid.accounts = prepared.Dispatch.openAIAPIFallbackAccounts
	}
	accounts := codexWSDispatchAccounts(prepared.Dispatch)
	if len(accounts) == 0 {
		return codexWSAbandonPrepared(ctx, prepared.Lifecycle, prepared.Dispatch.TerminalError())
	}
	if retry := codexWSScheduledQuotaRetry(ctx); retry != nil && retry.restored && !pending.portable &&
		!codexWSActiveUpstreamMatchesAnchoredCandidate(active, accounts[0]) {
		if err := codexWSAbandonPreparedRequest(ctx, &prepared, nil); err != nil {
			return err
		}
		closeCodexWSActiveUpstream(active)
		return writeCodexWSAccountUnavailableClose(downstream)
	}
	resetCandidates := prepared.Dispatch.AccountUnavailableResetCandidates()
	resetAvailable := len(resetCandidates) != 0
	if reserveRetries < 0 {
		reserveRetries = len(resetCandidates)
		if len(prepared.temporarilyUnavailable) != 0 {
			reserveRetries++
		}
	}
	if idleErr := codexWSIdleUpstreamError(active); idleErr != nil {
		closeCodexWSActiveUpstream(active)
		if codexWSIdleUpstreamClosed(idleErr) && !pending.portable {
			if err := codexWSAbandonPreparedRequest(ctx, &prepared, nil); err != nil {
				return err
			}
			return writeCodexWSAccountUnavailableClose(downstream)
		}
		if !codexWSIdleUpstreamClosed(idleErr) {
			return codexWSAbandonPreparedRequest(ctx, &prepared, idleErr)
		}
	}
	accountIndex := 0
	for {
		choice := accounts[accountIndex].Choice()
		emitCodexTrace(ctx, CodexTraceEvent{
			Phase: "account", Outcome: "considered", AccountHint: codexTraceAccountHint(choice.AccountKey),
			Attempt: accountIndex + 1, Retry: accountIndex > 0, Failover: accountIndex > 0,
		})
		account, refreshErr := broker.prepareAccount(ctx, accounts[accountIndex])
		if refreshErr != nil {
			emitCodexTrace(ctx, CodexTraceEvent{Phase: "credential_refresh", Outcome: "error", AccountHint: codexTraceAccountHint(choice.AccountKey), Reason: codexTraceErrorReason(refreshErr)})
			replacementSlot := uint32(0)
			if pending.portable && accountIndex+1 < len(accounts) {
				replacementSlot, err = codexWSReplacementSlot(prepared.leaseHandle, accounts[accountIndex+1].Choice().AccountKey)
				if err != nil {
					return codexWSAbandonPreparedRequest(ctx, &prepared, err)
				}
			}
			finishTrace := beginCodexTraceLeaseTransition(ctx, "account_unavailable", prepared.leaseHandle)
			next, unavailableErr := prepared.leaseHandle.RecordAccountUnavailableContext(ctx, replacementSlot)
			finishTrace(next, unavailableErr)
			if next != nil {
				prepared.leaseHandle = next
			}
			if unavailableErr != nil {
				return codexWSAbandonPreparedRequest(ctx, &prepared, errors.Join(refreshErr, unavailableErr))
			}
			if replacementSlot != 0 {
				accountIndex++
				emitCodexTrace(ctx, CodexTraceEvent{Phase: "failover", Outcome: "account", AccountHint: codexTraceAccountHint(accounts[accountIndex].Choice().AccountKey), Reason: "credential_refresh_failed", Retry: true, Failover: true})
				continue
			}
			prepared.receipt.terminal(CodexTurnReceiptRejected)
			if !pending.portable && resetAvailable {
				closeCodexWSActiveUpstream(active)
				return writeCodexWSAccountUnavailableClose(downstream)
			}
			return refreshErr
		}
		emitCodexTrace(ctx, CodexTraceEvent{Phase: "upstream_dial", Outcome: "started", AccountHint: codexTraceAccountHint(choice.AccountKey), Retry: accountIndex > 0, Failover: accountIndex > 0})
		dial := broker.connect(ctx, prepared.leaseHandle, prepared.receipt, account, active, requestFrame.request.PreviousResponseID != "")
		if dial.preparedHandle != nil {
			prepared.leaseHandle = dial.preparedHandle
		}
		dialStatus := 0
		if dial.response != nil && dial.connectionUse != "reused" {
			dialStatus = dial.response.StatusCode
		}
		dialOutcome := "success"
		if dial.err != nil || active.conn == nil {
			dialOutcome = "error"
		}
		if adoptedPrewarm && dial.connectionUse == "reused" {
			dial.connectionUse = "prewarmed"
		}
		emitCodexTrace(ctx, CodexTraceEvent{
			Phase: "upstream_dial", Outcome: dialOutcome, AccountHint: codexTraceAccountHint(choice.AccountKey),
			UpstreamConnectionID: dial.connectionID, UpstreamConnectionUse: dial.connectionUse,
			UpstreamStatus: dialStatus, Reason: codexTraceErrorReason(dial.err), Retry: accountIndex > 0,
			Failover: accountIndex > 0, ErrorClass: codexTraceWrappedErrorClass(dial.wrapped),
		})
		var reserveLimit *codexReserveLimitError
		if errors.As(dial.err, &reserveLimit) {
			var extraCreditsLimit *codexExtraCreditsLimitError
			extraCreditsBlocked := errors.As(dial.err, &extraCreditsLimit)
			reason := "reserve_active"
			if extraCreditsBlocked {
				reason = "extra_credits_blocked"
				if paid := codexWSOpenAIAPIFallbackFromContext(ctx); paid != nil {
					paid.rejected = append(paid.rejected, choice.AccountKey)
				}
			}
			now := time.Now()
			startWSWorkload(ctx, now, requestFrame, accounts, accountIndex, resetCandidates).finish(now, "blocked")
			finishLocalRejection := func(cause error) error {
				if dial.lifecycle != nil {
					return errors.Join(cause, dial.lifecycle.FinishRejected(dial.lifecycle.upstreamGeneration))
				}
				return codexWSAbandonPreparedRequest(ctx, &prepared, cause)
			}
			if !pending.portable && !resetAvailable {
				return finishLocalRejection(dial.err)
			}
			if dial.lifecycle != nil {
				prepared.leaseHandle = dial.lifecycle.handle
			}
			replacementSlot := uint32(0)
			if pending.portable && accountIndex+1 < len(accounts) {
				replacementSlot, err = codexWSReplacementSlot(prepared.leaseHandle, accounts[accountIndex+1].Choice().AccountKey)
				if err != nil {
					return finishLocalRejection(err)
				}
			}
			finishTrace := beginCodexTraceLeaseTransition(ctx, "account_unavailable", prepared.leaseHandle)
			next, unavailableErr := prepared.leaseHandle.RecordAccountUnavailableContext(ctx, replacementSlot)
			finishTrace(next, unavailableErr)
			if unavailableErr != nil {
				return finishLocalRejection(errors.Join(dial.err, unavailableErr))
			}
			prepared.leaseHandle = next
			closeCodexWSActiveUpstream(active)
			// A continuation belongs to the rejected socket. Codex must resend
			// full history on a new connection before we can change accounts.
			if !pending.portable {
				prepared.receipt.terminal(CodexTurnReceiptRejected)
				emitCodexTrace(ctx, CodexTraceEvent{Phase: "failover", Outcome: "resynchronise", Reason: reason, Retry: true})
				return writeCodexWSAccountUnavailableClose(downstream)
			}
			if replacementSlot != 0 {
				accountIndex++
				emitCodexTrace(ctx, CodexTraceEvent{Phase: "failover", Outcome: "account", AccountHint: codexTraceAccountHint(accounts[accountIndex].Choice().AccountKey), Reason: reason, Retry: true, Failover: true})
				continue
			}
			if resetAvailable && reserveRetries > 0 {
				return broker.serveFrameReserveAttempt(ctx, downstream, pending, active, reserveRetries-1)
			}
			if prepared.leaseHandle.record.EverAdmitted {
				if _, err := prepared.leaseHandle.CompleteAccountUnavailableCycleContext(ctx); err != nil {
					return errors.Join(dial.err, err)
				}
			}
			if extraCreditsBlocked {
				if paid := codexWSOpenAIAPIFallbackFromContext(ctx); paid != nil &&
					!prepared.leaseHandle.record.EverAdmitted &&
					codexAPIFallbackQuotaExhausted(paid.capacity, paid.accounts, paid.rejected) {
					extraCreditsLimit.openAIAPIFallbackAccounts = paid.accounts
				}
			}
			prepared.receipt.terminal(CodexTurnReceiptRejected)
			return dial.err
		}
		if dial.lifecycle == nil {
			if dial.err != nil {
				return codexWSAbandonPreparedRequest(ctx, &prepared, dial.err)
			}
			return codexWSAbandonPreparedRequest(ctx, &prepared, ErrCodexLeaseWriterUnavailable)
		}
		lifecycle := dial.lifecycle
		lifecycle.canResynchroniseOverload = broker.overloadRecoveryCheck(ctx, requestFrame, lifecycle.handle.record, choice, resetCandidates)
		replanQuota := reserveRetries > 0 && (len(prepared.temporarilyUnavailable) != 0 || (resetAvailable && len(accounts) == 1))
		rotated, err := broker.serveDispatchedFrame(ctx, downstream, requestFrame, lifecycle, accounts, &accountIndex, resetCandidates, replanQuota, active, dial)
		if err == errCodexWSScheduledQuotaRetry {
			return broker.serveFrameReserveAttempt(ctx, downstream, pending, active, reserveRetries)
		}
		if err == errCodexWSQuotaReplan {
			if len(prepared.temporarilyUnavailable) != 0 {
				if err := lifecycle.CompleteAccountUnavailableCycle(ctx, lifecycle.upstreamGeneration); err != nil {
					return err
				}
				prepared.refreshStaleReserve(ctx, broker.config.Plans)
			}
			broker.config.Headers = broker.config.Headers.Clone()
			deleteCodexTurnStateHeader(broker.config.Headers)
			emitCodexTrace(ctx, CodexTraceEvent{Phase: "failover", Outcome: "replan", Reason: "capacity_exhausted", Retry: true, Failover: true})
			return broker.serveFrameReserveAttempt(ctx, downstream, pending, active, reserveRetries-1)
		}
		if err != nil {
			return err
		}
		if !rotated {
			return nil
		}
		prepared.leaseHandle = lifecycle.handle
	}
}

func codexWSIdleUpstreamClosed(err error) bool {
	var brokerErr *codexWebSocketBrokerError
	return errors.As(err, &brokerErr) &&
		brokerErr.failure.Stage == codexWebSocketFailureStageUpstreamIdle &&
		brokerErr.failure.Reason == codexWebSocketFailureReasonUpstreamClosed
}

func codexWSDispatchAccounts(plan CodexFrozenDispatchPlan) []CodexFrozenDispatchAccount {
	return append(plan.Accounts(), plan.AccountUnavailableFallbacks()...)
}

func codexWSReplacementSlot(handle *CodexLeaseRequestHandle, account codex.AccountKey) (uint32, error) {
	if handle == nil || account == "" {
		return 0, ErrCodexLeaseWriterUnavailable
	}
	for slot, frozenAccount := range handle.slotAccounts {
		if frozenAccount != account {
			continue
		}
		candidate := uint32(slot + 1)
		used := false
		for _, attempt := range handle.record.Attempts {
			if attempt.Slot == candidate {
				used = true
				break
			}
		}
		if !used {
			return candidate, nil
		}
	}
	return 0, ErrCodexLeaseAuthorityMismatch
}

func (broker *codexTerminatingWSBroker) prepareAccount(ctx context.Context, account CodexFrozenDispatchAccount) (CodexFrozenDispatchAccount, error) {
	if len(account.Attempts()) != 0 {
		return account, nil
	}
	refreshed, err := broker.refreshAccountAttempt(ctx, account, 1)
	if err != nil {
		return account, err
	}
	account.attempts = []CandidateAttempt{refreshed}
	return account, nil
}

func (broker *codexTerminatingWSBroker) refreshAccountAttempt(ctx context.Context, account CodexFrozenDispatchAccount, ordinal int) (CandidateAttempt, error) {
	refresh, ok := account.RefreshAttempt()
	if !ok {
		return CandidateAttempt{}, errors.New("Codex WebSocket account has no refreshable credential")
	}
	if broker == nil || broker.config.Refresher == nil {
		return CandidateAttempt{}, codex.ErrRefreshUnavailable
	}
	ref, revision, err := broker.config.Refresher.RefreshReference(ctx, refresh.Candidate, refresh.Revision)
	if err != nil {
		return CandidateAttempt{}, err
	}
	refreshed, err := candidateAttemptWithRefreshedRevision(refresh, ref, revision)
	if err != nil {
		return CandidateAttempt{}, err
	}
	refreshed.Ordinal = ordinal
	return refreshed, nil
}

func writeCodexWSAccountUnavailableClose(downstream websocketRelayConn) error {
	if downstream == nil {
		return ErrCodexLeaseWriterUnavailable
	}
	if err := downstream.WriteControl(
		websocket.CloseMessage,
		websocket.FormatCloseMessage(websocket.CloseServiceRestart, "account unavailable"),
		time.Now().Add(codexWSControlWriteTimeout),
	); err != nil {
		return fmt.Errorf("Codex downstream WebSocket resynchronisation failed")
	}
	return nil
}

func startWSWorkload(ctx context.Context, at time.Time, pending *codexWSPendingFrame, accounts []CodexFrozenDispatchAccount, accountIndex int, resetCandidates []codex.AccountKey) *workloadAttempt {
	if workloadRecorder(ctx) == nil {
		return nil
	}
	var choice RouteChoice
	if accountIndex < len(accounts) {
		choice = accounts[accountIndex].Choice()
	}
	turn := workloadFromProtocol(pending.request, "", choice)
	// Even a full request can have a single bound route. Check the original
	// plan so a retry on its final candidate cannot revive failed accounts.
	turn.EligibleAccounts = workloadEligibleAccounts(accounts[accountIndex:], choice, pending.portable && len(accounts) > 1, resetCandidates)
	return startWorkload(ctx, at, turn)
}

func (broker *codexTerminatingWSBroker) serveDispatchedFrame(ctx context.Context, downstream websocketRelayConn, requestFrame *codexWSPendingFrame, lifecycle *codexWSLifecycle, accounts []CodexFrozenDispatchAccount, accountIndex *int, resetCandidates []codex.AccountKey, replanQuota bool, active *codexWSActiveUpstream, dial codexWSDialResult) (rotated bool, err error) {
	attempt := startWSWorkload(ctx, time.Now(), requestFrame, accounts, *accountIndex, resetCandidates)
	defer func() { attempt.finish(time.Now(), "failed") }()
	defer func() {
		if paid := codexWSOpenAIAPIFallbackFromContext(ctx); paid != nil && lifecycle.turnAdmitted {
			paid.nativeTurn = true
		}
		if rotated && err == nil {
			return
		}
		if err != nil && err != errCodexWSScheduledQuotaRetry {
			closeCodexWSActiveUpstream(active)
		}
		if cleanupErr := lifecycle.cleanupAfterBrokerExit(ctx); cleanupErr != nil {
			err = errors.Join(err, cleanupErr)
		}
	}()
	for retried := false; ; retried = true {
		if active.conn == nil {
			if dial.wrapped.HardUsageLimit {
				attempt.finish(time.Now(), "blocked")
			}
			return broker.finishHandshakeFailure(ctx, downstream, requestFrame, lifecycle, accounts, accountIndex, len(resetCandidates) != 0, replanQuota, active, dial)
		}
		ctx = withCodexWSUpstreamID(ctx, active.traceID)
		if dial.response != nil {
			turnState, _, stateErr := ParseCodexTurnStateHeader(dial.response.Header)
			if stateErr != nil {
				_ = lifecycle.Indeterminate(ctx, active.generation)
				return false, fmt.Errorf("Codex upstream WebSocket authority invalid")
			}
			if err := lifecycle.ObserveUpstreamUpgrade(ctx, active.generation, turnState); err != nil {
				return false, err
			}
		}
		beginCacheProfileWebSocket(ctx, requestFrame.encoded, codexTraceAccountHint(active.account))
		stream := newCodexWSStreamTrace(ctx, active.conn)
		writeStarted := time.Now()
		if trace := requestFrame.diagnostics.trace; trace != nil {
			trace.dispatch(writeStarted)
		}
		unfinished, writeErr := writeCodexWSRequest(ctx, active.conn, requestFrame.messageType, requestFrame.encoded)
		if writeErr != nil {
			reason := codexWebSocketFailureReasonWriteFailed
			var timeout net.Error
			if errors.As(writeErr, &timeout) && timeout.Timeout() {
				reason = codexWebSocketFailureReasonWriteTimeout
			}
			// Only an unfinished fragmented message on a fresh socket is safe to
			// repeat. Once FIN was attempted the peer may already be generating.
			safe := unfinished && !lifecycle.attemptAdmitted
			retry := safe && !retried && dial.connectionUse == "fresh" && requestFrame.portable && ctx.Err() == nil
			emitCodexTrace(ctx, CodexTraceEvent{Phase: "upstream_write", Outcome: "error", LatencyMS: time.Since(writeStarted).Milliseconds(), FrameType: codexTraceWebSocketFrameType(requestFrame.messageType), FrameBytes: len(requestFrame.encoded), Reason: string(reason), Retry: retry, AccountHint: codexTraceAccountHint(active.account)})
			if retry {
				choice := accounts[*accountIndex].Choice()
				candidate := active.attempt
				closeCodexWSActiveUpstream(active)
				// Retain the dispatched lease, but retire the failed socket's
				// generation before accepting any evidence from its replacement.
				broker.upstreamGeneration++
				lifecycle.upstreamGeneration = broker.upstreamGeneration
				if checkErr := broker.checkDispatch(ctx, choice); checkErr != nil {
					dial = codexWSDialResult{lifecycle: lifecycle, err: checkErr}
				} else {
					dial = broker.dialAttempt(ctx, choice, candidate, lifecycle, active)
				}
				continue
			}
			if safe {
				failure := &codexWebSocketBrokerError{failure: codexWebSocketFailure{Stage: codexWebSocketFailureStageUpstreamWrite, Reason: reason}, cause: writeErr}
				return false, errors.Join(failure, lifecycle.FinishRejected(lifecycle.upstreamGeneration))
			}
			indeterminateErr := codexWSMarkIndeterminate(ctx, lifecycle, active.generation)
			if ctx.Err() != nil {
				return false, errors.Join(ctx.Err(), indeterminateErr)
			}
			if indeterminateErr != nil {
				return false, indeterminateErr
			}
			return false, newCodexWebSocketBrokerError(codexWebSocketFailureStageUpstreamWrite, codexWebSocketFailureReasonUpstreamOutcomeIndeterminate)
		}
		emitCodexTrace(ctx, CodexTraceEvent{Phase: "upstream_write", Outcome: "success", LatencyMS: time.Since(writeStarted).Milliseconds(), FrameType: codexTraceWebSocketFrameType(requestFrame.messageType), FrameBytes: len(requestFrame.encoded), AccountHint: codexTraceAccountHint(active.account)})
		return broker.readUpstreamRequest(ctx, downstream, requestFrame, lifecycle, accounts, accountIndex, resetCandidates, replanQuota, active, stream, attempt)
	}
}

func codexWSMarkIndeterminate(ctx context.Context, lifecycle *codexWSLifecycle, upstreamGeneration uint64) error {
	if lifecycle == nil {
		return ErrCodexLeaseWriterUnavailable
	}
	err := lifecycle.Indeterminate(context.WithoutCancel(ctx), upstreamGeneration)
	if errors.Is(err, ErrCodexWSInvalidFrame) {
		return nil
	}
	return err
}

func codexWSAbandonPrepared(ctx context.Context, lifecycle CodexHTTPRequestLifecycle, cause error) error {
	if lifecycle == nil {
		return cause
	}
	_, err := lifecycle.AbandonBeforeDispatchContext(context.WithoutCancel(ctx))
	return errors.Join(cause, err)
}

func codexWSAbandonPreparedRequest(ctx context.Context, prepared *CodexPreparedHTTPRequest, cause error) error {
	if prepared.leaseHandle == nil {
		return cause
	}
	_, err := prepared.leaseHandle.AbandonBeforeDispatchContext(context.WithoutCancel(ctx))
	if err == nil {
		prepared.receipt.terminal(CodexTurnReceiptRejected)
	}
	return errors.Join(cause, err)
}

func (broker *codexTerminatingWSBroker) servePrewarm(ctx context.Context, downstream websocketRelayConn, pending *codexWSPendingFrame, active *codexWSActiveUpstream) error {
	planner, ok := broker.config.Plans.(codexWebSocketPrewarmPlanner)
	if !ok {
		return ErrCodexLeaseWriterUnavailable
	}
	dispatch, err := planner.planWebSocketPrewarm(ctx, CodexHTTPRequestPlanInput{
		Encoded:          pending.encoded,
		AcceptedRevision: broker.config.AcceptedRevision,
	})
	if err != nil {
		return err
	}
	accounts := codexWSDispatchAccounts(dispatch)
	if len(accounts) == 0 {
		return dispatch.TerminalError()
	}
	reservation, err := planner.beginWebSocketPrewarm(CodexHTTPRequestPlanInput{
		Encoded:          pending.encoded,
		AcceptedRevision: broker.config.AcceptedRevision,
	})
	if err != nil {
		return err
	}
	active.prewarm = reservation
	for accountIndex, account := range accounts {
		account, refreshErr := broker.prepareAccount(ctx, account)
		if refreshErr != nil {
			if accountIndex+1 < len(accounts) {
				continue
			}
			broker.cancelActivePrewarm(active)
			return refreshErr
		}
		dial := broker.connectPrewarm(ctx, account, active)
		var limit *codexReserveLimitError
		if errors.As(dial.err, &limit) {
			if accountIndex+1 < len(accounts) {
				continue
			}
			broker.cancelActivePrewarm(active)
			return dial.err
		}
		if active.conn == nil {
			if dial.wrapped.HardUsageLimit {
				broker.observeHardLimit(account, dial.response)
			}
			if codexWSCyberAccessUnavailable(dial.wrapped) {
				broker.markCyberIneligible(account.Choice().AccountKey, pending.request)
			}
			canRotate := accountIndex+1 < len(accounts) && (dial.wrapped.HardUsageLimit || dial.wrapped.AuthFailure || codexWSCyberAccessUnavailable(dial.wrapped))
			if canRotate {
				continue
			}
			broker.cancelActivePrewarm(active)
			frame, status := broker.downstreamHandshakeError(dial)
			markCodexWSDialTerminal(ctx, dial, codexTraceAccountHint(account.Choice().AccountKey), status)
			if err := writeCodexWSMessage(ctx, downstream, websocket.TextMessage, frame); err != nil {
				return fmt.Errorf("Codex downstream WebSocket write failed")
			}
			reportCodexWSHandshakeFailure(ctx, dial.response, dial.wrapped, dial.err)
			_ = downstream.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseInternalServerErr, http.StatusText(status)))
			return nil
		}
		prewarmTraceCtx := withCodexWSUpstreamID(ctx, dial.connectionID)
		handshakeStatus := 0
		if dial.response != nil && dial.connectionUse == "fresh" {
			handshakeStatus = dial.response.StatusCode
		}
		emitCodexTrace(prewarmTraceCtx, CodexTraceEvent{
			Phase: "upstream_dial", Outcome: "success", AccountHint: codexTraceAccountHint(active.account),
			UpstreamConnectionUse: dial.connectionUse, UpstreamStatus: handshakeStatus,
		})
		if trace := pending.diagnostics.trace; trace != nil {
			trace.dispatch(time.Now())
		}
		if _, err := writeCodexWSRequest(ctx, active.conn, pending.messageType, pending.encoded); err != nil {
			broker.cancelActivePrewarm(active)
			closeCodexWSActiveUpstream(active)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("Codex upstream WebSocket write failed")
		}
		prewarmCtx, cancelPrewarm := context.WithTimeout(prewarmTraceCtx, broker.config.PrewarmTimeout)
		rotate, err := broker.readPrewarmResponse(prewarmCtx, ctx, downstream, planner, account, accountIndex+1 < len(accounts), active, pending)
		cancelPrewarm()
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			noteCodexObservation(ctx, codexObservationFields{Decision: "broker_failed", Reason: "timeout"})
			fmt.Fprintln(os.Stderr, "cq: Codex route trace transport=websocket event=broker_failed stage=upstream_read reason=timeout request_kind=prewarm handled=true")
			frame, _ := canonicalCodexWSHandshakeError(&http.Response{StatusCode: http.StatusGatewayTimeout}, CodexWrappedError{}, nil)
			markCodexWSProviderTerminal(ctx, string(CodexSSEError), "timeout", "upstream_timeout", codexTraceAccountHint(account.Choice().AccountKey), http.StatusGatewayTimeout)
			if writeErr := writeCodexWSMessage(ctx, downstream, websocket.TextMessage, frame); writeErr != nil {
				return fmt.Errorf("Codex downstream WebSocket write failed")
			}
			return nil
		}
		if err != nil {
			return err
		}
		if !rotate {
			return nil
		}
	}
	return ErrCodexLeaseWriterUnavailable
}

func (broker *codexTerminatingWSBroker) checkDispatch(ctx context.Context, choice RouteChoice) error {
	if err := broker.extraCreditsDispatchError(ctx, choice); err != nil {
		return err
	}
	if checker, ok := broker.config.Upstream.(interface{ reserveDispatchError(codex.AccountKey) error }); ok {
		return checker.reserveDispatchError(choice.AccountKey)
	}
	return nil
}

func (broker *codexTerminatingWSBroker) connectPrewarm(ctx context.Context, account CodexFrozenDispatchAccount, active *codexWSActiveUpstream) codexWSDialResult {
	choice := account.Choice()
	dispatchErr := broker.checkDispatch(ctx, choice)
	if dispatchErr == nil && codexWSActiveUpstreamMatchesFirstAttempt(active, account) {
		return codexWSDialResult{connectionID: active.traceID, connectionUse: "reused", response: &http.Response{StatusCode: http.StatusSwitchingProtocols, Header: make(http.Header)}}
	}
	if active.conn != nil {
		reservation := active.prewarm
		closeCodexWSActiveUpstream(active)
		active.prewarm = reservation
	}
	if dispatchErr != nil {
		return codexWSDialResult{err: dispatchErr}
	}
	var last codexWSDialResult
	attempts := account.Attempts()
	refreshConsidered := false
	for attemptIndex := 0; attemptIndex < len(attempts); attemptIndex++ {
		attempt := attempts[attemptIndex]
		broker.upstreamGeneration++
		generation := broker.upstreamGeneration
		upstreamID := codexWSNewUpstreamID(ctx)
		dialCtx := withCodexWSUpstreamID(ctx, upstreamID)
		conn, response, body, actual, dialErr := broker.config.Upstream.Dial(dialCtx, choice, attempt, broker.config.UpstreamURL, broker.config.Headers, nil)
		if _, capturesHandshake := broker.config.Upstream.(codexExplicitWSUpstreamDialer); !capturesHandshake {
			emitCodexWSHandshakePayload(dialCtx, response, body, choice, actual, dialErr)
		}
		if dialErr == nil && conn != nil {
			active.conn = conn
			active.traceID = upstreamID
			if broker.config.stallProbe {
				active.probe = newCodexWSPeerProbe(upstreamID, conn)
			}
			active.account = choice.AccountKey
			active.attempt = actual
			active.generation = generation
			active.usesCallerCredential = broker.usesCallerCredential(response)
			return codexWSDialResult{connectionID: upstreamID, connectionUse: "fresh", response: response}
		}
		wrapped, providerBody, parseErr := codexWSDialError(response, body)
		last = codexWSDialResult{connectionID: upstreamID, connectionUse: "fresh", wrapped: wrapped, response: response, body: providerBody, err: codexWSDialResultError(response, dialErr, parseErr)}
		emitCodexTrace(ctx, CodexTraceEvent{Phase: "upstream_dial", Outcome: "error", UpstreamConnectionID: upstreamID, UpstreamConnectionUse: "fresh", Reason: codexTraceErrorReason(last.err), AccountHint: codexTraceAccountHint(choice.AccountKey), Attempt: actual.Ordinal})
		if wrapped.AuthFailure && attemptIndex+1 == len(attempts) && !refreshConsidered {
			refreshConsidered = true
			refreshed, refreshErr := broker.refreshAccountAttempt(ctx, account, len(attempts)+1)
			if refreshErr == nil {
				attempts = append(attempts, refreshed)
			} else {
				last.err = errors.Join(last.err, refreshErr)
			}
		}
		if !wrapped.AuthFailure {
			break
		}
	}
	return last
}

func (broker *codexTerminatingWSBroker) readPrewarmResponse(ctx, activeCtx context.Context, downstream websocketRelayConn, planner codexWebSocketPrewarmPlanner, account CodexFrozenDispatchAccount, canRotate bool, active *codexWSActiveUpstream, pending *codexWSPendingFrame) (bool, error) {
	relayed := false
	responseAnchor := ""
	turnState := ""
	trace := pending.diagnostics.trace
	var measurement codexResponseMeasurement
	for {
		read := readCodexWSActiveMessage(ctx, active)
		messageType, frame, err := read.messageType, read.payload, read.err
		if err != nil {
			closeCode, closeReason := codexTraceWebSocketClose(err)
			emitCodexTrace(ctx, CodexTraceEvent{
				Phase: "upstream_read", Outcome: "error", Reason: codexTraceErrorReason(err), AccountHint: codexTraceAccountHint(active.account),
				CloseCode: closeCode, CloseReason: closeReason,
			})
			broker.cancelActivePrewarm(active)
			closeCodexWSActiveUpstream(active)
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			return false, fmt.Errorf("Codex upstream WebSocket prewarm failed")
		}
		if messageType != websocket.TextMessage {
			broker.cancelActivePrewarm(active)
			closeCodexWSActiveUpstream(active)
			return false, newCodexWSInvalidFrameErrorWithDetail(codexWSInvalidFrameUpstreamPrewarm, messageType, frame, codexWSInvalidFrameNonText, nil)
		}
		emitCodexRawTracePayload(ctx, PayloadEvent{
			Provider: "codex", RouteKind: "codex_websocket_frame", Direction: "upstream_response",
			FrameType: codexTraceWebSocketFrameType(messageType), AccountHint: codexTraceAccountHint(active.account), Complete: true,
		}, frame)
		observation := classifyCodexSSEData(frame)
		if observation.Kind == CodexSSEError && observation.Error.HardUsageLimit {
			broker.observeHardLimit(account, nil)
		}
		if observation.Kind == CodexSSEError && codexWSCyberAccessUnavailable(observation.Error) {
			broker.markCyberIneligible(account.Choice().AccountKey, pending.request)
		}
		if observation.Kind == CodexSSEError && !relayed && canRotate && (observation.Error.HardUsageLimit || observation.Error.AuthFailure || codexWSCyberAccessUnavailable(observation.Error)) {
			reservation := active.prewarm
			closeCodexWSActiveUpstream(active)
			active.prewarm = reservation
			return true, nil
		}
		if observation.Kind == CodexSSEMalformed || observation.Kind == CodexSSEUnknown {
			broker.cancelActivePrewarm(active)
			closeCodexWSActiveUpstream(active)
			detail := codexWSInvalidFrameMalformedEvent
			if observation.Kind == CodexSSEUnknown {
				detail = codexWSInvalidFrameUnknownEvent
			}
			return false, newCodexWSInvalidFrameErrorWithDetail(codexWSInvalidFrameUpstreamPrewarm, messageType, frame, detail, observation.ParseError)
		}
		if observation.Kind != CodexSSEError && active.prewarm.State == CodexPrewarmCreating {
			reservation, bindErr := planner.bindWebSocketPrewarm(active.prewarm, active.account, broker.config.DownstreamGeneration, active.generation)
			if bindErr != nil {
				broker.cancelActivePrewarm(active)
				closeCodexWSActiveUpstream(active)
				return false, bindErr
			}
			active.prewarm = reservation
		}
		if observation.ResponseID != "" {
			responseAnchor = observation.ResponseID
		}
		if observation.TurnState != "" {
			turnState = observation.TurnState
		}
		if observation.Kind == CodexSSEError && observation.Error.AuthFailure && !active.usesCallerCredential {
			frame = []byte(codexRoutedAuthErrorEvent)
		}
		if err := writeCodexWSMessage(ctx, downstream, messageType, frame); err != nil {
			return false, fmt.Errorf("Codex downstream WebSocket write failed")
		}
		if trace != nil {
			trace.observe(observation, read.readAt)
			pending.diagnostics.recordResponseMetrics(measurement.observe(observation, read.readAt))
		}
		relayed = true
		if observation.Kind == CodexSSECompleted {
			reservation, readyErr := planner.readyWebSocketPrewarm(active.prewarm, responseAnchor, turnState)
			if readyErr != nil {
				broker.cancelActivePrewarm(active)
				closeCodexWSActiveUpstream(active)
				return false, readyErr
			}
			active.prewarm = reservation
			startCodexWSUpstreamReader(activeCtx, active)
			broker.startIdleUpstreamKeepalive(activeCtx, active)
			return false, nil
		}
		if observation.Kind == CodexSSEError {
			reason, errorClass := codexWSProviderFailureClassification(observation.Error.HardUsageLimit, observation.Error.AuthFailure)
			markCodexWSProviderTerminal(activeCtx, string(observation.Kind), reason, errorClass, codexTraceAccountHint(active.account), 0)
			broker.cancelActivePrewarm(active)
			closeCodexWSActiveUpstream(active)
			return false, nil
		}
	}
}

func (broker *codexTerminatingWSBroker) cancelActivePrewarm(active *codexWSActiveUpstream) {
	if broker == nil || active == nil || active.prewarm.Lane == (LaneKey{}) || active.prewarm.Correlation == "" || active.prewarm.State == CodexPrewarmAdopted || active.prewarm.State == CodexPrewarmCancelled {
		return
	}
	planner, ok := broker.config.Plans.(codexWebSocketPrewarmPlanner)
	if ok {
		_ = planner.cancelWebSocketPrewarm(active.prewarm)
	}
	active.prewarm = CodexPrewarmReservation{}
}

func (broker *codexTerminatingWSBroker) connect(ctx context.Context, handle *CodexLeaseRequestHandle, receipt *codexTurnReceiptHandle, account CodexFrozenDispatchAccount, active *codexWSActiveUpstream, anchored bool) codexWSDialResult {
	choice := account.Choice()
	if err := broker.checkDispatch(ctx, choice); err != nil {
		return codexWSDialResult{err: err}
	}
	if codexWSActiveUpstreamMatchesFirstAttempt(active, account) || (anchored && codexWSActiveUpstreamMatchesAnchoredCandidate(active, account)) {
		finishTrace := beginCodexTraceLeaseTransition(ctx, "mark_dispatched", handle)
		marked, err := handle.MarkDispatchedContext(ctx)
		finishTrace(marked, err)
		if err != nil {
			return codexWSDialResult{err: err}
		}
		receipt.attempt(choice.AccountKey)
		lifecycle, err := newCodexWSLifecycle(marked, broker.config.DownstreamGeneration, active.generation, receipt)
		return codexWSDialResult{connectionID: active.traceID, connectionUse: "reused", lifecycle: lifecycle, response: &http.Response{StatusCode: http.StatusSwitchingProtocols, Header: make(http.Header)}, err: err}
	}
	if active.conn != nil {
		closeCodexWSActiveUpstream(active)
	}
	var last codexWSDialResult
	current := handle
	attempts := account.Attempts()
	refreshConsidered := false
	for attemptIndex := 0; attemptIndex < len(attempts); attemptIndex++ {
		attempt := attempts[attemptIndex]
		finishTrace := beginCodexTraceLeaseTransition(ctx, "mark_dispatched", current)
		marked, err := current.MarkDispatchedContext(ctx)
		finishTrace(marked, err)
		if err != nil {
			return codexWSDialResult{preparedHandle: current, err: err}
		}
		broker.upstreamGeneration++
		generation := broker.upstreamGeneration
		lifecycle, lifecycleErr := newCodexWSLifecycle(marked, broker.config.DownstreamGeneration, generation, receipt)
		if lifecycleErr != nil {
			return codexWSDialResult{err: lifecycleErr}
		}
		last = broker.dialAttempt(ctx, choice, attempt, lifecycle, active)
		if active.conn != nil {
			return last
		}
		wrapped := last.wrapped
		if wrapped.AuthFailure && attemptIndex+1 == len(attempts) && !refreshConsidered {
			refreshConsidered = true
			refreshed, refreshErr := broker.refreshAccountAttempt(ctx, account, len(attempts)+1)
			if refreshErr == nil {
				attempts = append(attempts, refreshed)
			} else {
				last.err = errors.Join(last.err, refreshErr)
			}
		}
		if !wrapped.AuthFailure || attemptIndex+1 == len(attempts) {
			break
		}
		nextSlot, replacementErr := lifecycle.replacementSlot(choice.AccountKey)
		if replacementErr != nil {
			last.err = errors.Join(last.err, replacementErr)
			break
		}
		if replacementErr = lifecycle.RejectAndPrepare(ctx, generation, nextSlot); replacementErr != nil {
			last.err = errors.Join(last.err, replacementErr)
			break
		}
		current = lifecycle.handle
	}
	return last
}

func (broker *codexTerminatingWSBroker) dialAttempt(ctx context.Context, choice RouteChoice, attempt CandidateAttempt, lifecycle *codexWSLifecycle, active *codexWSActiveUpstream) codexWSDialResult {
	upstreamID := codexWSNewUpstreamID(ctx)
	// Only the upgrade runs here. Retry a transient connection failure once
	// before sending response.create, under the same account and lease.
	dial := func() (websocketRelayConn, *http.Response, []byte, CandidateAttempt, error) {
		dialCtx := withCodexWSUpstreamID(ctx, upstreamID)
		conn, response, body, actual, err := broker.config.Upstream.Dial(dialCtx, choice, attempt, broker.config.UpstreamURL, broker.config.Headers, func(actual CandidateAttempt) {
			lifecycle.receipt.attempt(actual.AccountKey)
		})
		if _, capturesHandshake := broker.config.Upstream.(codexExplicitWSUpstreamDialer); !capturesHandshake {
			emitCodexWSHandshakePayload(dialCtx, response, body, choice, actual, err)
		}
		return conn, response, body, actual, err
	}
	conn, response, body, actual, dialErr := dial()
	if reason := codexWSHandshakeRetryReason(dialErr); reason != "" && conn == nil && response == nil && ctx.Err() == nil {
		emitCodexTrace(ctx, CodexTraceEvent{Phase: "upstream_dial", Outcome: "retry", UpstreamConnectionID: upstreamID, AccountHint: codexTraceAccountHint(choice.AccountKey), Retry: true, Reason: string(reason)})
		if err := broker.checkDispatch(ctx, choice); err != nil {
			return codexWSDialResult{lifecycle: lifecycle, err: err}
		}
		upstreamID = codexWSNewUpstreamID(ctx)
		conn, response, body, actual, dialErr = dial()
	}
	if dialErr == nil && conn != nil {
		*active = codexWSActiveUpstream{
			conn: conn, traceID: upstreamID, account: choice.AccountKey, attempt: actual, generation: lifecycle.upstreamGeneration,
			usesCallerCredential: broker.usesCallerCredential(response),
		}
		if broker.config.stallProbe {
			active.probe = newCodexWSPeerProbe(upstreamID, conn)
		}
		return codexWSDialResult{connectionID: upstreamID, connectionUse: "fresh", lifecycle: lifecycle, response: response}
	}
	wrapped, providerBody, parseErr := codexWSDialError(response, body)
	return codexWSDialResult{connectionID: upstreamID, connectionUse: "fresh", lifecycle: lifecycle, wrapped: wrapped, response: response, body: providerBody, err: codexWSDialResultError(response, dialErr, parseErr)}
}

func (broker *codexTerminatingWSBroker) overloadRecoveryCheck(ctx context.Context, pending *codexWSPendingFrame, record CodexJournalRecordV2, choice RouteChoice, candidates []codex.AccountKey) func() bool {
	caller, authenticated := runtimeCallerAuthority(ctx)
	_, identified := runtimeCallerIdentity(ctx)
	planner, planned := broker.config.Plans.(*CodexHTTPRequestPlanFactory)
	if !authenticated || !identified || caller.Domain != NormalCallerCodex || !planned || planner.PinnedAccountKey != "" || broker.config.Capacity == nil ||
		!pending.request.Metadata.Strong || pending.request.Metadata.Metadata.RequestKind != CodexRequestTurn ||
		record.PreviousTurnStateHash != "" || (record.EverAdmitted && codexLeaseCurrentAttemptAccountDiffersFromBinding(record)) {
		return nil
	}
	return func() bool {
		for _, account := range candidates {
			if account != choice.AccountKey && broker.config.Capacity.hasOverloadRecoveryQuota(account, choice) {
				return true
			}
		}
		return false
	}
}

func (broker *codexTerminatingWSBroker) readUpstreamRequest(ctx context.Context, downstream websocketRelayConn, pending *codexWSPendingFrame, lifecycle *codexWSLifecycle, accounts []CodexFrozenDispatchAccount, accountIndex *int, resetCandidates []codex.AccountKey, replanQuota bool, active *codexWSActiveUpstream, stream *codexWSStreamTrace, attempt *workloadAttempt) (bool, error) {
	resetAvailable := len(resetCandidates) != 0
	trace := pending.diagnostics.trace
	reader, _ := ctx.Value(codexWSDownstreamReaderKey{}).(*codexWSDownstreamReader)
	var activeResponseID string
	var interruptedResponseID string
	var interruptSent bool
	if reader != nil {
		startCodexWSUpstreamReader(ctx, active)
	}
	var measurement codexResponseMeasurement
	if stream != nil && broker.config.traceStallAfter < broker.config.ResponseIdleTimeout {
		stopWatch := stream.watch(ctx, active.probe, broker.config.traceStallAfter)
		defer stopWatch()
	}
	for {
		// A silent, open provider socket must not retain the lane forever. Bound
		// each read, not the whole response, so progressing streams can continue.
		readStarted := time.Now()
		stream.setStage("read", readStarted)
		readCtx, cancelRead := context.WithTimeout(ctx, broker.config.ResponseIdleTimeout)
		read := readCodexWSInterruptibleMessage(readCtx, active, reader, activeResponseID, &interruptSent)
		stream.setStage("", time.Time{})
		messageType, frame, err := read.messageType, read.payload, read.err
		cancelRead()
		if err != nil {
			failure := classifyCodexWebSocketFailure(err)
			closeCode, closeReason := codexTraceWebSocketClose(err)
			emitCodexTrace(ctx, CodexTraceEvent{
				Phase:       "upstream_read",
				Outcome:     "error",
				Reason:      codexTraceErrorReason(err),
				ErrorClass:  string(failure.ErrorType),
				AccountHint: codexTraceAccountHint(active.account),
				CloseCode:   closeCode,
				CloseReason: closeReason,
				Stream:      stream.snapshot(readStarted),
			})
			if codexWSMessageTooBig(err) {
				rejectedErr := lifecycle.FinishRejected(active.generation)
				closeCodexWSActiveUpstream(active)
				return false, errors.Join(&codexWebSocketBrokerError{failure: codexWebSocketFailure{Stage: codexWebSocketFailureStageUpstreamRead, Reason: codexWebSocketFailureReasonMessageTooBig}, cause: err}, rejectedErr)
			}
			indeterminateErr := codexWSMarkIndeterminate(ctx, lifecycle, active.generation)
			if ctx.Err() != nil {
				return false, errors.Join(ctx.Err(), indeterminateErr)
			}
			if indeterminateErr != nil {
				return false, indeterminateErr
			}
			return false, errors.Join(&codexWebSocketBrokerError{failure: codexWebSocketFailure{Stage: codexWebSocketFailureStageUpstreamRead, Reason: codexWebSocketFailureReasonUpstreamOutcomeIndeterminate}, cause: err}, indeterminateErr)
		}
		stream.received(read)
		if messageType != websocket.TextMessage {
			_ = lifecycle.Indeterminate(ctx, active.generation)
			return false, newCodexWSInvalidFrameErrorWithDetail(codexWSInvalidFrameUpstreamResponse, messageType, frame, codexWSInvalidFrameNonText, nil)
		}
		emitCodexRawTracePayload(ctx, PayloadEvent{
			Provider: "codex", RouteKind: "codex_websocket_frame", Direction: "upstream_response",
			FrameType: codexTraceWebSocketFrameType(messageType), AccountHint: codexTraceAccountHint(active.account), Complete: true,
		}, frame)
		event, id := codexWSInterruptProviderEvent(read)
		if id != "" && id == active.interruptResponseID && (event == codexWSInterruptAccepted || event == codexWSInterruptFailed) {
			active.interruptResponseID = ""
			if id != activeResponseID {
				continue
			}
			if event == codexWSInterruptAccepted {
				interruptedResponseID = id
			}
		} else if event != codexWSOutputItemInterrupted || id != activeResponseID || id != interruptedResponseID {
			event = ""
		}
		if event != "" {
			if err := writeCodexWSMessage(ctx, downstream, messageType, frame); err != nil {
				return false, fmt.Errorf("write Codex interrupt event: %w", err)
			}
			emitCodexTrace(ctx, CodexTraceEvent{Phase: "upstream_frame", Outcome: "accepted", EventName: event})
			continue
		}
		result, observeErr := lifecycle.observeFrame(ctx, active.generation, frame, interruptedResponseID)
		frameReadAt, responseID := stream.processed(read, result)
		if observeErr != nil {
			emitCodexTrace(ctx, CodexTraceEvent{Phase: "upstream_frame", Outcome: "invalid", FrameReadAt: frameReadAt, FrameType: codexTraceWebSocketFrameType(messageType), FrameBytes: len(frame), Reason: codexTraceErrorReason(observeErr), AccountHint: codexTraceAccountHint(active.account)})
			return false, observeErr
		}
		if result.Kind == CodexSSECreated && result.ResponseID != activeResponseID {
			activeResponseID = result.ResponseID
			interruptedResponseID = ""
		}
		if result.Kind == CodexSSECreated || result.Kind == CodexSSECompleted {
			attempt.confirmSpeed(read.readAt, result.observation.ServiceTier)
		}
		switch {
		case result.HardUsageLimit:
			attempt.finish(read.readAt, "blocked")
		case result.Kind == CodexSSECompleted:
			codexProcessRuntimeObservability.recordCompletion()
			attempt.finish(read.readAt, "served")
		case result.Kind == CodexSSEError:
			attempt.finish(read.readAt, "failed")
		}
		if trace != nil {
			trace.observe(result.observation, read.readAt)
		}
		if pending.request.Metadata.Strong && pending.request.Metadata.Metadata.RequestKind == CodexRequestTurn &&
			result.Error.Code == "server_is_overloaded" && (result.Terminal || result.DefinitePreAdmissionRejection || result.ResynchroniseOverload) && broker.config.Capacity != nil {
			broker.config.Capacity.observeRouteOverload(accounts[*accountIndex].Choice(), codexWSOverloadDeadline(frame, broker.config.Capacity.now()))
		}
		var upstreamError *CodexUpstreamErrorDetails
		if result.Error.Found {
			upstreamError = &CodexUpstreamErrorDetails{
				BodyKind: "json", BodyBytes: len(frame),
				ErrorType: projectCodexUpstreamErrorType(result.Error.ErrorType),
				ErrorCode: projectCodexUpstreamErrorCode(result.Error.Code),
			}
		}
		emitCodexTrace(ctx, CodexTraceEvent{
			Phase: "upstream_frame", Outcome: "accepted", FrameType: codexTraceWebSocketFrameType(messageType), FrameBytes: len(frame),
			EventName: string(result.Kind), FrameReadAt: frameReadAt, UpstreamResponseID: responseID, AccountHint: codexTraceAccountHint(active.account),
			UpstreamError: upstreamError, UpstreamStatus: result.Error.Status,
		})
		if result.ResynchroniseOverload {
			generation := active.generation
			closeCodexWSActiveUpstream(active)
			if err := lifecycle.RecordAccountUnavailable(ctx, generation, 0); err != nil {
				return false, err
			}
			emitCodexTrace(ctx, CodexTraceEvent{Phase: "failover", Outcome: "resynchronise", Reason: "server_is_overloaded", Retry: true})
			return false, writeCodexWSAccountUnavailableClose(downstream)
		}
		nextAccountIndex := *accountIndex + 1
		overloadRejected := false
		if result.DefinitePreAdmissionRejection && result.Error.Code == "server_is_overloaded" &&
			pending.portable && !result.observation.HasEncryptedState && !lifecycle.handle.record.NonMigratable &&
			lifecycle.canResynchroniseOverload != nil {
			// A definite rejection leaves the full create safe to send on a new
			// upstream. Walk the frozen slots once, requiring included quota.
			source := accounts[*accountIndex].Choice()
			for nextAccountIndex < len(accounts) {
				choice := accounts[nextAccountIndex].Choice()
				if codexRoutePolicyCompatibleWithFrozen(choice, source) &&
					broker.config.Capacity.hasOverloadRecoveryQuota(choice.AccountKey, choice) {
					overloadRejected = true
					break
				}
				nextAccountIndex++
			}
		}
		// Output items and tool events can have effects even without a text delta.
		switch result.observation.Type {
		case "response.created", "response.in_progress", "response.metadata", "codex.response.metadata", "codex.rate_limits", "keepalive", "responsesapi.websocket_timing":
			if result.observation.HasEncryptedState {
				lifecycle.canResynchroniseOverload = nil
			}
		default:
			lifecycle.canResynchroniseOverload = nil
		}
		cyberRejected := result.DefinitePreAdmissionRejection && codexWSCyberAccessUnavailable(result.Error)
		accountUnavailable := result.HardUsageLimit || result.AuthFailure || cyberRejected || overloadRejected
		if accountUnavailable {
			if cyberRejected {
				broker.markCyberIneligible(active.account, pending.request)
			}
			reason := "auth_rejected"
			if result.HardUsageLimit {
				reason = "capacity_exhausted"
			} else if cyberRejected {
				reason = "cyber_access_unavailable"
			} else if overloadRejected {
				reason = "server_is_overloaded"
			}
			terminalAccountHint := codexTraceAccountHint(active.account)
			emitCodexTrace(ctx, CodexTraceEvent{Phase: "account_unavailable", Outcome: "observed", AccountHint: terminalAccountHint, Reason: reason, Retry: true})
			if result.HardUsageLimit {
				broker.observeHardLimit(accounts[*accountIndex], nil)
				if result.DefinitePreAdmissionRejection && CapacityBucketForModel(accounts[*accountIndex].Choice().EffectiveModel) == CapacityBucketBase {
					codexWSScheduledQuotaRetry(ctx).record(active.account)
					if paid := codexWSOpenAIAPIFallbackFromContext(ctx); paid != nil {
						paid.rejected = append(paid.rejected, active.account)
					}
				}
			}
			if result.DefinitePreAdmissionRejection && result.AuthFailure {
				retryAccount, retryAvailable := broker.applicationAuthRetryAccount(ctx, accounts[*accountIndex], active.attempt)
				if retryAvailable {
					nextSlot, retryErr := lifecycle.replacementSlot(accounts[*accountIndex].Choice().AccountKey)
					if retryErr != nil {
						return false, retryErr
					}
					generation := active.generation
					closeCodexWSActiveUpstream(active)
					if retryErr = lifecycle.RejectAndPrepare(ctx, generation, nextSlot); retryErr != nil {
						return false, retryErr
					}
					dial := broker.connect(ctx, lifecycle.handle, lifecycle.receipt, retryAccount, active, false)
					if dial.lifecycle == nil {
						if dial.preparedHandle != nil {
							lifecycle.handle = dial.preparedHandle
						}
						cause := dial.err
						if cause == nil {
							cause = ErrCodexLeaseWriterUnavailable
						}
						abandoned, abandonErr := lifecycle.handle.AbandonBeforeDispatchContext(context.WithoutCancel(ctx))
						if abandoned != nil {
							lifecycle.handle = abandoned
							lifecycle.receipt.terminal(CodexTurnReceiptRejected)
						}
						return false, errors.Join(cause, abandonErr)
					}
					*lifecycle = *dial.lifecycle
					return broker.serveDispatchedFrame(ctx, downstream, pending, lifecycle, accounts, accountIndex, resetCandidates, replanQuota, active, dial)
				}
			}
			hasFallback := nextAccountIndex < len(accounts)
			replacementSlot := uint32(0)
			if !lifecycle.attemptAdmitted && result.DefinitePreAdmissionRejection && pending.portable && hasFallback {
				replacementSlot, observeErr = lifecycle.replacementSlot(accounts[nextAccountIndex].Choice().AccountKey)
				if observeErr != nil {
					return false, observeErr
				}
			}
			var unavailableErr error
			if result.HardUsageLimit {
				unavailableErr = lifecycle.RecordQuotaExhausted(ctx, active.generation, replacementSlot)
			} else {
				unavailableErr = lifecycle.RecordAccountUnavailable(ctx, active.generation, replacementSlot)
			}
			if unavailableErr != nil {
				return false, unavailableErr
			}
			if !pending.portable && result.HardUsageLimit && result.DefinitePreAdmissionRejection {
				retry := codexWSScheduledQuotaRetry(ctx)
				if retry.try(ctx) || (active.conn != nil && retry.hold(ctx)) {
					// The previous response is scoped to this upstream socket.
					return false, errCodexWSScheduledQuotaRetry
				}
			}
			if result.AuthFailure && !active.usesCallerCredential {
				frame = []byte(codexRoutedAuthErrorEvent)
			}
			closeCodexWSActiveUpstream(active)
			if lifecycle.attemptAdmitted {
				if result.AuthFailure && !resetAvailable {
					if err := lifecycle.CompleteAccountUnavailableCycle(ctx, lifecycle.upstreamGeneration); err != nil {
						return false, err
					}
				}
				markCodexWSProviderTerminal(ctx, string(result.Kind), reason, reason, terminalAccountHint, 0)
				if err := broker.writeResponseMessage(ctx, downstream, messageType, frame, result.Kind); err != nil {
					return false, fmt.Errorf("Codex downstream WebSocket write failed: %w", err)
				}
				return false, nil
			}
			if replacementSlot != 0 {
				*accountIndex = nextAccountIndex
				emitCodexTrace(ctx, CodexTraceEvent{Phase: "failover", Outcome: "account", AccountHint: codexTraceAccountHint(accounts[*accountIndex].Choice().AccountKey), Reason: reason, Retry: true, Failover: true})
				return true, nil
			}
			// A prior admitted turn may freeze only its bound account. After a
			// definite rejection, rebuild this full create through normal routing.
			if result.HardUsageLimit && result.DefinitePreAdmissionRejection && lifecycle.turnAdmitted && pending.portable && replanQuota {
				return false, errCodexWSQuotaReplan
			}
			if pending.portable && result.HardUsageLimit && result.DefinitePreAdmissionRejection && codexWSScheduledQuotaRetry(ctx).try(ctx) {
				return false, errCodexWSScheduledQuotaRetry
			}
			if hasFallback || (!pending.portable && resetAvailable) {
				markCodexWSProviderTerminal(ctx, string(result.Kind), reason, reason, terminalAccountHint, 0)
				return false, writeCodexWSAccountUnavailableClose(downstream)
			}
			if result.AuthFailure && lifecycle.turnAdmitted && !resetAvailable {
				if err := lifecycle.CompleteAccountUnavailableCycle(ctx, lifecycle.upstreamGeneration); err != nil {
					return false, err
				}
			}
			if result.HardUsageLimit && result.DefinitePreAdmissionRejection {
				fallback, _ := ctx.Value(codexWSSubscriptionFallbackKey{}).(*codexWSSubscriptionFallback)
				if fallback != nil && fallback.eligible(ctx, pending) {
					return false, errSharedBudgetFallback
				}
				if pending.portable && codexWSScheduledQuotaRetry(ctx).hold(ctx) {
					return false, errCodexWSScheduledQuotaRetry
				}
				if paid := codexWSOpenAIAPIFallbackFromContext(ctx); paid != nil && !lifecycle.turnAdmitted &&
					codexAPIFallbackQuotaExhausted(paid.capacity, paid.accounts, paid.rejected) {
					if handled, err := paid.tryFrame(ctx, pending); handled {
						return false, err
					}
				}
			}
			markCodexWSProviderTerminal(ctx, string(result.Kind), reason, reason, terminalAccountHint, 0)
			if err := broker.writeResponseMessage(ctx, downstream, messageType, frame, result.Kind); err != nil {
				return false, fmt.Errorf("Codex downstream WebSocket write failed: %w", err)
			}
			return false, nil
		}
		if result.DefinitePreAdmissionRejection {
			if err := lifecycle.FinishRejected(active.generation); err != nil {
				return false, err
			}
			markCodexWSProviderTerminal(ctx, string(result.Kind), "provider_failed", "provider_error", codexTraceAccountHint(active.account), 0)
			if err := broker.writeResponseMessage(ctx, downstream, messageType, frame, result.Kind); err != nil {
				return false, fmt.Errorf("Codex downstream WebSocket write failed: %w", err)
			}
			closeCodexWSActiveUpstream(active)
			return false, nil
		}
		writeStarted := time.Now()
		stream.setStage("downstream_write", writeStarted)
		writeErr := broker.writeResponseMessage(ctx, downstream, messageType, frame, result.Kind)
		stream.setStage("", time.Time{})
		if writeErr != nil {
			emitCodexTrace(ctx, CodexTraceEvent{Phase: "downstream_write", Outcome: "error", LatencyMS: time.Since(writeStarted).Milliseconds(), Stream: stream.snapshot(time.Time{}), FrameType: codexTraceWebSocketFrameType(messageType), FrameBytes: len(frame), Reason: codexTraceErrorReason(writeErr)})
			return false, fmt.Errorf("Codex downstream WebSocket write failed: %w", writeErr)
		}
		emitCodexTrace(ctx, CodexTraceEvent{Phase: "downstream_write", Outcome: "success", LatencyMS: time.Since(writeStarted).Milliseconds(), FrameType: codexTraceWebSocketFrameType(messageType), FrameBytes: len(frame), EventName: string(result.Kind)})
		if trace != nil {
			pending.diagnostics.recordResponseMetrics(measurement.observe(result.observation, read.readAt))
		}
		if result.Terminal {
			if result.Kind == CodexSSEError {
				markCodexWSProviderTerminal(ctx, string(result.Kind), "provider_failed", "provider_error", codexTraceAccountHint(active.account), 0)
			}
			if err := lifecycle.Drain(); err != nil {
				return false, err
			}
			startCodexWSUpstreamReader(ctx, active)
			broker.startIdleUpstreamKeepalive(ctx, active)
			return false, nil
		}
	}
}

func (broker *codexTerminatingWSBroker) writeResponseMessage(ctx context.Context, downstream websocketRelayConn, messageType int, frame []byte, kind CodexSSEEventKind) error {
	// Some Codex clients ignore these top-level errors without a status.
	// A failed response delivers the same provider error to the client promptly.
	if kind == CodexSSEError && messageType == websocket.TextMessage {
		wrapped, err := ParseCodexWrappedError(frame)
		if err == nil && wrapped.Found && wrapped.Status == 0 && codexWSNeedsFailedResponse(wrapped) {
			var envelope map[string]json.RawMessage
			if err := json.Unmarshal(frame, &envelope); err != nil {
				return err
			}
			// Preserve explicit status authority, including invalid values.
			_, hasStatus := envelope["status"]
			_, hasStatusCode := envelope["status_code"]
			if !hasStatus && !hasStatusCode {
				providerError := envelope["error"]
				interactiveError := providerError
				if wrapped.Code == "server_is_overloaded" {
					interactiveError, err = codexWSInteractiveOverload(providerError, time.Now())
					if err != nil {
						return err
					}
				}
				response := map[string]json.RawMessage{"status": json.RawMessage(`"failed"`), "error": interactiveError}
				if id, ok := envelope["response_id"]; ok {
					response["id"] = id
				}
				envelope["response"], err = json.Marshal(response)
				if err != nil {
					return err
				}
				envelope["type"] = json.RawMessage(`"response.failed"`)
				if bytes.Equal(interactiveError, providerError) {
					delete(envelope, "error")
				}
				delete(envelope, "response_id")
				frame, err = json.Marshal(envelope)
				if err != nil {
					return err
				}
			}
		}
	}
	if messageType == websocket.TextMessage && (kind == CodexSSEIgnored || kind == CodexSSECompleted) {
		updated, err := plaintextCollaborationResponse(frame)
		if err != nil {
			return err
		}
		frame = updated
	}
	writeCtx, cancelWrite := context.WithTimeout(ctx, broker.config.ResponseIdleTimeout)
	defer cancelWrite()
	return writeCodexWSMessage(writeCtx, downstream, messageType, frame)
}

// Long overload deadlines are unsuitable for an interactive retry. Preserve the
// original error on the failed event while omitting its nested retry hint so
// Codex reports capacity immediately. CQ does not retry the upstream request.
func codexWSInteractiveOverload(providerError json.RawMessage, now time.Time) (json.RawMessage, error) {
	const maxInteractiveRetrySeconds = 30
	var detail, headers map[string]json.RawMessage
	if json.Unmarshal(providerError, &detail) != nil || json.Unmarshal(detail["headers"], &headers) != nil {
		return providerError, nil
	}
	for name, raw := range headers {
		if !strings.EqualFold(name, "Retry-After") {
			continue
		}
		if !codexWSRetryAfterDeadline(raw, now).After(now.Add(maxInteractiveRetrySeconds * time.Second)) {
			continue
		}
		for header := range headers {
			if strings.EqualFold(header, "Retry-After") {
				delete(headers, header)
			}
		}
		updated, err := json.Marshal(headers)
		if err != nil {
			return nil, err
		}
		detail["headers"] = updated
		return json.Marshal(detail)
	}
	return providerError, nil
}

func codexWSOverloadDeadline(frame []byte, now time.Time) time.Time {
	var envelope struct {
		Error struct {
			Headers map[string]json.RawMessage `json:"headers"`
		} `json:"error"`
	}
	var deadline time.Time
	if json.Unmarshal(frame, &envelope) == nil {
		for name, raw := range envelope.Error.Headers {
			if strings.EqualFold(name, "Retry-After") {
				if next := codexWSRetryAfterDeadline(raw, now); next.After(deadline) {
					deadline = next
				}
			}
		}
	}
	return deadline
}

func codexWSRetryAfterDeadline(raw json.RawMessage, now time.Time) time.Time {
	var value string
	if json.Unmarshal(raw, &value) != nil {
		value = string(raw)
	}
	value = strings.TrimSpace(value)
	if seconds, err := strconv.ParseUint(value, 10, 64); err == nil {
		return now.Add(time.Duration(min(seconds, 24*60*60)) * time.Second)
	}
	deadline, _ := http.ParseTime(value)
	return deadline
}

func codexWSNeedsFailedResponse(wrapped CodexWrappedError) bool {
	switch wrapped.Code {
	case "cyber_policy", "server_error", "server_is_overloaded":
		return true
	case "previous_response_not_found", "websocket_connection_limit_reached", "usage_limit_reached":
		// These codes have their own client or routing recovery contracts.
		return false
	default:
		return wrapped.ErrorType == "invalid_request_error"
	}
}

func (broker *codexTerminatingWSBroker) applicationAuthRetryAccount(ctx context.Context, account CodexFrozenDispatchAccount, current CandidateAttempt) (CodexFrozenDispatchAccount, bool) {
	attempts := account.Attempts()
	currentIndex := -1
	for index, attempt := range attempts {
		if attempt == current {
			currentIndex = index
			break
		}
	}
	if currentIndex < 0 {
		return CodexFrozenDispatchAccount{}, false
	}
	if currentIndex+1 < len(attempts) {
		account.attempts = append([]CandidateAttempt(nil), attempts[currentIndex+1:]...)
		return account, true
	}
	if _, ok := account.RefreshAttempt(); !ok {
		return CodexFrozenDispatchAccount{}, false
	}
	refreshed, err := broker.refreshAccountAttempt(ctx, account, len(attempts)+1)
	if err != nil {
		return CodexFrozenDispatchAccount{}, false
	}
	account.attempts = []CandidateAttempt{refreshed}
	account.refreshAttempt = nil
	return account, true
}

func (broker *codexTerminatingWSBroker) finishHandshakeFailure(ctx context.Context, downstream websocketRelayConn, pending *codexWSPendingFrame, lifecycle *codexWSLifecycle, accounts []CodexFrozenDispatchAccount, accountIndex *int, resetAvailable, replanQuota bool, active *codexWSActiveUpstream, dial codexWSDialResult) (bool, error) {
	if lifecycle == nil || accountIndex == nil {
		return false, ErrCodexLeaseWriterUnavailable
	}
	cyberRejected := codexWSCyberAccessUnavailable(dial.wrapped)
	// A reserve can take effect while an incomplete upload is being retried.
	var reserve *codexReserveLimitError
	rotateReserve := pending.portable && *accountIndex+1 < len(accounts) && errors.As(dial.err, &reserve)
	accountUnavailable := dial.wrapped.HardUsageLimit || dial.wrapped.AuthFailure || cyberRejected || rotateReserve
	if accountUnavailable {
		if cyberRejected {
			broker.markCyberIneligible(accounts[*accountIndex].Choice().AccountKey, pending.request)
		}
		if dial.wrapped.HardUsageLimit {
			broker.observeHardLimit(accounts[*accountIndex], dial.response)
			if !lifecycle.attemptAdmitted && CapacityBucketForModel(accounts[*accountIndex].Choice().EffectiveModel) == CapacityBucketBase {
				account := accounts[*accountIndex].Choice().AccountKey
				codexWSScheduledQuotaRetry(ctx).record(account)
				if paid := codexWSOpenAIAPIFallbackFromContext(ctx); paid != nil {
					paid.rejected = append(paid.rejected, account)
				}
			}
		}
		replacementSlot := uint32(0)
		if pending.portable && *accountIndex+1 < len(accounts) {
			var err error
			replacementSlot, err = lifecycle.replacementSlot(accounts[*accountIndex+1].Choice().AccountKey)
			if err != nil {
				return false, err
			}
		}
		var unavailableErr error
		if dial.wrapped.HardUsageLimit {
			unavailableErr = lifecycle.RecordQuotaExhausted(ctx, lifecycle.upstreamGeneration, replacementSlot)
		} else {
			unavailableErr = lifecycle.RecordAccountUnavailable(ctx, lifecycle.upstreamGeneration, replacementSlot)
		}
		if unavailableErr != nil {
			return false, unavailableErr
		}
		if replacementSlot != 0 {
			*accountIndex++
			return true, nil
		}
		if dial.wrapped.HardUsageLimit && !lifecycle.attemptAdmitted && lifecycle.turnAdmitted && pending.portable && replanQuota {
			return false, errCodexWSQuotaReplan
		}
		if dial.wrapped.HardUsageLimit && !lifecycle.attemptAdmitted {
			retry := codexWSScheduledQuotaRetry(ctx)
			if retry.try(ctx) || ((pending.portable || active.conn != nil) && retry.hold(ctx)) {
				return false, errCodexWSScheduledQuotaRetry
			}
			if paid := codexWSOpenAIAPIFallbackFromContext(ctx); paid != nil && !lifecycle.turnAdmitted &&
				codexAPIFallbackQuotaExhausted(paid.capacity, paid.accounts, paid.rejected) {
				if free, _ := ctx.Value(codexWSSubscriptionFallbackKey{}).(*codexWSSubscriptionFallback); free != nil && free.eligible(ctx, pending) {
					return false, errSharedBudgetFallback
				}
				if handled, err := paid.tryFrame(ctx, pending); handled {
					return false, err
				}
			}
		}
		if !pending.portable && resetAvailable {
			return false, writeCodexWSAccountUnavailableClose(downstream)
		}
	} else {
		// The model frame was never sent. Release the lease but preserve the
		// original dial failure for the broker when no provider replied.
		err := lifecycle.FinishRejected(lifecycle.upstreamGeneration)
		if err != nil || dial.response == nil {
			return false, errors.Join(dial.err, err)
		}
	}
	if dial.wrapped.AuthFailure && lifecycle.turnAdmitted && !resetAvailable {
		if err := lifecycle.CompleteAccountUnavailableCycle(ctx, lifecycle.upstreamGeneration); err != nil {
			return false, err
		}
	}
	frame, status := broker.downstreamHandshakeError(dial)
	markCodexWSDialTerminal(ctx, dial, codexTraceAccountHint(accounts[*accountIndex].Choice().AccountKey), status)
	if err := writeCodexWSMessage(ctx, downstream, websocket.TextMessage, frame); err != nil {
		return false, fmt.Errorf("Codex downstream WebSocket write failed")
	}
	reportCodexWSHandshakeFailure(ctx, dial.response, dial.wrapped, dial.err)
	_ = downstream.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseInternalServerErr, http.StatusText(status)))
	if active.conn != nil {
		closeCodexWSActiveUpstream(active)
	}
	return false, nil
}

func (broker *codexTerminatingWSBroker) observeHardLimit(account CodexFrozenDispatchAccount, response *http.Response) {
	if broker == nil || broker.config.Capacity == nil {
		return
	}
	choice := account.Choice()
	model := choice.EffectiveModel
	if model == "" {
		model = choice.RequestedModel
	}
	producer := newCodexRateLimitProducer(
		broker.config.Capacity,
		broker.config.Capacity.NewObservationStream(),
		choice.AccountKey,
		broker.config.Capacity.now,
		true,
	)
	if producer == nil {
		return
	}
	resetAt := time.Time{}
	if response != nil {
		resetAt = retryAfterReset(producer.now(), response.Header.Get("Retry-After"))
	}
	producer.ObserveHardLimit(CapacityBucketForModel(model), resetAt)
}

func readCodexWSMessage(ctx context.Context, conn websocketRelayConn) (int, []byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cancelDone := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(cancelDone)
		_ = conn.SetReadDeadline(time.Now())
	})
	messageType, payload, err := conn.ReadMessage()
	if !stop() {
		<-cancelDone
	}
	if ctx.Err() != nil {
		clearBytes(payload)
		return 0, nil, ctx.Err()
	}
	return messageType, payload, err
}

func writeCodexWSMessage(ctx context.Context, conn websocketRelayConn, messageType int, payload []byte) error {
	return withCodexWSWrite(ctx, conn, func() error { return conn.WriteMessage(messageType, payload) })
}

// Renew the budget per chunk, not per request. Large histories may need
// minutes to upload on a slow link. Gorilla emits FIN only on writer.Close.
func writeCodexWSRequest(ctx context.Context, conn websocketRelayConn, messageType int, payload []byte) (unfinished bool, err error) {
	ws, ok := conn.(interface {
		NextWriter(int) (io.WriteCloser, error)
	})
	if !ok {
		return false, writeCodexWSMessage(ctx, conn, messageType, payload)
	}
	const budget = 8 * time.Second
	unfinished = true
	err = withCodexWSWrite(ctx, conn, func() error {
		writer, err := ws.NextWriter(messageType)
		if err != nil {
			return err
		}
		for len(payload) > 0 {
			if err := conn.SetWriteDeadline(time.Now().Add(budget)); err != nil {
				return err
			}
			n := min(len(payload), 64<<10)
			if written, err := writer.Write(payload[:n]); err != nil {
				return err
			} else if written != n {
				return io.ErrShortWrite
			}
			payload = payload[n:]
		}
		if err := conn.SetWriteDeadline(time.Now().Add(budget)); err != nil {
			return err
		}
		unfinished = false
		if err := writer.Close(); err != nil {
			return err
		}
		return conn.SetWriteDeadline(time.Time{})
	})
	return unfinished, err
}

func withCodexWSWrite(ctx context.Context, conn websocketRelayConn, write func() error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	cancelDone := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(cancelDone)
		_ = conn.Close()
	})
	err := write()
	if !stop() {
		<-cancelDone
	}
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func codexWSDialError(response *http.Response, body []byte) (CodexWrappedError, []byte, error) {
	if response == nil {
		return CodexWrappedError{}, nil, nil
	}
	decoded, complete := decodeCodexErrorResponseBody(body, response.Header, response.Uncompressed)
	if !complete {
		if response.StatusCode == http.StatusUnauthorized {
			return CodexWrappedError{Found: true, Status: http.StatusUnauthorized, AuthFailure: true}, nil, nil
		}
		return CodexWrappedError{}, nil, nil
	}
	wrapped, err := parseCodexHTTPError(decoded, response.StatusCode)
	if err != nil {
		if response.StatusCode == http.StatusUnauthorized {
			return CodexWrappedError{Found: true, Status: http.StatusUnauthorized, AuthFailure: true}, nil, nil
		}
		return CodexWrappedError{}, nil, err
	}
	if response.StatusCode == http.StatusUnauthorized {
		wrapped.Found = true
		wrapped.Status = http.StatusUnauthorized
		wrapped.AuthFailure = true
	}
	if response.StatusCode == http.StatusForbidden && wrapped.ErrorType != "authentication_error" {
		wrapped.AuthFailure = false
	}
	if !wrapped.Found {
		return wrapped, nil, nil
	}
	return wrapped, append([]byte(nil), decoded...), nil
}

func codexWSCyberAccessUnavailable(wrapped CodexWrappedError) bool {
	return codexCyberAccessUnavailable(wrapped)
}

func (broker *codexTerminatingWSBroker) shouldResetCyberPlanFailure(err error, pending *codexWSPendingFrame, active *codexWSActiveUpstream) bool {
	if broker == nil || broker.config.CyberEligibility == nil || pending == nil || pending.portable ||
		!pending.request.CyberEnabled() || active == nil || active.account == "" {
		return false
	}
	var planErr *CodexHTTPRequestPlanError
	if !errors.As(err, &planErr) || planErr.Code != CodexHTTPRequestPlanDispatch ||
		(planErr.Reason != CodexRequestFailureSessionPolicyContinuity &&
			planErr.Reason != CodexRequestFailureLeaseAuthorityMismatch &&
			planErr.Reason != CodexRequestFailureContinuity &&
			planErr.Reason != CodexRequestFailureReason(CodexRoutePlanBoundUnresolved)) {
		return false
	}
	if broker.config.CyberEligibility.Status(active.account, pending.request.Model, pending.request.routingCyberProgram()) == CyberAccessIneligible {
		return true
	}
	members := broker.config.CyberEligibility.Members()
	return len(members) != 0 && !containsCodexHTTPRequestAccountKey(members, active.account)
}

func (broker *codexTerminatingWSBroker) markCyberIneligible(account codex.AccountKey, request CodexProtocolRequest) {
	if broker == nil || broker.config.CyberEligibility == nil || request.Model == "" || !request.CyberEnabled() {
		return
	}
	broker.config.CyberEligibility.MarkIneligible(account, request.Model, request.routingCyberProgram())
}

func codexWSPreparedPendingFrame(frozen *CodexFrozenRequest, original *codexWSPendingFrame) (*codexWSPendingFrame, error) {
	if frozen == nil {
		return original, nil
	}
	transformed, err := frozen.transformed()
	if err != nil {
		return nil, err
	}
	if !transformed {
		return original, nil
	}
	replay, err := frozen.Replay()
	if err != nil {
		return nil, err
	}
	defer replay.Release()
	body, err := replay.Body()
	if err != nil {
		return nil, err
	}
	encoded, readErr := readCodexWSRequestPayload(body)
	closeErr := body.Close()
	if errors.Is(readErr, websocket.ErrReadLimit) {
		readErr = newCodexWebSocketBrokerError(codexWebSocketFailureStageFrameDecode, codexWebSocketFailureReasonMessageTooBig)
	}
	if readErr != nil || closeErr != nil {
		return nil, errors.Join(readErr, closeErr)
	}
	return newCodexWSPendingFrameOwned(websocket.TextMessage, encoded)
}

func codexWSMessageTooBig(err error) bool {
	var closeErr *websocket.CloseError
	return errors.As(err, &closeErr) && closeErr.Code == websocket.CloseMessageTooBig
}

func reportCodexWSHandshakeFailure(ctx context.Context, response *http.Response, wrapped CodexWrappedError, dialErr error) {
	status := 0
	reason := string(codexWebSocketFailureReasonUpstreamOutcomeIndeterminate)
	if response != nil {
		status = response.StatusCode
	}
	if status >= 400 && status <= 599 {
		reason = "upstream_rejected"
	}
	var transport *codexWSDialTransportError
	if errors.As(dialErr, &transport) {
		reason = string(transport.reason)
	}
	noteCodexObservation(ctx, codexObservationFields{Decision: "broker_failed", Reason: reason})
	fmt.Fprintf(
		os.Stderr,
		"cq: Codex route trace transport=websocket event=broker_failed stage=upstream_handshake reason=%s response_present=%t upstream_status=%d auth_failure=%t hard_limit=%t\n",
		reason,
		response != nil,
		status,
		wrapped.AuthFailure,
		wrapped.HardUsageLimit,
	)
}

func (broker *codexTerminatingWSBroker) usesCallerCredential(response *http.Response) bool {
	return response != nil && codexSameCallerCredential(&http.Request{Header: broker.config.Headers}, response.Request)
}

func (broker *codexTerminatingWSBroker) downstreamHandshakeError(dial codexWSDialResult) ([]byte, int) {
	if dial.wrapped.AuthFailure && !broker.usesCallerCredential(dial.response) {
		return []byte(codexRoutedAuthErrorEvent), http.StatusBadGateway
	}
	return canonicalCodexWSHandshakeError(dial.response, dial.wrapped, dial.body)
}

func canonicalCodexWSHandshakeError(response *http.Response, wrapped CodexWrappedError, providerBody []byte) ([]byte, int) {
	status := http.StatusBadGateway
	if response != nil && response.StatusCode >= 400 && response.StatusCode <= 599 {
		status = response.StatusCode
	}
	if frame, ok := codexWSProviderHandshakeError(providerBody, status); ok {
		return frame, status
	}
	errorType := "api_error"
	if wrapped.AuthFailure {
		errorType = "authentication_error"
	} else if wrapped.HardUsageLimit {
		errorType = "usage_limit_reached"
	}
	envelope := struct {
		Type   string `json:"type"`
		Status int    `json:"status"`
		Error  struct {
			Type string `json:"type"`
		} `json:"error"`
	}{Type: "error", Status: status}
	envelope.Error.Type = errorType
	encoded, err := json.Marshal(envelope)
	if err != nil {
		return []byte(`{"type":"error","status":502,"error":{"type":"api_error"}}`), http.StatusBadGateway
	}
	return encoded, status
}

func codexWSProviderHandshakeError(providerBody []byte, status int) ([]byte, bool) {
	if len(providerBody) == 0 || len(providerBody) > codexAttemptResponseLimit {
		return nil, false
	}
	if event, err := ParseCodexWrappedError(providerBody); err == nil && event.Found && event.Status == status {
		return append([]byte(nil), providerBody...), true
	}
	parsed, err := parseCodexHTTPError(providerBody, status)
	if err != nil || !parsed.Found || parsed.Status != status {
		return nil, false
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(providerBody, &envelope); err != nil || len(envelope["error"]) == 0 {
		return nil, false
	}
	if len(envelope["type"]) == 0 {
		envelope["type"] = json.RawMessage(`"error"`)
	}
	if len(envelope["status"]) == 0 && len(envelope["status_code"]) == 0 {
		envelope["status"] = json.RawMessage(strconv.Itoa(status))
	}
	encoded, err := json.Marshal(envelope)
	if err != nil {
		return nil, false
	}
	return encoded, true
}
