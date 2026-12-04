package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/history"
	"github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/provider/grok"
)

type testWorkloadSink struct {
	mu       sync.Mutex
	turns    []history.WorkloadTurn
	outcomes map[uint64]string
	speeds   map[uint64]string
}

func (s *testWorkloadSink) Start(_ time.Time, turn history.WorkloadTurn) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.turns = append(s.turns, turn)
	return uint64(len(s.turns))
}

func (s *testWorkloadSink) Finish(_ time.Time, handle uint64, outcome string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.outcomes == nil {
		s.outcomes = make(map[uint64]string)
	}
	s.outcomes[handle] = outcome
}

func (s *testWorkloadSink) ConfirmSpeed(_ time.Time, handle uint64, tier string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.speeds == nil {
		s.speeds = make(map[uint64]string)
	}
	s.speeds[handle] = tier
}

func TestWorkloadObservationCachedQuotaHasDemandWithoutDispatchedAccount(t *testing.T) {
	sink := new(testWorkloadSink)
	handler, err := NewCodexNativeHTTPHandler(&codexNativeHTTPPlannerStub{err: &CachedUsageLimitError{}}, &codexNativeHTTPSessionStub{}, "https://codex.example")
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/responses", strings.NewReader(`{"model":"gpt-5.6-sol","service_tier":"fast","reasoning":{"effort":"xhigh"}}`))
	w := httptest.NewRecorder()
	handler.TryServe(w, request.WithContext(withWorkloadRecorder(request.Context(), sink)), false)
	if w.Code != 429 || len(sink.turns) != 1 || sink.outcomes[1] != "blocked" {
		t.Fatalf("status %d, attempts %+v, outcomes %v", w.Code, sink.turns, sink.outcomes)
	}
	a := sink.turns[0]
	if a.Account != "" || a.Model != "" || a.Provider != "codex" || a.Effort != "xhigh" || a.Speed != "fast" {
		t.Fatalf("queued demand %+v", a)
	}
}

func TestWorkloadObservationLegacyUsesDispatchedRoute(t *testing.T) {
	sink := new(testWorkloadSink)
	s := &Server{
		Config: &Config{CodexUpstream: "https://codex.example"},
		CodexRequests: testCodexRequestRouter(&fakeCodexSelector{account: &codex.CodexAccount{AccessToken: "fixture", AccountID: "a"}}, roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("data: " + `{"type":"response.completed","response":{"id":"fixture","service_tier":"default"}}` + "\n\n"))}, nil
		})),
	}
	r := httptest.NewRequest(http.MethodPost, "/responses", strings.NewReader(`{"model":"gpt-5.6-sol","service_tier":"priority","reasoning":{"effort":"medium"}}`))
	w := httptest.NewRecorder()
	s.handleNativeCodex(w, r.WithContext(withWorkloadRecorder(r.Context(), sink)))
	if w.Code != 200 || len(sink.turns) != 1 || sink.outcomes[1] != "served" {
		t.Fatalf("status %d, attempts %+v, outcomes %v", w.Code, sink.turns, sink.outcomes)
	}
	if a := sink.turns[0]; a.Account == "" || a.Model != "gpt-5.6-sol" || a.Speed != "priority" || a.Effort != "medium" || sink.speeds[1] != "default" {
		t.Fatalf("routed work %+v", a)
	}
}

// A provider change in one chat must not relabel the separate OpenAI compaction.
func TestWorkloadObservationAcrossTransports(t *testing.T) {
	sink := new(testWorkloadSink)
	server := grokTestServer(&grokTestAuthority{accounts: []grok.Account{{ID: "g", UserID: "user", Active: true}}, used: map[grok.AccountID]float64{}})
	server.Config.CodexUpstream = "https://codex.example"
	server.Workload = sink
	server.CodexRequests = testCodexRequestRouter(&fakeCodexSelector{account: &codex.CodexAccount{AccessToken: "fixture", AccountID: "a"}}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/compact") {
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"id":"compact","object":"response.compaction","output":[],"service_tier":"priority"}`))}, nil
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("data: " + `{"type":"response.completed","response":{"id":"turn-a"}}` + "\n\n"))}, nil
	}))
	handler, err := server.handler()
	if err != nil {
		t.Fatal(err)
	}
	for i, op := range []struct{ path, model, provider, kind string }{
		{"/responses", "gpt-5.6-sol", "codex", "turn"}, {"/responses", "grok-test", "grok", "turn"}, {"/responses/compact", "gpt-5.6-sol", "codex", "compaction"},
	} {
		r := httptest.NewRequest(http.MethodPost, op.path, strings.NewReader(`{"model":"`+op.model+`","input":"message"}`))
		r.Header.Set("Session_id", "chat")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != 200 || len(sink.turns) != i+1 || sink.outcomes[uint64(i+1)] != "served" {
			t.Fatalf("%s %s: status=%d turns=%+v outcomes=%v", op.path, op.model, w.Code, sink.turns, sink.outcomes)
		}
		turn := sink.turns[i]
		if turn.Provider != op.provider || turn.Model != op.model || turn.Kind != op.kind || turn.Session != "chat" {
			t.Fatalf("wrong attribution for %s: %+v", op.model, turn)
		}
	}
	if sink.speeds[3] != "priority" {
		t.Fatalf("confirmed compaction speed %q", sink.speeds[3])
	}
}
