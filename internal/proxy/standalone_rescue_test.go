package proxy

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/testutil"
)

func TestStandaloneRescueControlsAndRouting(t *testing.T) {
	var normal, relayed atomic.Int32
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		normal.Add(1)
		identity, ok := runtimeCallerIdentity(r.Context())
		if !ok || identity != "system" {
			t.Error("normal request lost its admitted system identity")
		}
		w.WriteHeader(http.StatusNoContent)
	})
	credits := &rescueDynamicCredits{}
	transport := rescueRoundTripperFunc(func(r *http.Request) (*http.Response, error) {
		relayed.Add(1)
		if r.URL.String() != DefaultCodexUpstream+"/responses" || r.Header.Get("Authorization") != "Bearer upstream" {
			t.Error("unexpected rescue route or credential")
		}
		for _, name := range []string{"Proxy-Authorization", "X-Api-Key", "X-Cq-Token", runtimeCallerAuthorityHeader} {
			if r.Header.Get(name) != "" {
				t.Errorf("relay retained private header %s", name)
			}
		}
		return &http.Response{StatusCode: http.StatusAccepted, Header: make(http.Header), Body: http.NoBody}, nil
	})
	store := &runtimeEvidenceTestStore{failAt: 1}
	h := standaloneRescueFixture(t, t.Context(), next, transport, credits, store)
	serve := func(method, path, bearer string, status int) string {
		t.Helper()
		request := httptest.NewRequest(method, path, nil)
		request.Header.Set("Authorization", "Bearer "+bearer)
		request.Header.Set("Proxy-Authorization", "Bearer local-token")
		request.Header.Set("X-Api-Key", "local-token")
		request.Header.Set("X-Cq-Token", "local-token")
		request.Header.Set(runtimeCallerAuthorityHeader, "private")
		response := httptest.NewRecorder()
		h.ServeHTTP(response, request)
		if response.Code != status {
			t.Fatalf("%s %s status = %d, want %d", method, path, response.Code, status)
		}
		return response.Body.String()
	}
	serve(http.MethodPost, "/responses", "system-bearer", http.StatusNoContent)
	serve(http.MethodGet, RuntimeRescueStatusPath, "local-token", http.StatusOK)
	serve(http.MethodPost, RuntimeRescueEnterPath, "upstream", http.StatusUnauthorized)
	serve(http.MethodPost, RuntimeRescueEnterPath, "local-token", http.StatusConflict)
	serve(http.MethodPost, "/responses", "system-bearer", http.StatusNoContent)
	store.failAt = 0
	body := serve(http.MethodPost, RuntimeRescueEnterPath, "local-token", http.StatusOK)
	if !strings.Contains(body, `"mode":"rescue"`) {
		t.Fatalf("enter = %s", body)
	}
	serve(http.MethodPost, "/responses", "upstream", http.StatusAccepted)
	serve(http.MethodPost, "/responses", "local-token", http.StatusForbidden)
	serve(http.MethodGet, RuntimePolicyPath, "local-token", http.StatusForbidden)
	serve(http.MethodPost, "/v1/registry/refresh", "upstream", http.StatusForbidden)
	credits.blocked.Store(true)
	serve(http.MethodPost, "/responses", "upstream", http.StatusServiceUnavailable)
	if normal.Load() != 2 || relayed.Load() != 1 {
		t.Fatalf("normal = %d, relayed = %d", normal.Load(), relayed.Load())
	}
}

func TestStandaloneRescueDrainsAcrossTransitions(t *testing.T) {
	normalStarted, rescueStarted := make(chan struct{}), make(chan struct{})
	normalCtx, finishNormal := context.WithCancel(t.Context())
	defer finishNormal()
	rescueCtx, finishRescue := context.WithCancel(t.Context())
	defer finishRescue()
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery == "first" {
			close(normalStarted)
			<-normalCtx.Done()
		}
		w.WriteHeader(http.StatusNoContent)
	})
	transport := rescueRoundTripperFunc(func(r *http.Request) (*http.Response, error) {
		close(rescueStarted)
		<-rescueCtx.Done()
		return &http.Response{StatusCode: http.StatusAccepted, Header: make(http.Header), Body: http.NoBody}, nil
	})
	h := standaloneRescueFixture(t, t.Context(), next, transport, &rescueDynamicCredits{}, &runtimeEvidenceTestStore{})
	request := func(query string) int {
		req := httptest.NewRequest(http.MethodPost, "/responses?"+query, nil)
		req.Header.Set("Authorization", "Bearer system-bearer")
		response := httptest.NewRecorder()
		h.ServeHTTP(response, req)
		return response.Code
	}
	start := func(query string, started <-chan struct{}) <-chan int {
		t.Helper()
		done := make(chan int, 1)
		go func() {
			defer func() {
				if recover() != nil {
					done <- 0
				}
			}()
			done <- request(query)
		}()
		select {
		case <-started:
		case status := <-done:
			t.Fatalf("%s request returned early with status %d", query, status)
		case <-time.After(5 * time.Second):
			t.Fatalf("%s request did not reach its handler", query)
		}
		return done
	}
	normalDone := start("first", normalStarted)
	if err := h.EnterRescue(t.Context()); err != nil {
		t.Fatal(err)
	}
	rescueDone := start("second", rescueStarted)
	finishNormal()
	if got := <-normalDone; got != http.StatusNoContent {
		t.Fatalf("original normal status = %d", got)
	}
	waitForRuntimeMode(t, h, TrafficModeRescue)
	if err := h.ExitRescue(t.Context(), WorkerManifestV1{}); err != nil {
		t.Fatal(err)
	}
	health := httptest.NewRecorder()
	h.ServeHTTP(health, httptest.NewRequest(http.MethodGet, "/health", nil))
	var status struct {
		Mode   TrafficMode
		Active int `json:"active_rescue_requests"`
	}
	if err := json.Unmarshal(health.Body.Bytes(), &status); err != nil || health.Code != http.StatusOK || status.Mode != TrafficModeRescueExitDraining || status.Active != 1 {
		t.Fatalf("exit health = %d %s", health.Code, health.Body)
	}
	if got := request("third"); got != http.StatusNoContent {
		t.Fatalf("new normal status = %d", got)
	}
	finishRescue()
	if got := <-rescueDone; got != http.StatusAccepted {
		t.Fatalf("original rescue status = %d", got)
	}
	waitForRuntimeMode(t, h, TrafficModeNormal)
}

type standalonePanicStore struct {
	runtimeEvidenceTestStore
	panicNext bool
}

func (s *standalonePanicStore) Commit(ctx context.Context, record RuntimeModeEvidenceV1) error {
	if record.Phase == RuntimeModePhaseEffective && s.panicNext {
		s.panicNext = false
		panic("injected mode publication failure")
	}
	return s.runtimeEvidenceTestStore.Commit(ctx, record)
}

func TestStandaloneRescueRetryAndShutdown(t *testing.T) {
	store := &standalonePanicStore{}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	h := standaloneRescueFixture(t, ctx, http.NotFoundHandler(), http.DefaultTransport, &rescueDynamicCredits{}, store)
	for _, tc := range []struct {
		start              func(context.Context) error
		pending, effective TrafficMode
	}{
		{h.EnterRescue, TrafficModeRescueDraining, TrafficModeRescue},
		{func(ctx context.Context) error { return h.ExitRescue(ctx, WorkerManifestV1{}) }, TrafficModeRescueExitDraining, TrafficModeNormal},
	} {
		store.panicNext = true
		for _, want := range []TrafficMode{tc.pending, tc.effective} {
			if err := tc.start(ctx); err != nil {
				t.Fatal(err)
			}
			h.rescueTransitions.Wait()
			if got := h.TrafficMode(); got != want {
				t.Fatalf("mode = %q, want %q", got, want)
			}
		}
	}
	h.stopStandalone(cancel)
	if h.EnterRescue(t.Context()) == nil || h.ExitRescue(t.Context(), WorkerManifestV1{}) == nil {
		t.Fatal("admitted transition after standalone shutdown")
	}
}

func standaloneRescueFixture(t *testing.T, ctx context.Context, next http.Handler, transport http.RoundTripper, credits rescueCreditPolicy, mode RuntimeModeEvidenceStore) *RuntimeSupervisor {
	t.Helper()
	path := filepath.Join(testutil.PrivateRoot(t), "admissions")
	admissions, err := OpenNormalCallerAdmissionStore(testutil.PrivateFS(t, path), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := admissions.Close(); err != nil {
			t.Error(err)
		}
	})
	source := func(context.Context) ([]NormalCallerCredentialV1, error) {
		return []NormalCallerCredentialV1{
			{Domain: NormalCallerLocal, Bearer: "local-token", SubjectID: "local-owner"},
			{Domain: NormalCallerCodex, Bearer: "system-bearer", SubjectID: "system"},
		}, nil
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	h, err := newStandaloneCallerIngress(next, NewNormalCallerBranchClassifier(nil), source, admissions, key)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Config: &Config{LocalToken: "local-token"}, CodexModelsTransport: transport}
	supervisor, err := s.newStandaloneRescue(ctx, h, admissions, key, mode, credits)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(supervisor.rescueTransitions.Wait)
	return supervisor
}
