package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
)

// CodexNativeHTTPRequestPlanner prepares one frozen native request and commits
// its initial durable attempt before returning ownership to the HTTP session.
type CodexNativeHTTPRequestPlanner interface {
	Build(context.Context, CodexHTTPRequestPlanInput) (CodexPreparedHTTPRequest, error)
}

// CodexRetainedNativeHTTPRequestPlanner can prove one exact retained binding
// without selecting a prospective route or mutating durable authority.
type CodexRetainedNativeHTTPRequestPlanner interface {
	CodexNativeHTTPRequestPlanner
	ProbeRetained(context.Context, CodexHTTPRequestPlanInput) (*CodexRetainedHTTPRequestClaim, bool, error)
}

// CodexNativeHTTPRequestSession executes one prepared request without
// inspecting, transforming, or selecting from live request state again.
type CodexNativeHTTPRequestSession interface {
	Do(
		context.Context,
		*http.Request,
		CodexFrozenDispatchPlan,
		*CodexFrozenRequest,
		CodexHTTPRequestLifecycle,
	) (CodexHTTPRequestSessionResult, error)
}

// CodexNativeHTTPRoutingHandler may claim one native HTTP request. A false
// result promises that request bytes and durable/shadow authority are untouched.
// This lets a later retained-fence handler decline unseen off/observe traffic.
type CodexNativeHTTPRoutingHandler interface {
	TryServe(http.ResponseWriter, *http.Request, bool) (handled bool, model string)
}

// CodexNativeHTTPHandler is the authoritative native Responses HTTP vertical.
// A Server uses it only when startup readiness selected HTTP enforcement.
type CodexNativeHTTPHandler struct {
	planner              CodexNativeHTTPRequestPlanner
	session              CodexNativeHTTPRequestSession
	upstream             url.URL
	requests             *codexNativeHTTPRequestGate
	planningContext      context.Context
	cancelPlanning       context.CancelFunc
	installedProbe       atomic.Pointer[codexInstalledHTTPGateProbe]
	reportPlanFailure    func(CodexHTTPRequestPlanFailure)
	reportSessionFailure func(codexNativeHTTPSessionFailure)
}

func (handler *CodexNativeHTTPHandler) installCodexInstalledHTTPGateProbe(probe *codexInstalledHTTPGateProbe) (func(), error) {
	if handler == nil || probe == nil || !handler.installedProbe.CompareAndSwap(nil, probe) {
		return nil, errCodexInstalledListenerAcceptance
	}
	var once sync.Once
	return func() {
		once.Do(func() { handler.installedProbe.CompareAndSwap(probe, nil) })
	}, nil
}

// NewCodexNativeHTTPHandler validates every dependency before the listener can
// expose the authoritative native HTTP path.
func NewCodexNativeHTTPHandler(planner CodexNativeHTTPRequestPlanner, session CodexNativeHTTPRequestSession, upstream string) (*CodexNativeHTTPHandler, error) {
	if planner == nil || session == nil {
		return nil, errors.New("Codex native HTTP handler unavailable")
	}
	parsed, err := url.Parse(strings.TrimSpace(upstream))
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, errors.New("Codex native HTTP upstream is invalid")
	}
	planningContext, cancelPlanning := context.WithCancel(context.Background())
	return &CodexNativeHTTPHandler{
		planner: planner, session: session, upstream: *parsed,
		requests:             newCodexNativeHTTPRequestGate(),
		planningContext:      planningContext,
		cancelPlanning:       cancelPlanning,
		reportPlanFailure:    reportCodexNativeHTTPPlanFailure,
		reportSessionFailure: reportCodexNativeHTTPSessionFailure,
	}, nil
}

func reportCodexNativeHTTPPlanFailure(failure CodexHTTPRequestPlanFailure) {
	fmt.Fprintf(os.Stderr, "cq: Codex route trace transport=http event=plan_failed stage=%s reason=%s\n", failure.Stage, failure.Reason)
}

type codexNativeHTTPSessionFailure struct {
	stage     string
	reason    string
	roundTrip *codexHTTPRoundTripError
}

func classifyCodexNativeHTTPSessionFailure(err error) codexNativeHTTPSessionFailure {
	var roundTrip *codexHTTPRoundTripError
	if errors.As(err, &roundTrip) {
		return codexNativeHTTPSessionFailure{stage: "round_trip", reason: string(roundTrip.reason), roundTrip: roundTrip}
	}
	return codexNativeHTTPSessionFailure{stage: "session", reason: string(codexRequestFailureReason(err))}
}

func reportCodexNativeHTTPSessionFailure(failure codexNativeHTTPSessionFailure) {
	if failure.roundTrip == nil {
		fmt.Fprintf(os.Stderr, "cq: Codex route trace transport=http event=session_failed stage=%s reason=%s\n", failure.stage, failure.reason)
		return
	}
	facts := failure.roundTrip.facts
	fmt.Fprintf(
		os.Stderr,
		"cq: Codex route trace transport=http event=session_failed stage=%s reason=%s dispatched=%t got_conn=%t conn_reused=%t conn_was_idle=%t idle_ms=%d wrote_request=%t write_error=%t got_first_response_byte=%t\n",
		failure.stage,
		failure.reason,
		true,
		facts.GotConn,
		facts.ConnReused,
		facts.ConnWasIdle,
		facts.IdleMS,
		facts.WroteRequest,
		facts.WriteError,
		facts.GotFirstResponseByte,
	)
}

const codexHTTPRequestPlanUnknown CodexHTTPRequestPlanErrorCode = "unknown"

func safeCodexHTTPRequestPlanErrorCode(code CodexHTTPRequestPlanErrorCode) CodexHTTPRequestPlanErrorCode {
	switch code {
	case CodexHTTPRequestPlanUnavailable,
		CodexHTTPRequestPlanInspect,
		CodexHTTPRequestPlanInventory,
		CodexHTTPRequestPlanRouteSnapshot,
		CodexHTTPRequestPlanDispatch,
		CodexHTTPRequestPlanFreeze,
		CodexHTTPRequestPlanBegin:
		return code
	default:
		return codexHTTPRequestPlanUnknown
	}
}

// CloseAndDrain permanently closes native request admission and waits until
// every request admitted before the close has fully returned from TryServe.
func (handler *CodexNativeHTTPHandler) CloseAndDrain(ctx context.Context) error {
	if handler == nil {
		return errors.New("Codex native HTTP handler unavailable")
	}
	if ctx == nil {
		return errors.New("Codex native HTTP drain context unavailable")
	}
	drained := handler.requests.closeAdmission()
	if handler.cancelPlanning != nil {
		handler.cancelPlanning()
	}
	return waitForCodexNativeHTTPDrain(ctx, drained)
}

// TryServe is the enforcement implementation. It claims every request before
// reading it, so every return path reports handled and legacy routing cannot run.
func (handler *CodexNativeHTTPHandler) TryServe(writer http.ResponseWriter, request *http.Request, compact bool) (bool, string) {
	if handler == nil || handler.planner == nil || handler.session == nil || writer == nil || request == nil {
		if request != nil {
			emitCodexTrace(request.Context(), CodexTraceEvent{Phase: "admission", Outcome: "error", Reason: "handler_unavailable"})
		}
		if writer != nil {
			writeError(writer, http.StatusServiceUnavailable, "api_error", "Codex native HTTP routing unavailable")
		}
		return true, ""
	}
	release, admitted := handler.requests.enter()
	if !admitted {
		emitCodexTrace(request.Context(), CodexTraceEvent{Phase: "admission", Outcome: "rejected", Reason: "admission_closed"})
		closeCodexNativeHTTPRejectedRequestBody(request.Body)
		writeError(writer, http.StatusServiceUnavailable, "api_error", "Codex native HTTP routing unavailable")
		return true, ""
	}
	defer release()
	emitCodexTrace(request.Context(), CodexTraceEvent{Phase: "admission", Outcome: "accepted"})
	path := codexInstalledHTTPProbeResponses
	if compact {
		path = codexInstalledHTTPProbeCompact
	}
	trace := handler.installedProbe.Load().begin(path)
	if trace != nil {
		request = request.Clone(withCodexInstalledHTTPTrace(request.Context(), trace))
		defer trace.finish()
	}
	encoded, err := readCodexNativeHTTPRequest(request)
	if err != nil {
		emitCodexTrace(request.Context(), CodexTraceEvent{Phase: "request_body", Outcome: "error", Reason: string(codexRequestFailureReason(err))})
		writeError(writer, http.StatusBadRequest, "invalid_request_error", "failed to read request body")
		return true, ""
	}
	emitCodexTrace(request.Context(), CodexTraceEvent{Phase: "request_body", Outcome: "read", BytesIn: int64(len(encoded))})
	if route, ok := request.Context().Value(responsesProviderRouteContextKey{}).(responsesProviderRoute); ok && route != nil {
		if handled, model := route(writer, request, encoded); handled {
			clearBytes(encoded)
			return true, model
		}
	}
	emitCodexRawTracePayload(request.Context(), PayloadEvent{
		Method: request.Method, Path: request.URL.Path, Provider: "codex", RouteKind: "codex_native",
		Direction: "downstream_request", Headers: codexTraceHeaders(request.Header), Complete: true,
	}, encoded)

	return handler.serveEncoded(writer, request, compact, encoded, nil)
}

func (handler *CodexNativeHTTPHandler) serveEncoded(writer http.ResponseWriter, request *http.Request, compact bool, encoded []byte, claim *CodexRetainedHTTPRequestClaim) (bool, string) {
	defer clearBytes(encoded)
	// Freeze the retry budget from the first plan so a changing inventory cannot
	// keep one downstream request retrying indefinitely.
	remainingQuotaRetries := -1
	observedCachedLimit := false
	var scheduledRetry *codexScheduledQuotaRetry
	if claim == nil {
		scheduledRetry = newCodexScheduledQuotaRetry(handler.planner)
	}
	fallback, _ := request.Context().Value(codexHTTPSubscriptionFallbackKey{}).(responsesProviderRoute)
	var paidFallback responsesProviderRoute
	_, hasTurnState, turnStateErr := ParseCodexTurnStateHeader(request.Header)
	if claim == nil && !compact && !hasTurnState && turnStateErr == nil {
		paidFallback, _ = request.Context().Value(codexHTTPAPIFallbackKey{}).(responsesProviderRoute)
	}
	waitForRefill := func() bool {
		if scheduledRetry == nil {
			return false
		}
		ctx, release := handler.requestPlanningContext(request.Context())
		defer release()
		return scheduledRetry.hold(ctx)
	}
	for {
		trace := codexInstalledHTTPTraceFromContext(request.Context())
		emitCodexTrace(request.Context(), CodexTraceEvent{Phase: "planning", Outcome: "started"})
		prepared, err := func() (CodexPreparedHTTPRequest, error) {
			ctx, release := handler.requestPlanningContext(request.Context())
			defer release()
			input := CodexHTTPRequestPlanInput{Encoded: encoded, Headers: request.Header}
			if claim != nil {
				expected := claim.ExpectedBound
				input.ExpectedBound = &expected
				input.retainedPlanning = claim.planning
			}
			return handler.planner.Build(ctx, input)
		}()
		if err != nil {
			var limit *CachedUsageLimitError
			if errors.As(err, &limit) {
				scheduledRetry.scope(limit.weeklyRefillAccounts)
				if remainingQuotaRetries < 0 && !observedCachedLimit {
					observeCachedWorkload(request, encoded, compact)
					observedCachedLimit = true
				}
				if scheduledRetry.try(request.Context()) {
					continue
				}
			}
			if claim == nil && fallback != nil && errors.As(err, &limit) {
				if handled, model := fallback(writer, request, encoded); handled {
					return true, model
				}
			}
			if limit != nil && waitForRefill() {
				continue
			}
			if paidFallback != nil && limit != nil && len(limit.openAIAPIFallbackAccounts) != 0 {
				if handled, model := paidFallback(writer, request, encoded); handled {
					return true, model
				}
			}
			if writeCodexCapacityError(writer, err) {
				return true, ""
			}
			status := http.StatusServiceUnavailable
			errorType := "api_error"
			message := "Codex native HTTP routing unavailable"
			failure := CodexHTTPRequestPlanFailure{Stage: codexHTTPRequestPlanUnknown, Reason: CodexRequestFailureUnknown}
			var planErr *CodexHTTPRequestPlanError
			if errors.As(err, &planErr) {
				failure.Stage = safeCodexHTTPRequestPlanErrorCode(planErr.Code)
				failure.Reason = safeCodexRequestFailureReason(planErr.Reason)
				if planErr.Code == CodexHTTPRequestPlanInspect {
					status = http.StatusBadRequest
					errorType = "invalid_request_error"
					message = "invalid Codex Responses request"
				}
			}
			if errors.Is(err, ErrSessionPolicyContinuity) || failure.Reason == CodexRequestFailureSessionPolicyContinuity {
				status = http.StatusBadRequest
				errorType = "invalid_request_error"
				message = "Codex session continuity conflicts with access policy"
				failure.Reason = CodexRequestFailureSessionPolicyContinuity
			}
			noteCodexObservation(request.Context(), codexObservationFields{Decision: "plan_failed", Reason: string(failure.Reason)})
			emitCodexTrace(request.Context(), CodexTraceEvent{
				Phase: "planning", Stage: string(failure.Stage), Outcome: "error", Reason: string(failure.Reason), StatusCode: status,
			})
			if handler.reportPlanFailure != nil {
				handler.reportPlanFailure(failure)
			}
			writeError(writer, status, errorType, message)
			return true, ""
		}

		if remainingQuotaRetries < 0 {
			remainingQuotaRetries = len(prepared.Dispatch.AccountUnavailableResetCandidates())
			if prepared.Dispatch.quotaRecoveryRetry || len(prepared.temporarilyUnavailable) != 0 {
				remainingQuotaRetries++
			}
		}
		model := ""
		if accounts := prepared.Dispatch.Accounts(); len(accounts) > 0 {
			model = accounts[0].Choice().EffectiveModel
		}
		emitCodexTrace(request.Context(), CodexTraceEvent{
			Phase: "planning", Outcome: "success", Candidates: codexTraceDispatchCandidates(prepared.Dispatch),
		})
		scheduledRetry.scope(prepared.Dispatch.weeklyRefillAccounts)
		canReplanQuota := prepared.portableQuotaRetry && prepared.Lifecycle != nil && (prepared.Lifecycle.EverAdmitted() || prepared.Dispatch.quotaRecoveryRetry)
		template := handler.requestTemplate(request, compact)
		emitCodexTrace(request.Context(), CodexTraceEvent{Phase: "session", Outcome: "started"})
		result, err := handler.session.Do(
			request.Context(),
			template,
			prepared.Dispatch,
			prepared.Frozen,
			prepared.Lifecycle,
		)
		if err != nil {
			if writeCodexCapacityError(writer, err) {
				return true, model
			}
			failure := classifyCodexNativeHTTPSessionFailure(err)
			noteCodexObservation(request.Context(), codexObservationFields{Decision: "session_failed", Reason: failure.reason})
			event := CodexTraceEvent{Phase: "session", Stage: failure.stage, Outcome: "error", Reason: failure.reason, StatusCode: http.StatusBadGateway}
			if failure.roundTrip != nil {
				event.ErrorClass = string(failure.roundTrip.reason)
			}
			emitCodexTrace(request.Context(), event)
			if handler.reportSessionFailure != nil {
				handler.reportSessionFailure(failure)
			}
			writeError(writer, http.StatusBadGateway, "api_error", "Codex upstream request failed")
			return true, model
		}
		if result.Response == nil || result.Response.Body == nil {
			failure := codexNativeHTTPSessionFailure{stage: "response_validate", reason: "response_unavailable"}
			noteCodexObservation(request.Context(), codexObservationFields{Decision: "session_failed", Reason: failure.reason})
			emitCodexTrace(request.Context(), CodexTraceEvent{Phase: "session", Stage: failure.stage, Outcome: "error", Reason: failure.reason, StatusCode: http.StatusBadGateway})
			if handler.reportSessionFailure != nil {
				handler.reportSessionFailure(failure)
			}
			writeError(writer, http.StatusBadGateway, "api_error", "Codex upstream response unavailable")
			return true, model
		}
		emitCodexTrace(request.Context(), CodexTraceEvent{
			Phase: "upstream_response", Outcome: codexTraceHTTPOutcome(result.Response.StatusCode),
			UpstreamStatus: result.Response.StatusCode, AccountHint: codexTraceAccountHint(result.Choice.AccountKey), Attempt: result.Attempt.Ordinal,
		})
		scheduledRetry.record(result.quotaRejected...)

		// The session has durably rejected this account before any response bytes
		// reached the client. A full create can now acquire a replacement binding.
		if result.quotaExhausted && canReplanQuota && claim == nil && remainingQuotaRetries > 0 && request.Context().Err() == nil {
			closeCodexHTTPResponseBody(result.Response.Body)
			if result.hardQuotaRejected && len(prepared.temporarilyUnavailable) != 0 {
				if _, err := result.Lifecycle.CompleteAccountUnavailableCycleContext(request.Context()); err != nil {
					writeError(writer, http.StatusBadGateway, "api_error", "Codex account failover failed")
					return true, model
				}
				prepared.refreshStaleReserve(request.Context(), handler.planner)
			}
			remainingQuotaRetries--
			request = request.Clone(request.Context())
			deleteCodexTurnStateHeader(request.Header)
			emitCodexTrace(request.Context(), CodexTraceEvent{Phase: "failover", Outcome: "replan", Reason: "capacity_exhausted", Retry: true, Failover: true})
			continue
		}

		if result.reserveProtected && result.Lifecycle.EverAdmitted() {
			// Keep reserve exclusions through replanning, then clear the temporary
			// cycle only once the final rejection must reach the client.
			next, completeErr := result.Lifecycle.CompleteAccountUnavailableCycleContext(request.Context())
			if completeErr != nil {
				closeCodexHTTPResponseBody(result.Response.Body)
				writeError(writer, http.StatusBadGateway, "api_error", "Codex account failover failed")
				return true, model
			}
			result.Lifecycle = next
		}

		if result.Response.StatusCode < http.StatusOK || result.Response.StatusCode >= http.StatusMultipleChoices {
			if result.hardQuotaRejected && scheduledRetry.try(request.Context()) {
				closeCodexHTTPResponseBody(result.Response.Body)
				continue
			}
			if claim == nil && result.quotaExhausted && fallback != nil {
				if handled, routedModel := fallback(writer, request, encoded); handled {
					closeCodexHTTPResponseBody(result.Response.Body)
					return true, routedModel
				}
			}
			if result.hardQuotaRejected && waitForRefill() {
				closeCodexHTTPResponseBody(result.Response.Body)
				continue
			}
			if paidFallback != nil && result.hardQuotaRejected && result.quotaExhausted && !result.reserveProtected && !result.Lifecycle.EverAdmitted() {
				factory, _ := handler.planner.(*CodexHTTPRequestPlanFactory)
				var capacity *CodexCapacityLedger
				if factory != nil {
					capacity = factory.Capacity
				}
				if codexAPIFallbackQuotaExhausted(capacity, prepared.Dispatch.openAIAPIFallbackAccounts, result.quotaRejected) {
					if handled, model := paidFallback(writer, request, encoded); handled {
						closeCodexHTTPResponseBody(result.Response.Body)
						return true, model
					}
				}
			}
			defer closeCodexHTTPResponseBody(result.Response.Body)
			_, relayErr := relayCodexHTTPResponse(writer, request, result.Response, false)
			emitCodexTrace(request.Context(), CodexTraceEvent{Phase: "relay", Outcome: codexTraceRelayOutcome(relayErr), UpstreamStatus: result.Response.StatusCode, Reason: codexTraceErrorReason(relayErr)})
			trace.relayedResponse(false, true, relayErr)
			return true, model
		}

		mode := codexHTTPResponseModeSSE
		if compact {
			mode = codexHTTPResponseModeCompact
		}
		relayErr := relayCodexAcceptedHTTPResponse(request.Context(), writer, result.Response, mode, result.Lifecycle,
			codexSameCallerCredential(request, result.Response.Request), result.workload)
		emitCodexTrace(request.Context(), CodexTraceEvent{Phase: "relay", Outcome: codexTraceRelayOutcome(relayErr), UpstreamStatus: result.Response.StatusCode, Reason: codexTraceErrorReason(relayErr)})
		trace.relayedResponse(true, false, relayErr)
		return true, model
	}
}

func (handler *CodexNativeHTTPHandler) requestPlanningContext(requestContext context.Context) (context.Context, func()) {
	if requestContext == nil {
		requestContext = context.Background()
	}
	ctx, cancel := context.WithCancel(requestContext)
	if handler == nil || handler.planningContext == nil {
		return ctx, cancel
	}
	stop := context.AfterFunc(handler.planningContext, cancel)
	if handler.planningContext.Err() != nil {
		cancel()
	}
	return ctx, func() {
		stop()
		cancel()
	}
}

func (handler *CodexNativeHTTPHandler) requestTemplate(request *http.Request, compact bool) *http.Request {
	target := handler.upstream
	target.Path = strings.TrimRight(target.Path, "/") + "/responses"
	if compact {
		target.Path += "/compact"
	}
	target.RawPath = ""
	target.RawQuery = request.URL.RawQuery
	return &http.Request{
		Method: http.MethodPost,
		URL:    &target,
		Header: make(http.Header),
		Body:   http.NoBody,
	}
}

func readCodexNativeHTTPRequest(request *http.Request) ([]byte, error) {
	if request == nil || request.Body == nil {
		return nil, nil
	}
	bodyReader := request.Body
	var closeErr error
	var closeOnce sync.Once
	closeBody := func() {
		closeOnce.Do(func() {
			defer func() {
				if recover() != nil {
					closeErr = errors.New("close Codex native HTTP request body")
				}
			}()
			closeErr = bodyReader.Close()
		})
	}
	stopCancelClose := context.AfterFunc(request.Context(), closeBody)
	body, err := io.ReadAll(bodyReader)
	stopCancelClose()
	closeBody()
	if err != nil || closeErr != nil || request.Context().Err() != nil {
		clearBytes(body)
		return nil, errors.New("read Codex native HTTP request")
	}
	if token, ok := request.Context().Value(cqCompactionTokenContextKey{}).(string); ok {
		return restoreCQCompactionHTTPBody(request, body, token)
	}
	return body, nil
}
