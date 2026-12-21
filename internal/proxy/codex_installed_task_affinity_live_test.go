//go:build !windows

package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/modelregistry"
	"golang.org/x/sys/unix"
)

func TestCodexInstalledSupervisorSupportsRemoteCompaction(t *testing.T) {
	if os.Getenv("CQ_RUN_CODEX_TASK_AFFINITY_ACCEPTANCE") != "1" {
		t.Skip("installed Codex supervisor acceptance requires explicit opt-in")
	}
	prepareCodexAcceptanceTestConfinement(t)
	clientPath, err := resolveCodexAcceptanceClientExecutable()
	if err != nil {
		t.Fatalf("resolve installed Codex client: %v", err)
	}
	clientProof, err := captureCodexInstalledExecutable(clientPath)
	if err != nil {
		t.Fatalf("capture installed Codex client: %v", err)
	}
	core, err := newCodexInstalledHTTPValidationRuntimeCore(context.Background())
	if err != nil {
		t.Fatalf("open authoritative validation runtime: %v", err)
	}
	t.Cleanup(func() {
		if err := core.close(); err != nil {
			t.Errorf("close authoritative validation runtime: %v", err)
		}
	})
	localToken, err := newCodexInstalledHTTPValidationToken()
	if err != nil {
		t.Fatal(err)
	}
	core.continuity.Store().mu.Lock()
	core.continuity.Store().modes = CodexModeAuthoritySnapshot{RecognisedAuthoritativeEpochs: []uint64{1, 149, 151}}
	core.continuity.Store().mu.Unlock()
	httpPlanner := &CodexHTTPRequestPlanFactory{
		Inventory: core.inventory, Capacity: core.capacity, Routes: core.continuity, Runtime: core.leaseRuntime,
		DefaultAccountKey: codexInstalledHTTPValidationDefault,
		Authority: CodexLeaseAuthorityPolicy{
			ModeEpoch: 151, Authoritative: true, RetainedAuthoritativeEpochs: []uint64{149},
		},
		Headroom: codexInstalledHTTPValidationHeadroom{}, HeadroomMode: HeadroomModeToken,
		TransportKind: "http",
		Now:           time.Now,
	}
	httpHandler, err := NewCodexNativeHTTPHandler(httpPlanner, &CodexHTTPRequestSession{
		Executor: &CodexAttemptExecutor{
			Inventory: core.inventory,
			Secrets:   core.inventory,
			Transport: &CodexTokenTransport{Inner: newCodexInstalledHTTPValidationRoundTripper(core.upstream.address)},
		},
		Refresher: core.inventory,
		Capacity:  core.capacity,
	}, "http://"+core.upstream.address)
	if err != nil {
		t.Fatalf("construct HTTP acceptance handler: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := httpHandler.CloseAndDrain(ctx); err != nil {
			t.Errorf("close HTTP acceptance handler: %v", err)
		}
	})
	server := &Server{
		Config: &Config{
			LocalToken:     localToken,
			ClaudeUpstream: "http://" + core.upstream.address,
			CodexUpstream:  "http://" + core.upstream.address,
		},
		CodexRouting: &CodexRoutingRuntime{
			HTTP:      CodexModeStatus{Configured: CodexRoutingEnforce, Effective: CodexRoutingEnforce, ModeEpoch: 149, AuthoritativeEpoch: 149},
			WebSocket: CodexModeStatus{Configured: CodexRoutingEnforce, Effective: CodexRoutingEnforce, ModeEpoch: 151, AuthoritativeEpoch: 151},
		},
		CodexNativeHTTP: httpHandler,
		Catalog:         modelregistry.NewCatalog(modelregistry.Snapshot{}),
	}
	traffic := &codexInstalledWebSocketTraffic{}
	webSocketUpstream, webSocketServer, webSocketErrors, err := startCodexAcceptanceHTTP(http.HandlerFunc(traffic.serveUpstream))
	if err != nil {
		t.Fatalf("start WebSocket acceptance upstream: %v", err)
	}
	t.Cleanup(func() { shutdownCodexAcceptanceServer(webSocketServer) })
	webSocketPlanner := &CodexHTTPRequestPlanFactory{
		Inventory: core.inventory, Capacity: core.capacity, Routes: core.continuity, Runtime: core.leaseRuntime,
		DefaultAccountKey: codexInstalledHTTPValidationDefault,
		Authority: CodexLeaseAuthorityPolicy{
			ModeEpoch: 151, Authoritative: true, RetainedAuthoritativeEpochs: []uint64{149},
		},
		TransportKind: "websocket",
		Now:           time.Now,
	}
	webSocketExecutor := NewCodexWebSocketAttemptExecutor(core.inventory, core.inventory)
	webSocketExecutor.Dialer.Proxy = nil
	server.CodexWebSocketBroker, err = NewCodexTerminatingWebSocketHandler(webSocketPlanner, webSocketExecutor, core.inventory, core.capacity, "http://"+webSocketUpstream.Addr().String())
	if err != nil {
		t.Fatalf("construct WebSocket acceptance handler: %v", err)
	}
	handler, err := server.RuntimeHandler()
	if err != nil {
		t.Fatalf("construct candidate runtime handler: %v", err)
	}
	listener, _ := newCodexRuntimeSupervisorAcceptanceServerWithCredential(t, handler, NormalCallerCredentialV1{
		Domain: NormalCallerCodex, Bearer: localToken,
		SubjectID:  string(codexInstalledHTTPValidationDefault) + "\x00validation-candidate-default\x00validation-revision-1",
		ValidUntil: time.Now().Add(time.Hour),
	})

	isolation := newCodexTaskAffinityAcceptanceIsolation(t, localToken)
	runner := codexTaskAffinityAcceptanceRunner{}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	if err := runCodexTaskAffinityAcceptanceTurnForTransport(ctx, runner, clientProof, listener.URL, isolation, false, true, "PONG"); err != nil {
		t.Fatalf("first Codex WebSocket turn: %v", err)
	}
	core.upstream.mu.Lock()
	responsesAfterWebSocket, compactAfterWebSocket := core.upstream.responses, core.upstream.compact
	core.upstream.mu.Unlock()
	if responsesAfterWebSocket != 0 || compactAfterWebSocket != 0 {
		t.Fatalf("HTTP traffic after WebSocket turn = responses %d compact %d, want 0/0", responsesAfterWebSocket, compactAfterWebSocket)
	}
	if err := runCodexCompactionAcceptanceTurn(ctx, runner, clientProof, listener.URL, isolation, true, "Reply with exactly PONG and no other text.", "PONG"); err != nil {
		t.Fatalf("resumed Codex HTTP turn: %v", err)
	}
	core.upstream.mu.Lock()
	responsesAfterResume, compactAfterResume := core.upstream.responses, core.upstream.compact
	core.upstream.mu.Unlock()
	if responsesAfterResume != 1 || compactAfterResume != 0 {
		t.Fatalf("HTTP traffic after resumed turn = responses %d compact %d, want 1/0", responsesAfterResume, compactAfterResume)
	}
	if err := runCodexCompactionAcceptanceTurn(ctx, runner, clientProof, listener.URL, isolation, true, "Reply with exactly PONG and no other text.", "PONG"); err != nil {
		t.Fatalf("resumed Codex HTTP compaction turn: %v", err)
	}
	shutdownCodexAcceptanceServer(webSocketServer)
	if err := codexAcceptanceServeError(webSocketErrors); err != nil {
		t.Fatalf("WebSocket acceptance upstream: %v", err)
	}
	core.upstream.mu.Lock()
	responses, compact := core.upstream.responses, core.upstream.compact
	core.upstream.mu.Unlock()
	if traffic.webSocketRequests.Load() == 0 || responses != 2 || compact != 1 {
		t.Fatalf("installed Codex cross-transport requests = WebSocket %d responses %d compact %d, want positive/2/1", traffic.webSocketRequests.Load(), responses, compact)
	}
}

func TestCodexInstalledRescuePassesThroughCurrentClient(t *testing.T) {
	if os.Getenv("CQ_RUN_CODEX_TASK_AFFINITY_ACCEPTANCE") != "1" {
		t.Skip("installed Codex rescue acceptance requires explicit opt-in")
	}
	clientPath, err := resolveCodexAcceptanceClientExecutable()
	if err != nil {
		t.Fatalf("resolve installed Codex client: %v", err)
	}
	clientProof, err := captureCodexInstalledExecutable(clientPath)
	if err != nil {
		t.Fatalf("capture installed Codex client: %v", err)
	}
	localToken, err := newCodexInstalledHTTPValidationToken()
	if err != nil {
		t.Fatal(err)
	}
	upstreamToken, err := newCodexInstalledHTTPValidationToken()
	if err != nil {
		t.Fatal(err)
	}
	workerHandler := http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		http.Error(writer, "normal worker used during rescue", http.StatusInternalServerError)
	})
	listener, supervisor := newCodexRuntimeSupervisorAcceptanceServer(t, workerHandler, localToken)

	var upstreamMu sync.Mutex
	upstreamModels := 0
	upstreamResponses := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Header.Get("Authorization") != "Bearer "+upstreamToken {
			http.Error(writer, "unexpected authentication", http.StatusUnauthorized)
			return
		}
		upstreamMu.Lock()
		defer upstreamMu.Unlock()
		switch {
		case request.Method == http.MethodGet && request.URL.Path == "/backend-api/codex/models":
			upstreamModels++
			writer.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(writer, `{"models":[]}`)
		case request.Method == http.MethodPost && request.URL.Path == "/backend-api/codex/responses":
			upstreamResponses++
			writer.Header().Set("Content-Type", "text/event-stream")
			writer.Header()["X-Codex-Secondary-Reset-At"] = []string{""}
			_, _ = io.WriteString(writer, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"rescue-validation-response\"}}\n\n")
			_, _ = io.WriteString(writer, "event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"message\",\"role\":\"assistant\",\"id\":\"rescue-validation-message\",\"content\":[{\"type\":\"output_text\",\"text\":\"PONG\"}]}}\n\n")
			_, _ = io.WriteString(writer, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"rescue-validation-response\",\"end_turn\":true,\"usage\":{\"input_tokens\":0,\"output_tokens\":0,\"total_tokens\":0}}}\n\n")
		default:
			http.NotFound(writer, request)
		}
	}))
	t.Cleanup(upstream.Close)
	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	origin, err := url.Parse("https://chatgpt.com/backend-api/codex")
	if err != nil {
		t.Fatal(err)
	}
	relay := &RescueRelay{
		Transport: &codexRescueAcceptanceTransport{target: target, inner: http.DefaultTransport},
		Origin:    origin,
	}
	if err := supervisor.ConfigureRescue(context.Background(), relay, &runtimeEvidenceTestStore{}); err != nil {
		t.Fatal(err)
	}
	enter, err := http.NewRequest(http.MethodPost, listener.URL+RuntimeRescueEnterPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	enter.Header.Set("Authorization", "Bearer "+localToken)
	enterResponse, err := http.DefaultClient.Do(enter)
	if err != nil {
		t.Fatal(err)
	}
	_ = enterResponse.Body.Close()
	if enterResponse.StatusCode != http.StatusOK {
		t.Fatalf("enter rescue = %d mode %q", enterResponse.StatusCode, supervisor.TrafficMode())
	}
	waitForRuntimeMode(t, supervisor, TrafficModeRescue)

	isolation := newCodexTaskAffinityAcceptanceIsolation(t, upstreamToken)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	if err := runCodexTaskAffinityAcceptanceTurn(ctx, codexTaskAffinityAcceptanceRunner{}, clientProof, listener.URL, isolation, false, "PONG"); err != nil {
		t.Fatalf("Codex rescue turn: %v", err)
	}
	upstreamMu.Lock()
	models := upstreamModels
	responses := upstreamResponses
	upstreamMu.Unlock()
	if models == 0 || responses != 1 {
		t.Fatalf("rescue upstream calls = models %d responses %d", models, responses)
	}
}

func TestCodexInstalledRescueTaskResumesInNormal(t *testing.T) {
	if os.Getenv("CQ_RUN_CODEX_TASK_AFFINITY_ACCEPTANCE") != "1" {
		t.Skip("installed Codex rescue handoff acceptance requires explicit opt-in")
	}
	clientPath, err := resolveCodexAcceptanceClientExecutable()
	if err != nil {
		t.Fatalf("resolve installed Codex client: %v", err)
	}
	clientProof, err := captureCodexInstalledExecutable(clientPath)
	if err != nil {
		t.Fatalf("capture installed Codex client: %v", err)
	}
	core, err := newCodexInstalledHTTPValidationRuntimeCore(context.Background())
	if err != nil {
		t.Fatalf("open authoritative validation runtime: %v", err)
	}
	t.Cleanup(func() {
		if err := core.close(); err != nil {
			t.Errorf("close authoritative validation runtime: %v", err)
		}
	})
	controlToken, err := newCodexInstalledHTTPValidationToken()
	if err != nil {
		t.Fatal(err)
	}
	const callerToken = "validation-token-a"
	server := &Server{
		Config: &Config{
			LocalToken:     controlToken,
			ClaudeUpstream: "http://" + core.upstream.address,
			CodexUpstream:  "http://" + core.upstream.address,
		},
		CodexRouting: &CodexRoutingRuntime{
			HTTP: CodexModeStatus{Configured: CodexRoutingEnforce, Effective: CodexRoutingEnforce, ModeEpoch: 1, AuthoritativeEpoch: 1},
		},
		CodexNativeHTTP: core.nativeHTTPHandler(),
		Catalog:         modelregistry.NewCatalog(modelregistry.Snapshot{}),
	}
	handler, err := server.RuntimeHandler()
	if err != nil {
		t.Fatalf("construct candidate runtime handler: %v", err)
	}
	listener, supervisor := newCodexRuntimeSupervisorAcceptanceServerWithCredentials(t, handler, []NormalCallerCredentialV1{
		{Domain: NormalCallerLocal, Bearer: controlToken, SubjectID: "validation-local"},
		{Domain: NormalCallerCodex, Bearer: callerToken, SubjectID: string(codexInstalledHTTPValidationAccountA) + "\x00validation-candidate-a\x00validation-revision-1"},
	})
	target, err := url.Parse("http://" + core.upstream.address)
	if err != nil {
		t.Fatal(err)
	}
	origin, err := url.Parse("https://chatgpt.com/backend-api/codex")
	if err != nil {
		t.Fatal(err)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	if err := supervisor.ConfigureRescue(context.Background(), &RescueRelay{
		Transport: &codexRescueValidationTransport{
			codexRescueAcceptanceTransport: codexRescueAcceptanceTransport{target: target, inner: transport},
		},
		Origin: origin,
	}, &runtimeEvidenceTestStore{}); err != nil {
		t.Fatal(err)
	}
	rescueControlRequest(t, listener.URL, RuntimeRescueEnterPath, controlToken)
	waitForRuntimeMode(t, supervisor, TrafficModeRescue)

	isolation := newCodexTaskAffinityAcceptanceIsolation(t, callerToken)
	runner := codexTaskAffinityAcceptanceRunner{}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	if err := runCodexTaskAffinityAcceptanceTurn(ctx, runner, clientProof, listener.URL, isolation, false, "PONG"); err != nil {
		t.Fatalf("Codex rescue turn: %v", err)
	}
	rescueControlRequest(t, listener.URL, RuntimeRescueExitPath, controlToken)
	waitForRuntimeMode(t, supervisor, TrafficModeNormal)
	if err := runCodexTaskAffinityAcceptanceTurn(ctx, runner, clientProof, listener.URL, isolation, true, "PONG"); err != nil {
		t.Fatalf("Codex normal resume after rescue: %v", err)
	}
}

func rescueControlRequest(t *testing.T, baseURL, path, token string) {
	t.Helper()
	request, err := http.NewRequest(http.MethodPost, baseURL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("rescue control %s = %d", path, response.StatusCode)
	}
}

func TestCodexInstalledRescuePassesThroughLiveUpstream(t *testing.T) {
	if os.Getenv("CQ_RUN_CODEX_LIVE_UPSTREAM_ACCEPTANCE") != "1" {
		t.Skip("live Codex rescue acceptance requires explicit opt-in")
	}
	authPath := os.Getenv("CQ_CODEX_LIVE_AUTH_FILE")
	if !filepath.IsAbs(authPath) {
		t.Fatal("live Codex auth file must be absolute")
	}
	auth, err := os.ReadFile(authPath)
	if err != nil || len(auth) == 0 || len(auth) > 1<<20 || !json.Valid(auth) {
		t.Fatal("live Codex auth file is unavailable or invalid")
	}
	defer clearBytes(auth)
	clientPath, err := resolveCodexAcceptanceClientExecutable()
	if err != nil {
		t.Fatalf("resolve installed Codex client: %v", err)
	}
	clientProof, err := captureCodexInstalledExecutable(clientPath)
	if err != nil {
		t.Fatalf("capture installed Codex client: %v", err)
	}
	localToken, err := newCodexInstalledHTTPValidationToken()
	if err != nil {
		t.Fatal(err)
	}
	workerHandler := http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		http.Error(writer, "normal worker used during rescue", http.StatusInternalServerError)
	})
	listener, supervisor := newCodexRuntimeSupervisorAcceptanceServer(t, workerHandler, localToken)
	origin, err := url.Parse("https://chatgpt.com/backend-api/codex")
	if err != nil {
		t.Fatal(err)
	}
	egress := newCodexLiveAcceptanceEgress(t)
	relay := &RescueRelay{
		Transport: egress.http,
		Origin:    origin,
	}
	if err := supervisor.ConfigureRescue(context.Background(), relay, &runtimeEvidenceTestStore{}); err != nil {
		t.Fatal(err)
	}
	enter, err := http.NewRequest(http.MethodPost, listener.URL+RuntimeRescueEnterPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	enter.Header.Set("Authorization", "Bearer "+localToken)
	enterResponse, err := http.DefaultClient.Do(enter)
	if err != nil {
		t.Fatal(err)
	}
	_ = enterResponse.Body.Close()
	if enterResponse.StatusCode != http.StatusOK {
		t.Fatalf("enter rescue = %d mode %q", enterResponse.StatusCode, supervisor.TrafficMode())
	}
	waitForRuntimeMode(t, supervisor, TrafficModeRescue)

	isolation := newCodexLiveAcceptanceIsolation(t, localToken)
	isolationAuth := filepath.Join(isolation.codexHome, "auth.json")
	if err := os.WriteFile(isolationAuth, auth, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.WriteFile(isolationAuth, nil, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Errorf("clear isolated live Codex auth: %v", err)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	if err := runCodexTaskAffinityAcceptanceTurnForTransport(ctx, codexTaskAffinityAcceptanceRunner{}, clientProof, listener.URL, isolation, false, true, "PONG"); err != nil {
		t.Fatalf("live Codex rescue turn: %v", err)
	}
}

func TestCodexInstalledNormalPassesThroughLiveUpstream(t *testing.T) {
	if os.Getenv("CQ_RUN_CODEX_LIVE_UPSTREAM_ACCEPTANCE") != "1" {
		t.Skip("live Codex normal acceptance requires explicit opt-in")
	}
	authPath := os.Getenv("CQ_CODEX_LIVE_AUTH_FILE")
	credential, err := readCodexLiveAcceptanceCredential(authPath)
	if err != nil {
		t.Fatal(err)
	}
	clientPath, err := resolveCodexAcceptanceClientExecutable()
	if err != nil {
		t.Fatalf("resolve installed Codex client: %v", err)
	}
	clientProof, err := captureCodexInstalledExecutable(clientPath)
	if err != nil {
		t.Fatalf("capture installed Codex client: %v", err)
	}
	listener, supervisor, traffic := newCodexLiveNormalAcceptanceServer(t, credential)
	if listener.URL == "http://127.0.0.1:19280" || supervisor.TrafficMode() != TrafficModeNormal || !supervisor.AdmissionReady() {
		t.Fatal("live Codex normal acceptance did not use isolated normal proxy")
	}

	isolation := newCodexLiveAcceptanceIsolation(t, credential.localToken)
	runner := codexTaskAffinityAcceptanceRunner{}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	for _, turn := range []struct {
		resume    bool
		webSocket bool
		output    string
	}{
		{webSocket: true, output: "LIVE-WS-PONG"},
		{resume: true, webSocket: true, output: "LIVE-WS-RESUME-PONG"},
		{resume: true, output: "LIVE-HTTP-PONG"},
	} {
		if err := runCodexTaskAffinityAcceptanceTurnForTransport(ctx, runner, clientProof, listener.URL, isolation, turn.resume, turn.webSocket, turn.output); err != nil {
			t.Fatalf("live Codex normal turn %s: %v", turn.output, err)
		}
	}
	for _, webSocket := range []bool{true, false} {
		beforeWebSockets, beforeResponses, beforeCompactions := traffic.snapshot()
		appServerIsolation := newCodexTaskAffinityAcceptanceIsolation(t, credential.localToken)
		if err := runCodexAppServerContinuityAcceptance(ctx, clientProof, listener.URL, appServerIsolation, webSocket); err != nil {
			t.Fatalf("live Codex normal app-server continuity (websocket=%t): %v", webSocket, err)
		}
		afterWebSockets, afterResponses, afterCompactions := traffic.snapshot()
		webSocketDelta := afterWebSockets - beforeWebSockets
		responseDelta := afterResponses - beforeResponses
		compactionDelta := afterCompactions - beforeCompactions
		if webSocket {
			if webSocketDelta != 1 || responseDelta != 0 || compactionDelta != 0 {
				t.Fatalf("live Codex app-server websocket traffic = %d handshakes/%d HTTP responses/%d HTTP compactions, want 1/0/0", webSocketDelta, responseDelta, compactionDelta)
			}
		} else if webSocketDelta != 0 || responseDelta < 3 {
			t.Fatalf("live Codex app-server HTTP traffic = %d handshakes/%d responses, want 0/at least 3", webSocketDelta, responseDelta)
		}
		if !webSocket && compactionDelta < 1 {
			t.Fatalf("live Codex app-server compaction traffic = %d, want positive", compactionDelta)
		}
	}
	if supervisor.TrafficMode() != TrafficModeNormal || !supervisor.AdmissionReady() {
		t.Fatal("live Codex normal acceptance lost candidate worker")
	}
	webSockets, responses, compactions := traffic.snapshot()
	if webSockets < 3 || responses < 3 || compactions < 1 {
		t.Fatalf("live Codex normal traffic = websocket %d responses %d compactions %d, want at least 3/3/1", webSockets, responses, compactions)
	}
}

func TestCodexInstalledNormalContinuesAfterLiveToolCall(t *testing.T) {
	if os.Getenv("CQ_RUN_CODEX_LIVE_UPSTREAM_ACCEPTANCE") != "1" {
		t.Skip("live Codex normal tool continuation acceptance requires explicit opt-in")
	}
	authPath := os.Getenv("CQ_CODEX_LIVE_AUTH_FILE")
	credential, err := readCodexLiveAcceptanceCredential(authPath)
	if err != nil {
		t.Fatal(err)
	}
	auth, err := os.ReadFile(authPath)
	if err != nil || len(auth) == 0 || len(auth) > 1<<20 || !json.Valid(auth) {
		t.Fatal("live Codex auth file is unavailable or invalid")
	}
	defer clearBytes(auth)
	clientPath, err := resolveCodexAcceptanceClientExecutable()
	if err != nil {
		t.Fatalf("resolve installed Codex client: %v", err)
	}
	clientProof, err := captureCodexInstalledExecutable(clientPath)
	if err != nil {
		t.Fatalf("capture installed Codex client: %v", err)
	}
	listener, supervisor, traffic, inventory, callerRotation := newCodexLiveNormalAcceptanceServerWithInventory(t, credential, []NormalCallerCredentialV1{{
		Domain: NormalCallerCodex, Bearer: credential.material.AccessToken,
		SubjectID:  string(codexLiveNormalAccount) + "\x00live-normal-candidate\x00live-normal-revision",
		ValidUntil: time.Now().Add(10 * time.Minute),
	}})
	if listener.URL == "http://127.0.0.1:19280" || supervisor.TrafficMode() != TrafficModeNormal || !supervisor.AdmissionReady() {
		t.Fatal("live Codex tool acceptance did not use isolated normal proxy")
	}

	isolation := newCodexLiveAcceptanceIsolation(t, credential.material.AccessToken)
	if err := os.WriteFile(filepath.Join(isolation.codexHome, "auth.json"), auth, 0o600); err != nil {
		t.Fatal(err)
	}
	const output = "LIVE-TOOL-PONG"
	messagePath := filepath.Join(isolation.work, "message.txt")
	if err := unix.Mkfifo(messagePath, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	rotationDone := make(chan error, 1)
	go func() {
		for {
			fd, openErr := unix.Open(messagePath, unix.O_WRONLY|unix.O_NONBLOCK, 0)
			if openErr == nil {
				rotationErr := callerRotation.rotate([]NormalCallerCredentialV1{{
					Domain: NormalCallerCodex, Bearer: "live-normal-rotated-bearer",
					SubjectID:  string(codexLiveNormalAccount) + "\x00live-normal-candidate\x00live-normal-revision-after-tool-call",
					ValidUntil: time.Now().Add(10 * time.Minute),
				}})
				inventory.setRevision("live-normal-revision-after-tool-call")
				_, writeErr := unix.Write(fd, []byte(output+"\n"))
				closeErr := unix.Close(fd)
				rotationDone <- errors.Join(rotationErr, writeErr, closeErr)
				return
			}
			if !errors.Is(openErr, unix.ENXIO) {
				rotationDone <- openErr
				return
			}
			select {
			case <-ctx.Done():
				rotationDone <- ctx.Err()
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	}()
	prompt := "Use the shell to read `message.txt`, then reply with only its contents and no other text."
	if err := runCodexTaskAffinityAcceptancePromptForTransport(ctx, codexReadOnlyTaskAffinityAcceptanceRunner{stdin: prompt}, clientProof, listener.URL, isolation, false, true, true, prompt, output); err != nil {
		actual, _ := os.ReadFile(filepath.Join(isolation.root, strings.ToLower(output)+".txt"))
		actual = actual[:min(len(actual), 256)]
		webSockets, responses, compactions := traffic.snapshot()
		t.Fatalf("live Codex tool continuation: %v; bounded output %q; traffic websocket=%d responses=%d compactions=%d", err, strings.TrimSpace(string(actual)), webSockets, responses, compactions)
	}
	if err := <-rotationDone; err != nil {
		t.Fatalf("rotate live Codex credential revision: %v", err)
	}
	if err := runCodexTaskAffinityAcceptanceTurnForTransport(ctx, codexReadOnlyTaskAffinityAcceptanceRunner{}, clientProof, listener.URL, isolation, true, false, "LIVE-ROTATED-CALLER-PONG"); err != nil {
		t.Fatalf("live Codex HTTP resume after caller rotation: %v", err)
	}
	if supervisor.TrafficMode() != TrafficModeNormal || !supervisor.AdmissionReady() {
		t.Fatal("live Codex tool continuation lost candidate worker")
	}
	webSockets, responses, compactions := traffic.snapshot()
	if webSockets != 1 || responses != 1 || compactions != 0 {
		t.Fatalf("live Codex tool traffic = websocket %d responses %d compactions %d, want 1/1/0", webSockets, responses, compactions)
	}
}

func TestCodexInstalledLiveRescueTaskResumesInNormal(t *testing.T) {
	if os.Getenv("CQ_RUN_CODEX_LIVE_UPSTREAM_ACCEPTANCE") != "1" {
		t.Skip("live Codex rescue handoff acceptance requires explicit opt-in")
	}
	authPath := os.Getenv("CQ_CODEX_LIVE_AUTH_FILE")
	credential, err := readCodexLiveAcceptanceCredential(authPath)
	if err != nil {
		t.Fatal(err)
	}
	auth, err := os.ReadFile(authPath)
	if err != nil || len(auth) == 0 || len(auth) > 1<<20 || !json.Valid(auth) {
		t.Fatal("live Codex auth file is unavailable or invalid")
	}
	defer clearBytes(auth)
	clientPath, err := resolveCodexAcceptanceClientExecutable()
	if err != nil {
		t.Fatalf("resolve installed Codex client: %v", err)
	}
	clientProof, err := captureCodexInstalledExecutable(clientPath)
	if err != nil {
		t.Fatalf("capture installed Codex client: %v", err)
	}
	now := time.Now()
	listener, supervisor, _ := newCodexLiveNormalAcceptanceServerWithCallers(t, credential, []NormalCallerCredentialV1{
		{Domain: NormalCallerLocal, Bearer: credential.localToken, SubjectID: "live-control"},
		{
			Domain: NormalCallerCodex, Bearer: credential.material.AccessToken,
			SubjectID:  string(codexLiveNormalAccount) + "\x00live-normal-candidate\x00live-normal-revision",
			ValidUntil: now.Add(10 * time.Minute),
		},
	})
	origin, err := url.Parse("https://chatgpt.com/backend-api/codex")
	if err != nil {
		t.Fatal(err)
	}
	egress := newCodexLiveAcceptanceEgress(t)
	if err := supervisor.ConfigureRescue(context.Background(), &RescueRelay{Transport: egress.http, Origin: origin}, &runtimeEvidenceTestStore{}); err != nil {
		t.Fatal(err)
	}
	rescueControlRequest(t, listener.URL, RuntimeRescueEnterPath, credential.localToken)
	waitForRuntimeMode(t, supervisor, TrafficModeRescue)

	isolation := newCodexLiveAcceptanceIsolation(t, credential.material.AccessToken)
	isolationAuth := filepath.Join(isolation.codexHome, "auth.json")
	if err := os.WriteFile(isolationAuth, auth, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	runner := codexTaskAffinityAcceptanceRunner{}
	if err := runCodexTaskAffinityAcceptanceTurn(ctx, runner, clientProof, listener.URL, isolation, false, "LIVE-RESCUE-PONG"); err != nil {
		t.Fatalf("live Codex rescue turn: %v", err)
	}
	rescueControlRequest(t, listener.URL, RuntimeRescueExitPath, credential.localToken)
	waitForRuntimeMode(t, supervisor, TrafficModeNormal)
	if err := runCodexTaskAffinityAcceptanceTurn(ctx, runner, clientProof, listener.URL, isolation, true, "LIVE-NORMAL-PONG"); err != nil {
		t.Fatalf("live Codex normal resume after rescue: %v", err)
	}
}

type codexRescueAcceptanceTransport struct {
	target *url.URL
	inner  http.RoundTripper
}

type codexRescueValidationTransport struct {
	codexRescueAcceptanceTransport
}

func (transport *codexRescueValidationTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	clone := request.Clone(request.Context())
	clone.URL = new(url.URL)
	*clone.URL = *request.URL
	clone.URL.Path = strings.TrimPrefix(clone.URL.Path, "/backend-api/codex")
	clone.Header.Set("ChatGPT-Account-ID", "validation-upstream-a")
	return transport.codexRescueAcceptanceTransport.RoundTrip(clone)
}

func (transport *codexRescueAcceptanceTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	clone := request.Clone(request.Context())
	clone.URL = new(url.URL)
	*clone.URL = *request.URL
	clone.URL.Scheme = transport.target.Scheme
	clone.URL.Host = transport.target.Host
	clone.Host = transport.target.Host
	return transport.inner.RoundTrip(clone)
}

func TestCodexInstalledTaskAffinityUsesHardLimitOnlyFailover(t *testing.T) {
	if os.Getenv("CQ_RUN_CODEX_TASK_AFFINITY_ACCEPTANCE") != "1" {
		t.Skip("installed Codex task-affinity acceptance requires explicit opt-in")
	}
	clientPath, err := resolveCodexAcceptanceClientExecutable()
	if err != nil {
		t.Fatalf("resolve installed Codex client: %v", err)
	}
	clientProof, err := captureCodexInstalledExecutable(clientPath)
	if err != nil {
		t.Fatalf("capture installed Codex client: %v", err)
	}
	core, err := newCodexInstalledHTTPValidationRuntimeCore(context.Background())
	if err != nil {
		t.Fatalf("open authoritative validation runtime: %v", err)
	}
	t.Cleanup(func() {
		if err := core.close(); err != nil {
			t.Errorf("close authoritative validation runtime: %v", err)
		}
	})
	localToken, err := newCodexInstalledHTTPValidationToken()
	if err != nil {
		t.Fatal(err)
	}
	server := &Server{
		Config: &Config{
			LocalToken:     localToken,
			ClaudeUpstream: "http://" + core.upstream.address,
			CodexUpstream:  "http://" + core.upstream.address,
		},
		CodexNativeHTTP: core.nativeHTTPHandler(),
		Catalog:         modelregistry.NewCatalog(modelregistry.Snapshot{}),
	}
	handler, err := server.handler()
	if err != nil {
		t.Fatalf("construct candidate handler: %v", err)
	}
	listener := httptest.NewServer(handler)
	t.Cleanup(listener.Close)

	isolation := newCodexTaskAffinityAcceptanceIsolation(t, localToken)
	runner := codexTaskAffinityAcceptanceRunner{}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	if err := runCodexTaskAffinityAcceptanceTurn(ctx, runner, clientProof, listener.URL, isolation, false, "PONG"); err != nil {
		t.Fatalf("first Codex task turn: %v", err)
	}
	if err := core.upstream.armNextNewTurnHardReplay(); err != nil {
		t.Fatalf("arm hard-limit replay: %v", err)
	}
	if err := runCodexTaskAffinityAcceptanceTurn(ctx, runner, clientProof, listener.URL, isolation, true, "PONG"); err != nil {
		t.Fatalf("second Codex task turn: %v", err)
	}
	if err := runCodexTaskAffinityAcceptanceTurn(ctx, runner, clientProof, listener.URL, isolation, true, "PONG"); err != nil {
		t.Fatalf("third Codex task turn: %v", err)
	}

	routes := core.upstream.routeHistory()
	if len(routes) != 4 {
		t.Fatalf("upstream route count = %d, want 4", len(routes))
	}
	if routes[0].AccountID != "validation-upstream-a" || routes[0].Status != 200 ||
		routes[1].AccountID != "validation-upstream-a" || routes[1].Status != 429 ||
		routes[2].AccountID != "validation-upstream-b" || routes[2].Status != 200 ||
		routes[3].AccountID != "validation-upstream-b" || routes[3].Status != 200 {
		t.Fatal("upstream route sequence did not match A/200 A/429 B/200 B/200")
	}
	sessions := []string{routes[0].Metadata.SessionID, routes[1].Metadata.SessionID, routes[2].Metadata.SessionID, routes[3].Metadata.SessionID}
	threads := []string{routes[0].Metadata.ThreadID, routes[1].Metadata.ThreadID, routes[2].Metadata.ThreadID, routes[3].Metadata.ThreadID}
	if !allCodexTaskAffinityValuesEqual(sessions) || !allCodexTaskAffinityValuesEqual(threads) {
		t.Fatal("resumed task session or thread identity changed")
	}
	turns := []string{routes[0].Metadata.TurnID, routes[1].Metadata.TurnID, routes[2].Metadata.TurnID, routes[3].Metadata.TurnID}
	if turns[0] == turns[1] || turns[1] != turns[2] || turns[2] == turns[3] {
		t.Fatal("turn identity sequence did not preserve failover retry identity")
	}
}

type codexTaskAffinityAcceptanceRunner struct{}

func resolveCodexAcceptanceClientExecutable() (string, error) {
	path := os.Getenv("CQ_CODEX_ACCEPTANCE_EXECUTABLE")
	if path == "" {
		return resolveCodexInstalledClientExecutable()
	}
	if !filepath.IsAbs(path) {
		return "", errors.New("Codex acceptance executable must be absolute")
	}
	return path, nil
}

func (runner codexTaskAffinityAcceptanceRunner) Run(ctx context.Context, command codexAcceptanceCommand) ([]byte, error) {
	if command.executable == "" || !command.expectedExecutable.valid() || !command.loopbackOnly {
		return nil, errors.New("Codex task-affinity runner unavailable")
	}
	if runtime.GOOS == "linux" {
		return (osCodexAcceptanceRunner{}).Run(ctx, command)
	}
	if runtime.GOOS != "darwin" {
		return nil, errors.New("Codex task-affinity runner unavailable")
	}
	before, err := captureCodexInstalledExecutable(command.executable)
	if err != nil || before != command.expectedExecutable {
		return nil, errors.New("Codex task-affinity executable changed")
	}
	profile, err := codexAcceptanceSandboxProfile(command)
	if err != nil {
		return nil, errors.New("Codex task-affinity sandbox unavailable")
	}
	arguments := append([]string{"-p", profile, command.executable}, command.args...)
	child := exec.CommandContext(ctx, "/usr/bin/sandbox-exec", arguments...)
	child.Env = append([]string(nil), command.env...)
	child.Dir = command.dir
	child.Stdin = strings.NewReader("")
	child.Stdout = io.Discard
	stderr := &codexAcceptanceDiagnosticBuffer{}
	child.Stderr = stderr
	child.WaitDelay = 2 * time.Second
	if err := child.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, errors.New("Codex task-affinity command timed out")
		}
		diagnostic := sanitiseCodexAcceptanceDiagnostic(string(stderr.data))
		if diagnostic == "" {
			return nil, fmt.Errorf("Codex task-affinity command failed: %w", err)
		}
		return nil, fmt.Errorf("Codex task-affinity command failed: %w: %s", err, diagnostic)
	}
	after, err := captureCodexInstalledExecutable(command.executable)
	if err != nil || after != command.expectedExecutable {
		return nil, errors.New("Codex task-affinity executable changed")
	}
	return append([]byte(nil), stderr.data...), nil
}

type codexReadOnlyTaskAffinityAcceptanceRunner struct {
	stdin string
}

func (runner codexReadOnlyTaskAffinityAcceptanceRunner) Run(ctx context.Context, command codexAcceptanceCommand) ([]byte, error) {
	if command.executable == "" || !command.expectedExecutable.valid() || !command.loopbackOnly {
		return nil, errors.New("Codex read-only task-affinity runner unavailable")
	}
	if _, err := codexAcceptanceSandboxLoopbackAddress(command.endpoint); err != nil {
		return nil, errors.New("Codex read-only task-affinity endpoint unavailable")
	}
	before, err := captureCodexInstalledExecutable(command.executable)
	if err != nil || before != command.expectedExecutable {
		return nil, errors.New("Codex task-affinity executable changed")
	}
	child := exec.CommandContext(ctx, command.executable, command.args...)
	child.Env = append([]string(nil), command.env...)
	child.Dir = command.dir
	child.Stdin = strings.NewReader(runner.stdin)
	stdout := &codexAcceptanceDiagnosticBuffer{}
	child.Stdout = stdout
	stderr := &codexAcceptanceDiagnosticBuffer{}
	child.Stderr = stderr
	child.WaitDelay = 2 * time.Second
	if err := child.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, errors.New("Codex task-affinity command timed out")
		}
		diagnostic := sanitiseCodexAcceptanceDiagnostic(string(codexAcceptanceCombinedOutput(stdout.data, stderr.data)))
		if diagnostic == "" {
			return nil, fmt.Errorf("Codex task-affinity command failed: %w", err)
		}
		return nil, fmt.Errorf("Codex task-affinity command failed: %w: %s", err, diagnostic)
	}
	after, err := captureCodexInstalledExecutable(command.executable)
	if err != nil || after != command.expectedExecutable {
		return nil, errors.New("Codex task-affinity executable changed")
	}
	return codexAcceptanceCombinedOutput(stdout.data, stderr.data), nil
}

func codexAcceptanceCombinedOutput(stdout []byte, stderr []byte) []byte {
	output := append([]byte(nil), stdout...)
	if len(output) > 0 && len(stderr) > 0 && output[len(output)-1] != '\n' {
		output = append(output, '\n')
	}
	return append(output, stderr...)
}

func runCodexCompactionAcceptanceTurn(
	ctx context.Context,
	runner codexAcceptanceRunner,
	client codexInstalledExecutableProof,
	baseURL string,
	isolation codexTaskAffinityAcceptanceIsolation,
	resume bool,
	prompt string,
	output string,
) error {
	outputPath := filepath.Join(isolation.root, "compaction-"+strings.ToLower(output)+".txt")
	args := codexAcceptanceExecArguments(baseURL, isolation.work, outputPath)
	args = slices.DeleteFunc(args, func(value string) bool { return value == "--ephemeral" })
	args = slices.Insert(args, len(args)-1,
		"-c", "model_context_window=4096",
		"-c", "model_auto_compact_token_limit=2048",
	)
	args[len(args)-1] = prompt
	if resume {
		args = slices.Insert(args, 1, "resume", "--last")
		args = removeCodexTaskAffinityUnsupportedResumeArguments(args)
	}
	environment := append(codexAcceptanceBaseEnvironment(isolation.home, isolation.codexHome, isolation.tmp, isolation.cache, isolation.config),
		"XDG_DATA_HOME="+isolation.data,
		"OPENAI_BASE_URL="+baseURL,
		"NO_PROXY=127.0.0.1,localhost",
		"no_proxy=127.0.0.1,localhost",
	)
	_, err := runner.Run(ctx, codexAcceptanceCommand{
		executable:         client.path,
		expectedExecutable: client,
		args:               args,
		env:                environment,
		dir:                isolation.work,
		endpoint:           baseURL + legacyCodexResponsesPath,
		outputPath:         outputPath,
		sandboxWriteRoot:   isolation.root,
		loopbackOnly:       true,
	})
	if err != nil {
		return err
	}
	result, err := os.ReadFile(outputPath)
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(result)) != output {
		return errors.New("Codex compaction output mismatch")
	}
	return nil
}

func allCodexTaskAffinityValuesEqual(values []string) bool {
	return len(values) > 0 && values[0] != "" && slices.Equal(values, slices.Repeat([]string{values[0]}, len(values)))
}
