package proxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"
)

type codexHTTPResponseMode uint8

const (
	codexHTTPResponseModeSSE codexHTTPResponseMode = iota + 1
	codexHTTPResponseModeCompact
)

var (
	errCodexHTTPResponseMalformed           = errors.New("Codex accepted response is malformed")
	errCodexHTTPResponseNoTerminal          = errors.New("Codex accepted response has no typed terminal evidence")
	errCodexHTTPResponseConflictingTerminal = errors.New("Codex accepted response has conflicting terminal evidence")
	errCodexHTTPResponseConflictingAnchor   = errors.New("Codex accepted response has conflicting response anchors")
	errCodexHTTPResponseCompactTooLarge     = errors.New("Codex compact response exceeds limit")
	errCodexHTTPResponseInvalidMode         = errors.New("Codex accepted response mode is invalid")
	errCodexHTTPResponseUnavailable         = errors.New("Codex accepted response lifecycle is unavailable")
	errCodexHTTPResponseNilHandle           = errors.New("Codex accepted response lifecycle returned a nil handle")
	errCodexHTTPDownstreamCancelledRead     = errors.New("Codex caller cancelled stream read")
)

type codexHTTPResponseOutcome uint8

const (
	codexHTTPResponseOutcomeUnknown codexHTTPResponseOutcome = iota
	codexHTTPResponseOutcomeCompleted
	codexHTTPResponseOutcomeFailed
)

// codexHTTPObservedResponseEvidence retains raw provider continuity values only
// until the lifecycle hashes them. It must never be logged or persisted here.
type codexHTTPObservedResponseEvidence struct {
	responseAnchor    string
	hasResponseAnchor bool
	hasEncryptedState bool
}

// codexHTTPResponseObserver delays one terminal mutation until the body is
// closed. Transport uncertainty normally overrides terminal-looking bytes.
// A caller cancelling after a valid, relayed completion cannot undo it.
type codexHTTPResponseObserver struct {
	workload      *workloadAttempt
	quotaRejected bool
	mu            sync.Mutex
	finishOnce    sync.Once

	stream    context.Context
	cleanup   context.Context
	mode      codexHTTPResponseMode
	lifecycle CodexHTTPRequestLifecycle
	parser    *CodexSSEParser
	compact   []byte
	overflow  bool
	finished  bool

	outcome     codexHTTPResponseOutcome
	endTurn     bool
	evidence    codexHTTPObservedResponseEvidence
	evidenceErr error
	finishErr   error

	metricsDiag *routeDiagnostics
	measurement codexResponseMeasurement
	metrics     *CodexResponseMetrics
}

func newCodexHTTPResponseObserver(ctx context.Context, mode codexHTTPResponseMode, lifecycle CodexHTTPRequestLifecycle) *codexHTTPResponseObserver {
	if ctx == nil {
		ctx = context.Background()
	}
	observer := &codexHTTPResponseObserver{
		stream:      ctx,
		cleanup:     context.WithoutCancel(ctx),
		mode:        mode,
		lifecycle:   lifecycle,
		metricsDiag: codexResponseMetricsDiagnostics(ctx),
	}
	if mode == codexHTTPResponseModeSSE {
		observer.parser = NewCodexSSEParser(0)
	}
	return observer
}

// Observe consumes a borrowed byte slice. It never retains or changes the
// relayed slice, and calls arriving after Finish are ignored. Provider-owned
// continuity metadata is persisted before the caller may relay its bytes.
func (observer *codexHTTPResponseObserver) Observe(chunk []byte) error {
	if observer == nil || len(chunk) == 0 {
		return nil
	}
	observer.mu.Lock()
	defer observer.mu.Unlock()
	if observer.finished {
		return nil
	}
	switch observer.mode {
	case codexHTTPResponseModeSSE:
		return observer.observeSSELocked(chunk)
	case codexHTTPResponseModeCompact:
		if observer.overflow {
			return nil
		}
		var ok bool
		observer.compact, ok = appendCodexObservationBody(observer.compact, chunk, codexProtocolMaxBytes)
		if !ok {
			observer.compact = nil
			observer.overflow = true
		}
	}
	return nil
}

func (observer *codexHTTPResponseObserver) observeSSELocked(chunk []byte) error {
	if observer.parser == nil || observer.evidenceErr != nil {
		return nil
	}
	var receivedAt time.Time
	if observer.metricsDiag != nil {
		receivedAt = time.Now()
	}
	observations, err := observer.parser.Feed(chunk)
	var turnState string
	for _, observation := range observations {
		if observation.Kind == CodexSSEMetadata && observation.TurnState != "" {
			turnState = observation.TurnState
			break
		}
	}
	for _, observation := range observations {
		observer.observeSSEEventLocked(observation)
		if observer.evidenceErr != nil {
			break
		}
		if observer.metricsDiag != nil {
			if trace := observer.metricsDiag.trace; trace != nil {
				trace.observe(observation, receivedAt)
			}
			if metrics := observer.measurement.observe(observation, receivedAt); metrics != nil {
				observer.metrics = metrics
			}
		}
	}
	if turnState != "" {
		if mutationErr := observer.admitStreamedTurnStateLocked(turnState); mutationErr != nil {
			return mutationErr
		}
	}
	if observer.evidenceErr == nil && err != nil {
		observer.evidenceErr = errors.Join(errCodexHTTPResponseMalformed, err)
	}
	return nil
}

func (observer *codexHTTPResponseObserver) observeSSEEventLocked(observation CodexSSEObservation) {
	if observation.ServiceTier != "" {
		observer.workload.confirmSpeed(time.Now(), observation.ServiceTier)
	}
	if observation.Kind == CodexSSEMalformed {
		observer.evidenceErr = errCodexHTTPResponseMalformed
		return
	}
	if observation.HasEncryptedState {
		observer.evidence.hasEncryptedState = true
	}
	if observation.ResponseID != "" {
		if len(observation.ResponseID) > codexTurnIDMaxBytes {
			observer.evidenceErr = errCodexHTTPResponseMalformed
			return
		}
		if observer.evidence.hasResponseAnchor && observer.evidence.responseAnchor != observation.ResponseID {
			observer.evidenceErr = errCodexHTTPResponseConflictingAnchor
			return
		}
		observer.evidence.responseAnchor = observation.ResponseID
		observer.evidence.hasResponseAnchor = true
	}
	switch observation.Kind {
	case CodexSSECompleted:
		endTurn := true
		if observation.EndTurn != nil {
			endTurn = *observation.EndTurn
		}
		observer.recordTerminalLocked(codexHTTPResponseOutcomeCompleted, endTurn)
	case CodexSSEError:
		observer.quotaRejected = subscriptionFailureOutcome(observation) == "blocked"
		observer.recordTerminalLocked(codexHTTPResponseOutcomeFailed, false)
	}
}

func (observer *codexHTTPResponseObserver) admitStreamedTurnStateLocked(turnState string) error {
	if observer.lifecycle == nil {
		return errCodexHTTPResponseUnavailable
	}
	next, err := observer.lifecycle.AdmitHTTP2xxContext(observer.stream, CodexHTTPAdmissionEvidence{
		TurnState:    turnState,
		HasTurnState: true,
	})
	if err != nil {
		return err
	}
	if next == nil {
		return errCodexHTTPResponseNilHandle
	}
	observer.lifecycle = next
	return nil
}

func (observer *codexHTTPResponseObserver) recordTerminalLocked(outcome codexHTTPResponseOutcome, endTurn bool) {
	if observer.outcome != codexHTTPResponseOutcomeUnknown {
		observer.evidenceErr = errCodexHTTPResponseConflictingTerminal
		return
	}
	observer.outcome = outcome
	observer.endTurn = endTurn
}

// Finish classifies the complete body once, records one terminal outcome, then
// drains exactly one response-observer reference. The first call wins.
func (observer *codexHTTPResponseObserver) Finish(cause error) error {
	if observer == nil {
		return errors.Join(cause, errCodexHTTPResponseUnavailable)
	}
	observer.finishOnce.Do(func() {
		observer.finish(cause)
	})
	observer.mu.Lock()
	defer observer.mu.Unlock()
	return observer.finishErr
}

func (observer *codexHTTPResponseObserver) finish(cause error) {
	observer.mu.Lock()
	observer.finished = true
	if cause == nil {
		observer.finaliseEvidenceLocked()
	}
	outcome := observer.outcome
	endTurn := observer.endTurn
	evidence := observer.evidence
	evidenceErr := observer.evidenceErr
	lifecycle := observer.lifecycle
	metrics := observer.metrics
	observer.compact = nil
	observer.parser = nil
	observer.evidence = codexHTTPObservedResponseEvidence{}
	observer.mu.Unlock()
	responseEvidence := CodexHTTPResponseEvidence{
		ResponseAnchor:    evidence.responseAnchor,
		HasResponseAnchor: evidence.hasResponseAnchor,
		HasEncryptedState: evidence.hasEncryptedState,
	}

	resultErr := errors.Join(cause, evidenceErr)
	if cause != nil || evidenceErr != nil {
		outcome = codexHTTPResponseOutcomeUnknown
	}
	if outcome == codexHTTPResponseOutcomeCompleted {
		codexProcessRuntimeObservability.recordCompletion()
		observer.workload.finish(time.Now(), "served")
	} else if outcome == codexHTTPResponseOutcomeFailed && observer.quotaRejected {
		observer.workload.finish(time.Now(), "blocked")
	} else {
		observer.workload.finish(time.Now(), "failed")
	}
	if lifecycle == nil {
		observer.storeFinishError(errors.Join(resultErr, errCodexHTTPResponseUnavailable))
		return
	}

	var next CodexHTTPRequestLifecycle
	var terminalErr error
	switch outcome {
	case codexHTTPResponseOutcomeCompleted:
		next, terminalErr = lifecycle.ProviderCompleted(CodexHTTPCompletionEvidence{
			CodexHTTPResponseEvidence: responseEvidence,
			EndTurn:                   endTurn,
		})
	case codexHTTPResponseOutcomeFailed:
		next, terminalErr = lifecycle.ProviderFailed(responseEvidence)
	default:
		next, terminalErr = lifecycle.IndeterminateContext(observer.cleanup, responseEvidence)
	}
	if terminalErr == nil {
		if next == nil {
			terminalErr = errCodexHTTPResponseNilHandle
		} else {
			lifecycle = next
		}
	}
	_, drainErr := lifecycle.Drain()
	finishErr := errors.Join(resultErr, terminalErr, drainErr)
	if finishErr == nil && outcome == codexHTTPResponseOutcomeCompleted {
		observer.metricsDiag.recordResponseMetrics(metrics)
	}
	observer.storeFinishError(finishErr)
}

func (observer *codexHTTPResponseObserver) finaliseEvidenceLocked() {
	switch observer.mode {
	case codexHTTPResponseModeSSE:
		if observer.evidenceErr == nil && observer.parser != nil {
			observations, err := observer.parser.Finish()
			var turnState string
			for _, observation := range observations {
				if observation.Kind == CodexSSEMetadata && observation.TurnState != "" {
					turnState = observation.TurnState
				}
			}
			for _, observation := range observations {
				observer.observeSSEEventLocked(observation)
				if observer.evidenceErr != nil {
					break
				}
			}
			if turnState != "" {
				observer.evidenceErr = observer.admitStreamedTurnStateLocked(turnState)
			}
			if observer.evidenceErr == nil && err != nil {
				observer.evidenceErr = errors.Join(errCodexHTTPResponseMalformed, err)
			}
		}
		if observer.evidenceErr == nil && observer.outcome == codexHTTPResponseOutcomeUnknown {
			observer.evidenceErr = errCodexHTTPResponseNoTerminal
		}
	case codexHTTPResponseModeCompact:
		if observer.overflow {
			observer.evidenceErr = errCodexHTTPResponseCompactTooLarge
			return
		}
		compact, err := ParseCodexCompactResponse(observer.compact)
		if err != nil {
			observer.evidenceErr = errCodexHTTPResponseMalformed
			return
		}
		observer.evidence.hasEncryptedState = compact.HasEncryptedState
		if len(compact.ResponseID) > codexTurnIDMaxBytes {
			observer.evidenceErr = errCodexHTTPResponseMalformed
			return
		}
		if compact.ResponseID != "" {
			observer.evidence.responseAnchor = compact.ResponseID
			observer.evidence.hasResponseAnchor = true
		}
		observer.workload.confirmSpeed(time.Now(), compact.ServiceTier)
		if observer.metricsDiag != nil && observer.metricsDiag.trace != nil {
			observer.metricsDiag.trace.observe(CodexSSEObservation{Kind: CodexSSECompleted, Type: "response.completed", ServiceTier: compact.ServiceTier}, time.Now())
		}
		observer.outcome = codexHTTPResponseOutcomeCompleted
		observer.endTurn = true
	default:
		observer.evidenceErr = errCodexHTTPResponseInvalidMode
	}
}

func (observer *codexHTTPResponseObserver) hasSSECompletion() bool {
	observer.mu.Lock()
	defer observer.mu.Unlock()
	return observer.mode == codexHTTPResponseModeSSE && observer.outcome == codexHTTPResponseOutcomeCompleted && observer.evidenceErr == nil
}

func (observer *codexHTTPResponseObserver) storeFinishError(err error) {
	observer.mu.Lock()
	observer.finishErr = err
	observer.mu.Unlock()
}

func readCodexHTTPResponseBody(body io.Reader, buffer []byte) (read int, err error) {
	if body == nil {
		return 0, errors.New("Codex HTTP response body read failed")
	}
	defer func() {
		if recover() != nil {
			read = 0
			err = errors.New("Codex HTTP response body read failed")
		}
	}()
	return body.Read(buffer)
}

func closeCodexHTTPResponseBody(body io.Closer) (err error) {
	if body == nil {
		return nil
	}
	defer func() {
		if recover() != nil {
			err = errors.New("Codex HTTP response body close failed")
		}
	}()
	return body.Close()
}

// relayCodexAcceptedHTTPResponse consumes response.Body. The body is closed
// before terminal persistence and Drain so durable socket extinction never
// precedes release of the live upstream response.
func relayCodexAcceptedHTTPResponse(ctx context.Context, writer http.ResponseWriter, response *http.Response, mode codexHTTPResponseMode, lifecycle CodexHTTPRequestLifecycle, usesCallerCredential bool, workloads ...*workloadAttempt) error {
	if ctx == nil {
		ctx = context.Background()
	}
	observer := newCodexHTTPResponseObserver(ctx, mode, lifecycle)
	if len(workloads) > 0 {
		observer.workload = workloads[0]
	}
	if response == nil {
		return observer.Finish(errors.New("Codex accepted response is nil"))
	}
	if response.Body == nil {
		return observer.Finish(errors.New("Codex accepted response body is nil"))
	}
	if writer == nil {
		closeErr := closeCodexHTTPResponseBody(response.Body)
		return observer.Finish(errors.Join(errors.New("Codex accepted response writer is nil"), closeErr))
	}
	for key, values := range response.Header {
		if mode == codexHTTPResponseModeSSE && http.CanonicalHeaderKey(key) == "Content-Length" {
			continue
		}
		for _, value := range values {
			writer.Header().Add(key, value)
		}
	}
	writer.WriteHeader(response.StatusCode)
	var relayErr error
	if mode == codexHTTPResponseModeSSE {
		relayErr = relayCodexNormalisedHTTPBody(ctx, writer, response.Body, observer.Observe, usesCallerCredential)
	} else {
		relayErr = relayCodexObservedHTTPBody(ctx, writer, response.Body, false, observer.Observe)
	}
	closeErr := closeCodexHTTPResponseBody(response.Body)
	if closeErr == nil && ctx.Err() == context.Canceled &&
		(relayErr == nil || relayErr == errCodexHTTPDownstreamCancelledRead) && observer.hasSSECompletion() {
		// The SSE copier writes buffered events before returning a read error.
		// Keep validated completion, while reporting the caller's cancellation.
		return errors.Join(context.Canceled, observer.Finish(nil))
	}
	if relayErr == errCodexHTTPDownstreamCancelledRead {
		relayErr = context.Canceled
	}
	return observer.Finish(errors.Join(relayErr, closeErr, ctx.Err()))
}

type codexHTTPNormalisedReader struct {
	ctx     context.Context
	body    io.Reader
	observe func([]byte) error
}

func (reader codexHTTPNormalisedReader) Read(buffer []byte) (int, error) {
	if err := reader.ctx.Err(); err != nil {
		if err == context.Canceled {
			return 0, errCodexHTTPDownstreamCancelledRead
		}
		return 0, err
	}
	read, err := readCodexHTTPResponseBody(reader.body, buffer)
	if read == 0 && err == context.Canceled && reader.ctx.Err() == context.Canceled {
		return 0, errCodexHTTPDownstreamCancelledRead
	}
	if read > 0 {
		if observeErr := reader.observe(buffer[:read]); observeErr != nil {
			return 0, observeErr
		}
	}
	return read, err
}

func relayCodexNormalisedHTTPBody(ctx context.Context, writer http.ResponseWriter, body io.Reader, observe func([]byte) error, usesCallerCredential bool) error {
	source := codexHTTPNormalisedReader{ctx: ctx, body: body, observe: observe}
	return copyNormalisedResponsesSSE(zaiFlushWriter{writer}, source, func(data []byte) ([]byte, error) {
		if !usesCallerCredential {
			wrapped, err := ParseCodexWrappedError(data)
			if err == nil && wrapped.AuthFailure {
				return []byte(codexRoutedAuthErrorEvent), nil
			}
		}
		return plaintextCollaborationResponse(data)
	}, true)
}

func relayCodexObservedHTTPBody(ctx context.Context, writer http.ResponseWriter, body io.Reader, flush bool, observe func([]byte) error) error {
	flusher, canFlush := writer.(http.Flusher)
	buffer := make([]byte, 4096)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		read, readErr := readCodexHTTPResponseBody(body, buffer)
		if read > 0 {
			if err := observe(buffer[:read]); err != nil {
				return err
			}
			written, writeErr := writer.Write(buffer[:read])
			if writeErr == nil && written != read {
				writeErr = io.ErrShortWrite
			}
			if writeErr != nil {
				return writeErr
			}
			if flush && canFlush {
				flusher.Flush()
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return nil
			}
			return readErr
		}
	}
}
