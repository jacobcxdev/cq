package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	codex "github.com/jacobcxdev/cq/internal/provider/codex"
)

func TestCodexOpenAIAPIFallbackHTTP(t *testing.T) {
	for _, tc := range []struct {
		name, extra, bodyOverride             string
		qualified, decline                    bool
		responseStatus, wantStatus, wantCalls int
	}{
		{name: "qualified", qualified: true, responseStatus: 200, wantStatus: 200, wantCalls: 1},
		{name: "qualified compacted history", qualified: true, bodyOverride: `{"model":"gpt-6.2-sol","input":[{"type":"compaction","encrypted_content":"gAAAAABrOpenAI"},{"type":"reasoning","summary":[],"encrypted_content":"gAAAAABrReason"},{"type":"message","role":"user","content":"continue"}]}`, responseStatus: 200, wantStatus: 200, wantCalls: 1},
		{name: "readable annotated history", qualified: true, bodyOverride: `{"model":"gpt-5.6-sol","input":[{"type":"function_call","call_id":"a","name":"f","arguments":"{}","encrypted_content":"private"},{"type":"function_call_output","call_id":"a","output":"done"},{"type":"agent_message","content":[{"type":"input_text","text":"continue"}],"encrypted_content":"private"}]}`, responseStatus: 200, wantStatus: 200, wantCalls: 1},
		{name: "opaque call", qualified: true, bodyOverride: `{"model":"gpt-5.6-sol","input":[{"type":"function_call","name":"f","call_id":"a","encrypted_content":"private"}]}`, wantStatus: 429},
		{name: "declined", qualified: true, decline: true, wantStatus: 429, wantCalls: 1},
		{name: "paid stream failed", qualified: true, responseStatus: 502, wantStatus: 502, wantCalls: 1},
		{name: "unqualified limit", wantStatus: 429},
		{name: "opaque previous response", qualified: true, extra: `,"previous_response_id":"resp_native"`, wantStatus: 429},
		{name: "prewarm", qualified: true, extra: `,"generate":false`, wantStatus: 429},
		{name: "access policy", qualified: true, extra: `,"access_programs":{"cyber":"daybreak_blue"}`, wantStatus: 429},
	} {
		t.Run(tc.name, func(t *testing.T) {
			limit := &CachedUsageLimitError{}
			if tc.qualified {
				limit.openAIAPIFallbackAccounts = []codex.AccountKey{"account-a"}
			}
			planner := &codexNativeHTTPPlannerStub{err: limit}
			handler, err := NewCodexNativeHTTPHandler(planner, &CodexHTTPRequestSession{}, "https://codex.example")
			if err != nil {
				t.Fatal(err)
			}
			var calls int
			body := `{"model":"gpt-5.6-sol","input":"full readable turn"` + tc.extra + `}`
			if tc.bodyOverride != "" {
				body = tc.bodyOverride
			}
			server := &Server{Config: &Config{}, CodexNativeHTTP: handler}
			server.OpenAIAPIFallback = func(_ context.Context, payload []byte) (*http.Response, error) {
				calls++
				if string(payload) != body {
					t.Error("fallback received different input")
				}
				if tc.decline {
					return nil, errors.New("not enough platform credit")
				}
				w := httptest.NewRecorder()
				w.WriteHeader(tc.responseStatus)
				if tc.responseStatus >= http.StatusBadRequest {
					_, _ = w.WriteString(`{"error":{"message":"private provider detail"}}`)
				}
				return w.Result(), nil
			}
			w := httptest.NewRecorder()
			server.handleLegacyCodexResponsesRoute(w, httptest.NewRequest(http.MethodPost, "/responses", strings.NewReader(body)))
			if w.Code != tc.wantStatus || calls != tc.wantCalls || planner.calls != 1 {
				t.Fatalf("status %d, callback calls %d, planner calls %d", w.Code, calls, planner.calls)
			}
			if strings.Contains(w.Body.String(), "private provider detail") {
				t.Fatal("fallback returned a private upstream error body")
			}
		})
	}
}

func TestCodexOpenAIAPIFallbackWebSocket(t *testing.T) {
	for _, qualified := range []bool{true, false} {
		var calls atomic.Int32
		limit := &CachedUsageLimitError{}
		if qualified {
			limit.openAIAPIFallbackAccounts = []codex.AccountKey{"account-a"}
		}
		server := &Server{
			Config:       &Config{ClaudeUpstream: "https://claude.example", CodexUpstream: "https://codex.example"},
			CodexRouting: &CodexRoutingRuntime{WebSocket: CodexModeStatus{Configured: CodexRoutingEnforce, Effective: CodexRoutingEnforce}},
			CodexWebSocketBroker: &codexTerminatingWebSocketHandler{
				plans:       &codexNativeHTTPPlannerStub{err: limit},
				upstream:    &codexWSBrokerDialerStub{},
				upstreamURL: "wss://codex.example/responses",
			},
			OpenAIAPIFallback: func(_ context.Context, payload []byte) (*http.Response, error) {
				calls.Add(1)
				var body map[string]json.RawMessage
				if json.Unmarshal(payload, &body) != nil || body["type"] != nil || string(body["stream"]) != "true" || !strings.Contains(string(body["input"]), "input_image") {
					t.Error("fallback did not receive a standard Responses request")
				}
				w := httptest.NewRecorder()
				writeZAITestSSE(w, "paid-response", nil)
				return w.Result(), nil
			},
		}
		conn := openZAITestWebSocket(t, server, nil)
		const history = `[{"type":"message","role":"user","content":[{"type":"input_text","text":"continue"},{"type":"input_image","image_url":"data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="}],"encrypted_content":"private"}]`
		frame := strings.Replace(string(codexTerminatingWSFrame("turn-first", "")), `"input":[]`, `"input":`+history, 1)
		if err := conn.WriteMessage(websocket.TextMessage, []byte(frame)); err != nil {
			t.Fatal(err)
		}
		if qualified {
			if got := readZAITestCompletion(t, conn).Response.ID; got != "paid-response" || calls.Load() != 1 {
				t.Fatalf("completed response %q, fallback called %d times", got, calls.Load())
			}
		} else {
			var frame struct {
				Status int `json:"status"`
			}
			if err := conn.ReadJSON(&frame); err != nil || frame.Status != 429 || calls.Load() != 0 {
				t.Fatalf("quota status %d, fallback called %d times, read error %v", frame.Status, calls.Load(), err)
			}
		}
	}
}

func TestCodexOpenAIAPIFallbackAfterHTTPHardRejection(t *testing.T) {
	for _, test := range []struct {
		name         string
		body         string
		otherAccount bool
		wantCalls    int
	}{
		{name: "definite exhaustion", body: `{"error":{"type":"usage_limit_reached"}}`, wantCalls: 1},
		{name: "unknown other account", body: `{"error":{"type":"usage_limit_reached"}}`, otherAccount: true},
		{name: "transient 429", body: `{"error":{"type":"rate_limit_exceeded"}}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			choice := codexHTTPSessionChoice("account-a")
			choice.RequestedModel, choice.EffectiveModel = "gpt-5.6-sol", "gpt-5.6-sol"
			frozen, encoded := newCodexHTTPSessionFrozenRequest(t, choice)
			events := []string{}
			lifecycle := &codexHTTPSessionLifecycle{
				account: "account-a", events: &events,
				slotAccounts: map[uint32]codex.AccountKey{1: "account-a"},
			}
			pool := []codex.AccountKey{"account-a"}
			if test.otherAccount {
				pool = append(pool, "account-b")
			}
			planner := &codexNativeHTTPPlannerStub{prepared: CodexPreparedHTTPRequest{
				Frozen: frozen, Lifecycle: lifecycle,
				Dispatch: CodexFrozenDispatchPlan{
					status: CodexRoutePlanReady,
					accounts: []CodexFrozenDispatchAccount{{choice: choice, attempts: []CandidateAttempt{
						codexHTTPSessionAttempt("account-a", "candidate-a", "revision-a", 1),
					}}},
					openAIAPIFallbackAccounts: pool,
				},
			}}
			dispatcher := &codexNativeHTTPDispatcher{
				response: &http.Response{
					StatusCode: http.StatusTooManyRequests,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       &codexNativeHTTPEventBody{Reader: strings.NewReader(test.body), events: &events},
				},
				wantURL: "https://codex.example/responses", wantBody: encoded, events: &events,
			}
			handler, err := NewCodexNativeHTTPHandler(planner, &CodexHTTPRequestSession{Executor: dispatcher}, "https://codex.example")
			if err != nil {
				t.Fatal(err)
			}
			var calls int
			server := &Server{
				Config: &Config{}, CodexNativeHTTP: handler,
				OpenAIAPIFallback: func(context.Context, []byte) (*http.Response, error) {
					calls++
					return httptest.NewRecorder().Result(), nil
				},
			}
			w := httptest.NewRecorder()
			server.handleLegacyCodexResponsesRoute(w, httptest.NewRequest(http.MethodPost, "/responses", strings.NewReader(string(encoded))))
			wantStatus := http.StatusTooManyRequests
			if test.wantCalls != 0 {
				wantStatus = http.StatusOK
			}
			if w.Code != wantStatus || calls != test.wantCalls || dispatcher.calls != 1 {
				t.Fatalf("status %d, paid calls %d, native calls %d", w.Code, calls, dispatcher.calls)
			}
		})
	}
}

func TestCodexOpenAIAPIFallbackWebSocketHardExhaustionAndRecovery(t *testing.T) {
	for _, handshake := range []bool{false, true} {
		name := "application rejection"
		if handshake {
			name = "handshake rejection"
		}
		t.Run(name, func(t *testing.T) {
			coordinator, _, now := openCodexLeaseRuntimeTestCoordinator(t)
			runtimeLease := newCodexLeaseRuntimeTest(t, coordinator)
			seed := codexLeaseRuntimeTestPlan("unused", nil)
			inventory := codex.Inventory{Accounts: []codex.LogicalAccount{
				frozenDispatchTestLogicalAccount("account-a", frozenDispatchCandidate("account-a", "candidate-a", "revision-a", codex.SourceSystem, false, now.Add(time.Hour))),
			}}
			ledger := NewCodexCapacityLedger(func() time.Time { return *now }, time.Hour)
			var ready, recovered atomic.Bool
			factory := &CodexHTTPRequestPlanFactory{
				Inventory: &codexHTTPRequestPlanTestInventory{inventory: inventory}, Routes: coordinator,
				Runtime: runtimeLease, DefaultAccountKey: "account-a", Authority: seed.Authority,
				Now: func() time.Time { return *now }, TransportKind: "websocket", Capacity: ledger,
				RecoverScheduledQuota: func(_ context.Context, accounts []codex.AccountKey) bool {
					if !ready.Load() || len(accounts) != 1 || accounts[0] != "account-a" {
						return false
					}
					recovered.Store(true)
					return true
				},
			}
			rejected := &codexWSBrokerConnStub{reads: []codexWSBrokerRead{{messageType: websocket.TextMessage, payload: codexWSBrokerHard429()}}}
			dialer := &codexWSBrokerDialerStub{connections: map[codex.AccountKey][]websocketRelayConn{"account-a": {rejected}}}
			if handshake {
				dialer.connections = nil
				dialer.outcomes = map[codex.AccountKey][]codexWSBrokerDialOutcome{"account-a": {
					{response: &http.Response{StatusCode: http.StatusTooManyRequests, Header: make(http.Header)}, body: codexWSBrokerHard429(), err: errors.New("quota rejected")},
				}}
			}
			var calls atomic.Int32
			server := &Server{
				Config:       &Config{ClaudeUpstream: "https://claude.example", CodexUpstream: "https://codex.example"},
				CodexRouting: &CodexRoutingRuntime{WebSocket: CodexModeStatus{Configured: CodexRoutingEnforce, Effective: CodexRoutingEnforce}},
				CodexWebSocketBroker: &codexTerminatingWebSocketHandler{
					plans: factory, capacity: ledger, upstream: dialer, upstreamURL: "wss://codex.example/responses",
				},
				OpenAIAPIFallback: func(_ context.Context, body []byte) (*http.Response, error) {
					count := calls.Add(1)
					if count == 2 && (!strings.Contains(string(body), "visible-history") || strings.Contains(string(body), "previous_response_id")) {
						t.Error("paid response history was not reconstructed")
					}
					w := httptest.NewRecorder()
					output := []json.RawMessage{json.RawMessage(`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"visible-history"}]}`)}
					writeZAITestSSE(w, "paid-response", output)
					return w.Result(), nil
				},
			}
			conn := openZAITestWebSocket(t, server, nil)
			if err := conn.WriteMessage(websocket.TextMessage, codexTerminatingWSFrame("turn-first", "")); err != nil {
				t.Fatal(err)
			}
			if got := readZAITestCompletion(t, conn).Response.ID; got != "paid-response" || calls.Load() != 1 {
				t.Fatalf("completed response %q, fallback called %d times", got, calls.Load())
			}
			const previous = `,"previous_response_id":"paid-response"`
			if err := conn.WriteMessage(websocket.TextMessage, codexTerminatingWSFrame("turn-first", previous)); err != nil {
				t.Fatal(err)
			}
			if got := readZAITestCompletion(t, conn).Response.ID; got != "paid-response" || calls.Load() != 2 {
				t.Fatalf("continued response %q, fallback called %d times", got, calls.Load())
			}
			ready.Store(true)
			if err := conn.WriteMessage(websocket.TextMessage, codexTerminatingWSFrame("turn-first", previous)); err != nil {
				t.Fatal(err)
			}
			var frame struct {
				Status int `json:"status"`
			}
			if err := conn.ReadJSON(&frame); err != nil || frame.Status != 409 || calls.Load() != 2 || !recovered.Load() {
				t.Fatalf("status %d, fallback called %d times, reset tried %v, read error %v", frame.Status, calls.Load(), recovered.Load(), err)
			}
		})
	}
}

func TestCodexOpenAIAPIFallbackWebSocketExtraCreditsGuardVsReserve(t *testing.T) {
	for _, tc := range []struct {
		name         string
		dialErr      error
		wantFallback bool
	}{
		{
			name:         "extra credits guard exhaustion falls back",
			dialErr:      &codexExtraCreditsLimitError{&codexReserveLimitError{&CachedUsageLimitError{}}},
			wantFallback: true,
		},
		{
			name:         "local reserve protection does not fall back",
			dialErr:      &codexReserveLimitError{CachedUsageLimitError: &CachedUsageLimitError{}},
			wantFallback: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			coordinator, _, now := openCodexLeaseRuntimeTestCoordinator(t)
			runtimeLease := newCodexLeaseRuntimeTest(t, coordinator)
			seed := codexLeaseRuntimeTestPlan("unused", nil)
			inventory := codex.Inventory{Accounts: []codex.LogicalAccount{
				frozenDispatchTestLogicalAccount("account-a", frozenDispatchCandidate("account-a", "candidate-a", "revision-a", codex.SourceSystem, false, now.Add(time.Hour))),
			}}
			ledger := NewCodexCapacityLedger(func() time.Time { return *now }, time.Hour)
			factory := &CodexHTTPRequestPlanFactory{
				Inventory: &codexHTTPRequestPlanTestInventory{inventory: inventory}, Routes: coordinator,
				Runtime: runtimeLease, DefaultAccountKey: "account-a", Authority: seed.Authority,
				Now: func() time.Time { return *now }, TransportKind: "websocket", Capacity: ledger,
			}
			dialer := &codexWSBrokerDialerStub{
				outcomes: map[codex.AccountKey][]codexWSBrokerDialOutcome{
					"account-a": {{err: tc.dialErr, skipDispatch: true}},
				},
			}
			var calls atomic.Int32
			server := &Server{
				Config:       &Config{ClaudeUpstream: "https://claude.example", CodexUpstream: "https://codex.example"},
				CodexRouting: &CodexRoutingRuntime{WebSocket: CodexModeStatus{Configured: CodexRoutingEnforce, Effective: CodexRoutingEnforce}},
				CodexWebSocketBroker: &codexTerminatingWebSocketHandler{
					plans: factory, capacity: ledger, upstream: dialer, upstreamURL: "wss://codex.example/responses",
				},
				OpenAIAPIFallback: func(_ context.Context, _ []byte) (*http.Response, error) {
					calls.Add(1)
					w := httptest.NewRecorder()
					output := []json.RawMessage{json.RawMessage(`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"paid-ok"}]}`)}
					writeZAITestSSE(w, "paid-response", output)
					return w.Result(), nil
				},
			}
			conn := openZAITestWebSocket(t, server, nil)
			if err := conn.WriteMessage(websocket.TextMessage, codexTerminatingWSFrame("turn-first", "")); err != nil {
				t.Fatal(err)
			}
			if tc.wantFallback {
				if got := readZAITestCompletion(t, conn).Response.ID; got != "paid-response" || calls.Load() != 1 {
					t.Fatalf("completed response %q, fallback called %d times", got, calls.Load())
				}
			} else {
				var frame struct {
					Status int `json:"status"`
				}
				if err := conn.ReadJSON(&frame); err != nil || frame.Status != http.StatusTooManyRequests || calls.Load() != 0 {
					t.Fatalf("status %d, fallback called %d times, err %v", frame.Status, calls.Load(), err)
				}
			}
		})
	}
}
