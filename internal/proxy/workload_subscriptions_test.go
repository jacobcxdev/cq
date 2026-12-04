package proxy

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/jacobcxdev/cq/internal/modelregistry"
	"github.com/jacobcxdev/cq/internal/provider/grok"
)

func TestWorkloadObservedAcrossSubscriptionFallback(t *testing.T) {
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer primary.Close()
	s := &Server{
		Config:      &Config{},
		Catalog:     openCodeGoTestCatalog(),
		ZAIUpstream: primary.URL,
		ZAIAPIKey:   func() (string, error) { return "test-primary-key", nil },
		SharedBudgetRoutes: openCodeGoTestRoutes(func(*http.Request) (*http.Response, error) {
			w := httptest.NewRecorder()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.WriteString(`{"id":"fallback","status":"completed","service_tier":"default"}`)
			return w.Result(), nil
		}),
	}
	sink := new(testWorkloadSink)
	r := httptest.NewRequest(http.MethodPost, "/responses", strings.NewReader(`{"model":"glm-5.3","service_tier":"fast","reasoning":{"effort":"high"},"input":"hello"}`))
	r.Header.Set(codexTurnMetadataKey, `{"session_id":"chat","thread_id":"thread","turn_id":"work","request_kind":"turn"}`)
	w := httptest.NewRecorder()
	s.handleLegacyCodexResponsesRoute(w, r.WithContext(withWorkloadRecorder(r.Context(), sink)))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "fallback") {
		t.Fatalf("fallback failed: %d %s", w.Code, w.Body)
	}
	if len(sink.turns) != 2 || sink.outcomes[1] != "blocked" || sink.outcomes[2] != "served" {
		t.Fatalf("turns %+v outcomes %v", sink.turns, sink.outcomes)
	}
	blocked, served := sink.turns[0], sink.turns[1]
	if blocked.Provider != "zai" || served.Provider != string(modelregistry.ProviderOpenCodeGo) ||
		blocked.Session != "chat" || served.Session != blocked.Session || blocked.Turn != "work" ||
		served.Turn != blocked.Turn || served.Effort != "high" || served.Model != "glm-5.3" {
		t.Fatalf("wrong attribution %+v", sink.turns)
	}
	if served.Speed != "fast" || sink.speeds[2] != "default" {
		t.Fatalf("requested %q, served %q", served.Speed, sink.speeds[2])
	}
	if served.Account == "" || strings.Contains(served.Account, "key") {
		t.Fatalf("unsafe account %q", served.Account)
	}
}

func TestGrokWorkloadTracksServedStreamAndBlockedDemand(t *testing.T) {
	for _, tt := range []struct {
		expected string
		used     float64
		code     int
	}{{"served", 0, 200}, {"blocked", 100, 429}} {
		t.Run(tt.expected, func(t *testing.T) {
			s := grokTestServer(&grokTestAuthority{
				accounts: []grok.Account{{ID: "a", UserID: "user-a", Active: true}},
				used:     map[grok.AccountID]float64{"a": tt.used},
				respond: func(w http.ResponseWriter, _ *http.Request, _ []byte) {
					writeZAITestSSE(w, "grok-stream", nil)
				},
			})
			sink := new(testWorkloadSink)
			r := httptest.NewRequest(http.MethodPost, "/responses", strings.NewReader(`{"model":"grok-test","stream":true,"input":"hello"}`))
			w := httptest.NewRecorder()
			s.handleLegacyCodexResponsesRoute(w, r.WithContext(withWorkloadRecorder(r.Context(), sink)))
			if w.Code != tt.code {
				t.Fatalf("status %d: %s", w.Code, w.Body)
			}
			if len(sink.turns) != 1 || sink.turns[0].Provider != "grok" || sink.outcomes[1] != tt.expected {
				t.Fatalf("turns %+v outcomes %v", sink.turns, sink.outcomes)
			}
		})
	}
}

func TestSubscriptionFrameGroupsAnonymousRetries(t *testing.T) {
	sink := new(testWorkloadSink)
	ctx := withWorkloadRecorder(t.Context(), sink)
	bridge := responsesHTTPBridge{
		Name:       "test",
		Compaction: zaiCompactionRequested,
		Stream: func(ctx context.Context, _ *websocket.Conn, header http.Header, body []byte) (string, []json.RawMessage, error) {
			providerWorkload(ctx, header, body, "zai", "glm-test", "a", false).finish(time.Now(), "blocked")
			providerWorkload(ctx, header, body, "opencode-go", "glm-test", "b", false).finish(time.Now(), "served")
			return "served", nil, nil
		},
	}
	var state responsesHTTPBridgeState
	for range 2 {
		if err := state.serveFrame(ctx, nil, nil, websocket.TextMessage, []byte(`{"type":"response.create","model":"glm-test","input":"hi"}`), bridge); err != nil {
			t.Fatal(err)
		}
	}
	if len(sink.turns) != 4 {
		t.Fatalf("observed %d attempts, want 4", len(sink.turns))
	}
	a, b, c, d := sink.turns[0].Turn, sink.turns[1].Turn, sink.turns[2].Turn, sink.turns[3].Turn
	if a == "" || c == "" || a != b || c != d || a == c {
		t.Fatalf("turn identities %q %q %q %q", a, b, c, d)
	}
}

func TestGrokWorkloadDoesNotCountMalformedOrFailedResponseAsServed(t *testing.T) {
	for _, body := range []string{`{invalid`, `{"id":"resp-test","status":"failed","error":{"code":"server_error"}}`} {
		s := grokTestServer(&grokTestAuthority{
			accounts: []grok.Account{{ID: "a", UserID: "user-a", Active: true}},
			respond: func(w http.ResponseWriter, _ *http.Request, _ []byte) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(body))
			},
		})
		sink := new(testWorkloadSink)
		r := httptest.NewRequest(http.MethodPost, "/responses", strings.NewReader(`{"model":"grok-test","input":"hello"}`))
		s.handleLegacyCodexResponsesRoute(httptest.NewRecorder(), r.WithContext(withWorkloadRecorder(r.Context(), sink)))
		if sink.outcomes[1] != "failed" {
			t.Errorf("body %s gave %v", body, sink.outcomes)
		}
	}
}
