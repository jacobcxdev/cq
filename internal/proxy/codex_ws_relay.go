package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	codex "github.com/jacobcxdev/cq/internal/provider/codex"
)

// ExplicitWebSocketExecutor dials one already-selected credential attempt.
type ExplicitWebSocketExecutor interface {
	Dial(context.Context, RouteChoice, CandidateAttempt, string, http.Header) (*websocket.Conn, *http.Response, []byte, error)
}

type explicitWebSocketDispatchExecutor interface {
	dialOnDispatch(context.Context, RouteChoice, CandidateAttempt, string, http.Header, func(CandidateAttempt)) (*websocket.Conn, *http.Response, []byte, CandidateAttempt, error)
}

// CodexWebSocketAttemptExecutor resolves secrets only for one upstream dial.
type CodexWebSocketAttemptExecutor struct {
	ExtraCredits *CodexExtraCreditsGuard
	Reserve      *CodexReserve
	Inventory    codex.CredentialInventory
	Secrets      codex.ExactSecretResolver
	Dialer       websocket.Dialer
}

func NewCodexWebSocketAttemptExecutor(inventory codex.CredentialInventory, secrets codex.ExactSecretResolver) *CodexWebSocketAttemptExecutor {
	egress, _ := NewCodexEgress("") // Empty policy is always valid.
	return &CodexWebSocketAttemptExecutor{
		Inventory: inventory,
		Secrets:   secrets,
		Dialer:    egress.WebSocket,
	}
}

// Dial performs one explicit upstream handshake without selection or retry.
func (e *CodexWebSocketAttemptExecutor) Dial(ctx context.Context, choice RouteChoice, attempt CandidateAttempt, upstreamURL string, incoming http.Header) (*websocket.Conn, *http.Response, []byte, error) {
	conn, response, body, _, err := executeCodexWebSocketAttempt(e, ctx, choice, attempt, upstreamURL, incoming, nil)
	return conn, response, body, err
}

func (e *CodexWebSocketAttemptExecutor) dialOnDispatch(ctx context.Context, choice RouteChoice, attempt CandidateAttempt, upstreamURL string, incoming http.Header, onDispatch func(CandidateAttempt)) (*websocket.Conn, *http.Response, []byte, CandidateAttempt, error) {
	if err := e.reserveDispatchError(choice.AccountKey); err != nil {
		return nil, nil, nil, attempt, err
	}
	if e == nil || e.Secrets == nil {
		return nil, nil, nil, attempt, fmt.Errorf("Codex WebSocket executor unavailable")
	}
	if attempt.AccountKey == "" || attempt.Candidate.AccountKey != attempt.AccountKey || choice.AccountKey != attempt.AccountKey {
		return nil, nil, nil, attempt, fmt.Errorf("Codex WebSocket attempt identity mismatch")
	}
	material, resolved, err := codex.ResolvePlannedCandidate(ctx, e.Inventory, e.Secrets, attempt.plannedCandidate())
	actual := candidateAttemptFromPlan(resolved, attempt.Ordinal)
	if err != nil {
		return nil, nil, nil, actual, fmt.Errorf("resolve Codex WebSocket credential candidate: %w", err)
	}
	if material.AccessToken == "" {
		return nil, nil, nil, actual, fmt.Errorf("resolved Codex WebSocket credential has no access token")
	}
	headers := cloneCodexAppServerHeaders(incoming)
	headers.Set("Authorization", "Bearer "+material.AccessToken)
	headers.Del("x-api-key")
	if material.AccountID != "" {
		headers.Set("ChatGPT-Account-ID", material.AccountID)
	} else {
		headers.Del("ChatGPT-Account-ID")
	}
	if err := e.extraCreditsDispatchError(ctx, choice); err != nil {
		return nil, nil, nil, actual, err
	}
	dialer := e.Dialer
	if onDispatch != nil {
		onDispatch(actual)
	}
	started := time.Now()
	conn, response, err := codexWSDialTraceFromContext(ctx).dial(ctx, dialer, upstreamURL, headers)
	if trace, _ := ctx.Value(codexWSRequestDialTraceKey{}).(*codexRequestTrace); trace != nil {
		trace.addWSDialDuration(time.Since(started))
	}
	if err == nil {
		return conn, response, nil, actual, nil
	}
	var body []byte
	if response != nil && response.Body != nil {
		body, _ = ioReadBounded(response.Body, codexAttemptResponseLimit)
		response.Body.Close()
	}
	return nil, response, body, actual, err
}

func executeCodexWebSocketAttempt(executor ExplicitWebSocketExecutor, ctx context.Context, choice RouteChoice, attempt CandidateAttempt, upstreamURL string, incoming http.Header, onDispatch func(CandidateAttempt)) (*websocket.Conn, *http.Response, []byte, CandidateAttempt, error) {
	if aware, ok := executor.(explicitWebSocketDispatchExecutor); ok {
		ctx, recorder := withCodexWSDialTrace(ctx)
		conn, response, body, actual, err := aware.dialOnDispatch(ctx, choice, attempt, upstreamURL, incoming, onDispatch)
		stage, dial := recorder.snapshot(response)
		emitCodexWSHandshake(ctx, response, body, choice, actual, err, stage, dial)
		return conn, response, body, actual, err
	}
	if onDispatch != nil {
		onDispatch(attempt)
	}
	conn, response, body, err := executor.Dial(ctx, choice, attempt, upstreamURL, incoming)
	emitCodexWSHandshakePayload(ctx, response, body, choice, attempt, err)
	return conn, response, body, attempt, err
}

type websocketRelayConn interface {
	ReadMessage() (int, []byte, error)
	WriteMessage(int, []byte) error
	WriteControl(int, []byte, time.Time) error
	SetReadDeadline(time.Time) error
	SetWriteDeadline(time.Time) error
	Close() error
}

type websocketRelayGeneration struct {
	value atomic.Uint64
}

// relayWebSocketPair supervises both pumps, fences late writes, and joins exit.
func relayWebSocketPair(ctx context.Context, left, right websocketRelayConn) error {
	return relayWebSocketPairObserved(ctx, left, right, nil)
}

func relayWebSocketPairObserved(ctx context.Context, left, right websocketRelayConn, observe func(fromClient bool, messageType int, message []byte) func()) error {
	return relayWebSocketPairGuarded(ctx, left, right, observe, nil, nil)
}

type codexWSRelayEnd struct {
	stage string
	err   error
}

func (end codexWSRelayEnd) upstreamDisconnected() bool {
	if end.stage != "upstream_read" && end.stage != "upstream_write" {
		return false
	}
	var networkError *net.OpError
	return websocket.IsCloseError(end.err, websocket.CloseAbnormalClosure, websocket.CloseInternalServerErr) ||
		errors.Is(end.err, io.EOF) || errors.Is(end.err, io.ErrUnexpectedEOF) ||
		errors.Is(end.err, net.ErrClosed) || errors.As(end.err, &networkError)
}

func relayWebSocketPairGuarded(ctx context.Context, left, right websocketRelayConn, observe func(bool, int, []byte) func(), guard func(int, []byte) error, firstEnd func(codexWSRelayEnd)) error {
	var downstreamWrite sync.Mutex
	if ctx == nil {
		ctx = context.Background()
	}
	var generation websocketRelayGeneration
	active := generation.value.Add(1)
	ends := make(chan codexWSRelayEnd, 2)
	pump := func(src, dst websocketRelayConn, fromClient bool) {
		readStage, writeStage := "upstream_read", "downstream_write"
		if fromClient {
			readStage, writeStage = "downstream_read", "upstream_write"
		}
		defer func() {
			if recovered := recover(); recovered != nil {
				ends <- codexWSRelayEnd{"relay_panic", errors.New("Codex WebSocket relay panic")}
			}
		}()
		for {
			messageType, message, err := src.ReadMessage()
			if err != nil {
				ends <- codexWSRelayEnd{readStage, err}
				return
			}
			if generation.value.Load() != active {
				ends <- codexWSRelayEnd{"context", context.Canceled}
				return
			}

			if fromClient && guard != nil {
				if err := guard(messageType, message); err != nil {
					downstreamWrite.Lock()
					_ = left.WriteMessage(websocket.TextMessage, codexReserveWSLimitFrame)
					downstreamWrite.Unlock()
					ends <- codexWSRelayEnd{"dispatch_guard", err}
					return
				}
			}
			var afterWrite func()
			if observe != nil {
				func() {
					defer func() { _ = recover() }()
					afterWrite = observe(fromClient, messageType, message)
				}()
			}

			if !fromClient {
				downstreamWrite.Lock()
			}
			writeErr := dst.WriteMessage(messageType, message)
			if !fromClient {
				downstreamWrite.Unlock()
			}
			if afterWrite != nil {
				func() {
					defer func() { _ = recover() }()
					afterWrite()
				}()
			}
			if writeErr != nil {
				ends <- codexWSRelayEnd{writeStage, writeErr}
				return
			}
		}
	}
	go pump(left, right, true)
	go pump(right, left, false)

	var first codexWSRelayEnd
	select {
	case first = <-ends:
	case <-ctx.Done():
		first = codexWSRelayEnd{"context", ctx.Err()}
	}
	generation.value.Add(1)
	if firstEnd != nil {
		firstEnd(first)
	}
	now := time.Now()
	_ = left.SetReadDeadline(now)
	_ = left.SetWriteDeadline(now)
	_ = right.SetReadDeadline(now)
	_ = right.SetWriteDeadline(now)
	_ = left.Close()
	_ = right.Close()
	second := <-ends
	return errors.Join(first.err, second.err)
}

func ioReadBounded(body io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("response exceeds %d bytes", limit)
	}
	return data, nil
}

func (e *CodexWebSocketAttemptExecutor) reserveDispatchError(account codex.AccountKey) error {
	if e == nil {
		return nil
	}
	return reserveDispatchError(e.Reserve, account)
}
