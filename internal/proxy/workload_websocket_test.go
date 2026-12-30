package proxy

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/jacobcxdev/cq/internal/provider/codex"
)

func TestWebSocketWorkloadObservesQuotaFailoverWithoutDiagnostics(t *testing.T) {
	_, _, factory, ctx := codexWSQuotaReplanFixture(t)
	sink := new(testWorkloadSink)
	ctx = withWorkloadRecorder(ctx, sink)
	frame := codexTerminatingWSFrame("turn-a", `,"reasoning":{"effort":"high"},"service_tier":"fast"`)
	a := &codexWSBrokerConnStub{reads: []codexWSBrokerRead{{messageType: websocket.TextMessage, payload: codexWSBrokerHard429()}}}
	b := &codexWSBrokerConnStub{reads: []codexWSBrokerRead{
		{messageType: websocket.TextMessage, payload: []byte(`{"type":"response.created","response":{"id":"response-b","service_tier":"default"}}`)},
		{messageType: websocket.TextMessage, payload: []byte(`{"type":"response.completed","response":{"id":"response-b","end_turn":true}}`)},
	}}
	dialer := &codexWSBrokerDialerStub{connections: map[codex.AccountKey][]websocketRelayConn{"account-a": {a}, "account-b": {b}}}
	codexWSQuotaReplanServe(t, ctx, factory, dialer, frame)
	sink.mu.Lock()
	defer sink.mu.Unlock()
	if len(sink.turns) != 2 || sink.outcomes[1] != "blocked" || sink.outcomes[2] != "served" {
		t.Fatalf("observed attempts = %+v, outcomes = %+v", sink.turns, sink.outcomes)
	}
	if sink.speeds[1] != "" || sink.speeds[2] != "default" {
		t.Fatalf("confirmed speeds = %+v", sink.speeds)
	}
	first, second := sink.turns[0], sink.turns[1]
	if !slices.Contains(first.EligibleAccounts, "account-a") || !slices.Equal(second.EligibleAccounts, []string{"account-b"}) {
		t.Fatalf("eligible routes = %v, %v", first.EligibleAccounts, second.EligibleAccounts)
	}
	if first.Account != "account-a" || second.Account != "account-b" || first.Turn == "" || first.Turn != second.Turn || first.Session == "" || first.Session != second.Session || second.Speed != "fast" || second.Effort != "high" || second.Model != "gpt-5.6-sol" || second.Provider != "codex" {
		t.Fatalf("attribution = %+v, %+v", first, second)
	}
}

func TestLegacyWebSocketWorkloadClosesAtCompletionWithoutDiagnostics(t *testing.T) {
	sink := new(testWorkloadSink)
	upgrader := websocket.Upgrader{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		for {
			if _, _, err = c.ReadMessage(); err != nil {
				return
			}
			if err := c.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"r","service_tier":"default"}}`)); err != nil {
				return
			}
			if err := c.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"r","end_turn":true}}`)); err != nil {
				return
			}
		}
	}))
	defer upstream.Close()
	headers := http.Header{}
	headers.Set(codexTurnMetadataKey, `{"session_id":"session-a","thread_id":"thread-a","turn_id":"first","request_kind":"turn"}`)
	headers.Set("Session_id", "session-a")
	c := dialLegacyWorkloadWS(t, sink, upstream.URL, headers)
	frame := []byte(`{"type":"response.create","model":"gpt-5.6-sol","service_tier":"fast","input":[]}`)
	for _, body := range [][]byte{frame, codexTerminatingWSFrame("second", ""), frame} {
		if err := c.WriteMessage(websocket.TextMessage, body); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if _, _, err := c.ReadMessage(); err != nil {
				t.Fatal(err)
			}
		}
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	if len(sink.turns) != 3 {
		t.Fatalf("work while socket stays open: %+v %+v", sink.turns, sink.outcomes)
	}
	for i, want := range []string{"first", "second", ""} {
		turn := sink.turns[i]
		if turn.Session != "session-a" || turn.Turn != want || turn.Model != "gpt-5.6-sol" || turn.Account != "account-a" || sink.outcomes[uint64(i+1)] != "served" {
			t.Fatalf("frame %d: %+v, outcomes %+v", i, turn, sink.outcomes)
		}
	}
	if sink.turns[0].Speed != "fast" || sink.speeds[1] != "default" {
		t.Fatalf("requested tier = %q, confirmed = %+v", sink.turns[0].Speed, sink.speeds)
	}
}

func TestLegacyWebSocketWorkloadRejectsQuotaAtHandshake(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"type":"usage_limit_reached"}}`))
	}))
	t.Cleanup(upstream.Close)
	sink := new(testWorkloadSink)
	c := dialLegacyWorkloadWS(t, sink, upstream.URL, nil)
	if err := c.WriteMessage(websocket.TextMessage, codexTerminatingWSFrame("turn-a", "")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.ReadMessage(); err == nil {
		t.Fatal("expected the upstream handshake rejection")
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	if len(sink.turns) != 1 || sink.outcomes[1] != "blocked" || sink.turns[0].Model != "" || sink.turns[0].Account != "account-a" {
		t.Fatalf("handshake workload = %+v, outcomes = %+v", sink.turns, sink.outcomes)
	}
}

func dialLegacyWorkloadWS(t *testing.T, sink *testWorkloadSink, upstreamURL string, headers http.Header) *websocket.Conn {
	t.Helper()
	s := &Server{
		Config: &Config{ClaudeUpstream: "https://claude.test", CodexUpstream: upstreamURL, LocalToken: "token"},
		CodexUpgradeTransport: &legacyCodexTokenTransport{
			Selector: &fakeCodexSelector{account: &codex.CodexAccount{AccessToken: "test", AccountKey: "account-a"}},
			Inner:    http.DefaultTransport,
		},
		Workload: sink,
	}
	h, err := s.handler()
	if err != nil {
		t.Fatal(err)
	}
	proxyServer := httptest.NewServer(h)
	t.Cleanup(proxyServer.Close)
	c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(proxyServer.URL, "http")+legacyCodexResponsesPath, headers)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if err := c.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestWebSocketWorkloadForecastForContinuation(t *testing.T) {
	for _, tc := range []struct {
		name string
		pin  codex.AccountKey
		want []string
	}{
		{"shared", "", []string{"account-a", "account-b"}},
		{"pinned", "account-a", []string{"account-a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, factory, ctx := codexWSQuotaReplanFixtureWithAnchor(t, "response-a-seed")
			factory.PinnedAccountKey = tc.pin
			sink := new(testWorkloadSink)
			upstream := &codexWSBrokerConnStub{reads: []codexWSBrokerRead{
				{messageType: websocket.TextMessage, payload: []byte(`{"type":"response.created","response":{"id":"response-a"}}`)},
				{messageType: websocket.TextMessage, payload: []byte(`{"type":"response.completed","response":{"id":"response-a","end_turn":true}}`)},
			}}
			candidate := factory.Inventory.(*codexHTTPRequestPlanTestInventory).inventory.Accounts[0].Candidates[0]
			active := codexWSActiveUpstream{conn: upstream, account: "account-a", generation: 1, attempt: CandidateAttempt{Candidate: candidate.Ref, Source: candidate.Source}}
			defer closeCodexWSActiveUpstream(&active)
			frame := codexTerminatingWSFrame("turn-a", `,"previous_response_id":"response-a-seed"`)
			pending, err := newCodexWSPendingFrame(websocket.TextMessage, frame)
			if err != nil {
				t.Fatal(err)
			}
			defer pending.Release()
			dialer := &codexWSBrokerDialerStub{}
			broker, err := newCodexTerminatingWSBroker(codexTerminatingWSBrokerConfig{Plans: factory, Capacity: factory.Capacity, Upstream: dialer, UpstreamURL: "wss://example.invalid/responses", DownstreamGeneration: 1})
			if err != nil {
				t.Fatal(err)
			}
			if err := broker.serveFrame(withWorkloadRecorder(ctx, sink), &codexWSBrokerConnStub{}, pending, &active); err != nil {
				t.Fatal(err)
			}
			if len(dialer.accounts) != 0 || len(upstream.writtenPayloads()) != 1 || len(sink.turns) != 1 || sink.turns[0].Account != "account-a" || !slices.Equal(sink.turns[0].EligibleAccounts, tc.want) {
				t.Fatalf("dials %v, writes %d, workload %+v, want one bound attempt with forecast routes %v", dialer.accounts, len(upstream.writtenPayloads()), sink.turns, tc.want)
			}
		})
	}
}

func TestWebSocketWorkloadForecastForBoundFullRequest(t *testing.T) {
	sink := new(testWorkloadSink)
	ctx := withWorkloadRecorder(t.Context(), sink)
	pending := &codexWSPendingFrame{portable: true}
	accounts := []CodexFrozenDispatchAccount{{choice: codexHTTPSessionChoice("account-a")}}
	now := time.Now()
	startWSWorkload(ctx, now, pending, accounts, 0, []codex.AccountKey{"account-b"}).finish(now, "served")
	if len(sink.turns) != 1 || !slices.Equal(sink.turns[0].EligibleAccounts, []string{"account-a", "account-b"}) {
		t.Fatalf("forecast treated a full request with a bound route as pinned: %+v", sink.turns)
	}
}
