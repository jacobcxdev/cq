package proxy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/fsutil"
	codex "github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/testutil"
)

type sequenceRouteChooser struct {
	mu               sync.Mutex
	choices          []RouteChoice
	calls            int
	lastRequirements CodexRouteRequirements
}

type failingReplacementScope struct {
	initial     CodexRequestPlan
	replacement CodexRequestPlan
}

func (scope *failingReplacementScope) Plan(_ context.Context, _ CodexRouteRequirements, _ codex.Revision, exclude ...codex.SelectionExclusion) (CodexRequestPlan, error) {
	if len(exclude) == 0 {
		return scope.initial, nil
	}
	return scope.replacement, nil
}

func (scope *failingReplacementScope) PlanChoice(_ context.Context, choice RouteChoice, _ codex.Revision) (CodexRequestPlan, error) {
	if choice.AccountKey == scope.replacement.Choice.AccountKey {
		return CodexRequestPlan{}, errors.New("replacement plan unavailable")
	}
	return scope.initial, nil
}

func (chooser *sequenceRouteChooser) Choose(_ context.Context, requirements CodexRouteRequirements, excluded ...codex.SelectionExclusion) (RouteChoice, error) {
	chooser.mu.Lock()
	defer chooser.mu.Unlock()
	chooser.calls++
	chooser.lastRequirements = requirements
	blocked := make(map[codex.AccountKey]bool, len(excluded))
	for _, exclusion := range excluded {
		blocked[exclusion.AccountKey] = true
	}
	for _, choice := range chooser.choices {
		if !blocked[choice.AccountKey] {
			chooser.choices = append(chooser.choices[1:], choice)
			return cloneRouteChoice(choice), nil
		}
	}
	return RouteChoice{}, errors.New("no route")
}

type enforcementExecutor struct {
	mu       sync.Mutex
	results  map[codex.AccountKey][]attemptResult
	accounts []codex.AccountKey
	bodies   [][]byte
	headers  []http.Header
}

func (executor *enforcementExecutor) Do(_ context.Context, choice RouteChoice, _ CandidateAttempt, request *http.Request) (*http.Response, error) {
	body, err := request.GetBody()
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(body)
	_ = body.Close()
	if err != nil {
		return nil, err
	}
	executor.mu.Lock()
	defer executor.mu.Unlock()
	executor.accounts = append(executor.accounts, choice.AccountKey)
	executor.bodies = append(executor.bodies, data)
	executor.headers = append(executor.headers, request.Header.Clone())
	queue := executor.results[choice.AccountKey]
	if len(queue) == 0 {
		return nil, errors.New("unexpected enforcement attempt")
	}
	result := queue[0]
	executor.results[choice.AccountKey] = queue[1:]
	if result.err != nil {
		return nil, result.err
	}
	header := result.header.Clone()
	if header == nil {
		header = make(http.Header)
	}
	return &http.Response{StatusCode: result.status, Header: header, Body: io.NopCloser(bytes.NewBufferString(result.body))}, nil
}

func TestCodexHTTPEnforcerPinsRepeatedSamplingAndSupersedesAtNextTurn(t *testing.T) {
	chooser := &sequenceRouteChooser{choices: []RouteChoice{{AccountKey: "one"}, {AccountKey: "two"}}}
	executor := &enforcementExecutor{results: map[codex.AccountKey][]attemptResult{
		"one": {{status: http.StatusOK, body: completedSSE("response-one")}, {status: http.StatusOK, body: completedSSE("response-two")}},
		"two": {{status: http.StatusOK, body: completedSSE("response-three")}},
	}}
	enforcer := testHTTPEnforcer(t, chooser, executor, fsutil.NewMemFS())

	first := strongHTTPProtocolRequest(t, "thread", "turn-one", CodexRequestTurn, "")
	for range 2 {
		response, choice, _, err := enforcer.Do(context.Background(), CodexRouteRequirements{RequestedModel: "gpt-5.4"}, first, protocolHTTPRequest(first))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		if choice.AccountKey != "one" {
			t.Fatalf("repeated choice = %q", choice.AccountKey)
		}
	}
	second := strongHTTPProtocolRequest(t, "thread", "turn-two", CodexRequestTurn, "")
	response, choice, _, err := enforcer.Do(context.Background(), CodexRouteRequirements{RequestedModel: "gpt-5.4"}, second, protocolHTTPRequest(second))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	if choice.AccountKey != "two" || chooser.calls != 2 {
		t.Fatalf("next choice=%q chooser calls=%d", choice.AccountKey, chooser.calls)
	}
	if _, err := enforcer.Leases.Acquire(context.Background(), NewCodexLeaseKey(first.Metadata.Metadata), func(context.Context) (codex.AccountKey, error) { return "one", nil }); !errors.Is(err, ErrCodexStaleTurn) {
		t.Fatalf("stale turn error = %v", err)
	}
}

func TestCodexHTTPEnforcerFailoverEndsAtAdmission(t *testing.T) {
	chooser := &sequenceRouteChooser{choices: []RouteChoice{{AccountKey: "one"}, {AccountKey: "two"}}}
	executor := &enforcementExecutor{results: map[codex.AccountKey][]attemptResult{
		"one": {{status: http.StatusUnauthorized}},
		"two": {{status: http.StatusOK, body: completedSSE("response")}, {status: http.StatusTooManyRequests, body: `{"error":{"type":"insufficient_quota"}}`}},
	}}
	enforcer := testHTTPEnforcer(t, chooser, executor, fsutil.NewMemFS())
	request := strongHTTPProtocolRequest(t, "thread", "turn", CodexRequestTurn, "")
	response, choice, _, err := enforcer.Do(context.Background(), CodexRouteRequirements{RequestedModel: "gpt-5.4"}, request, protocolHTTPRequest(request))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	if choice.AccountKey != "two" {
		t.Fatalf("admitted choice = %q", choice.AccountKey)
	}
	response, choice, _, err = enforcer.Do(context.Background(), CodexRouteRequirements{RequestedModel: "gpt-5.4"}, request, protocolHTTPRequest(request))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusTooManyRequests || choice.AccountKey != "two" {
		t.Fatalf("post-admission status=%d choice=%q", response.StatusCode, choice.AccountKey)
	}
	if got := executor.accounts; len(got) != 3 || got[0] != "one" || got[1] != "two" || got[2] != "two" {
		t.Fatalf("attempt accounts = %v", got)
	}
}

func TestCodexHTTPEnforcerReturnsRejectedResponseWhenReplacementCannotDispatch(t *testing.T) {
	initial := requestPlan("one", "first")
	replacement := requestPlan("two", "second")
	header := make(http.Header)
	header.Add("X-Upstream-Value", "one")
	header.Add("X-Upstream-Value", "two")
	body := &trackingReadCloser{Reader: bytes.NewBufferString("upstream auth body")}
	want := &http.Response{StatusCode: http.StatusUnauthorized, Header: header, Body: body}
	router := &CodexRequestRouter{
		Scope: &failingReplacementScope{initial: initial, replacement: replacement},
		Executor: &queuedAttemptExecutor{results: map[codex.CandidateID][]attemptResult{
			"first": {{resp: want}},
		}},
	}
	store := openTestCodexLeaseStore(t, fsutil.NewMemFS())
	enforcer, err := NewCodexHTTPEnforcer(router, 7, store)
	if err != nil {
		t.Fatal(err)
	}
	request := strongHTTPProtocolRequest(t, "thread", "turn", CodexRequestTurn, "")
	key := NewCodexLeaseKey(request.Metadata.Metadata)
	if _, err := enforcer.Leases.AcquireRoute(context.Background(), key, func(context.Context) (RouteChoice, error) {
		return initial.Choice, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := enforcer.Leases.ReleaseRouting(key); err != nil {
		t.Fatal(err)
	}

	response, _, _, err := enforcer.Do(context.Background(), CodexRouteRequirements{RequestedModel: request.Model}, request, protocolHTTPRequest(request))
	if err != nil {
		t.Fatal(err)
	}
	if response != want || body.closed {
		t.Fatalf("response=%p want=%p closed=%v", response, want, body.closed)
	}
	if got := response.Header.Values("X-Upstream-Value"); !slices.Equal(got, []string{"one", "two"}) {
		t.Fatalf("headers = %v", got)
	}
	data, readErr := io.ReadAll(response.Body)
	if readErr != nil || string(data) != "upstream auth body" {
		t.Fatalf("body=%q error=%v", data, readErr)
	}
	_ = response.Body.Close()
}

func TestCodexHTTPEnforcerKeepsParallelLanesIndependent(t *testing.T) {
	chooser := &sequenceRouteChooser{choices: []RouteChoice{{AccountKey: "one"}, {AccountKey: "two"}}}
	executor := &enforcementExecutor{results: map[codex.AccountKey][]attemptResult{
		"one": {{status: http.StatusOK, body: completedSSE("one")}},
		"two": {{status: http.StatusOK, body: completedSSE("two")}},
	}}
	enforcer := testHTTPEnforcer(t, chooser, executor, fsutil.NewMemFS())
	for index, thread := range []string{"thread-one", "thread-two"} {
		request := strongHTTPProtocolRequest(t, thread, "turn", CodexRequestTurn, "")
		response, choice, _, err := enforcer.Do(context.Background(), CodexRouteRequirements{RequestedModel: "gpt-5.4"}, request, protocolHTTPRequest(request))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		want := codex.AccountKey([]string{"one", "two"}[index])
		if choice.AccountKey != want {
			t.Fatalf("thread %d choice=%q want=%q", index, choice.AccountKey, want)
		}
	}
}

func TestCodexHTTPEnforcerReplaysEncodedBytesAndFailsClosedOnJournalError(t *testing.T) {
	chooser := &sequenceRouteChooser{choices: []RouteChoice{{AccountKey: "one"}}}
	executor := &enforcementExecutor{results: map[codex.AccountKey][]attemptResult{
		"one": {{status: http.StatusOK, body: completedSSE("response")}},
	}}
	fsys := &failingDurableFS{MemFS: fsutil.NewMemFS()}
	enforcer := testHTTPEnforcer(t, chooser, executor, fsys)
	request := strongHTTPProtocolRequest(t, "thread", "turn", CodexRequestTurn, "")
	upstream := protocolHTTPRequest(request)
	original, _ := io.ReadAll(upstream.Body)
	upstream.Body = io.NopCloser(bytes.NewReader(original))
	fsys.failWrite = true
	response, _, _, err := enforcer.Do(context.Background(), CodexRouteRequirements{RequestedModel: "gpt-5.4"}, request, upstream)
	if err == nil || response != nil {
		t.Fatalf("response=%v error=%v", response, err)
	}
	if len(executor.bodies) != 1 || !bytes.Equal(executor.bodies[0], original) {
		t.Fatal("request bytes changed before dispatch")
	}
}

func TestCodexHTTPEnforcerRejectsUnprovenHTTPContinuation(t *testing.T) {
	chooser := &sequenceRouteChooser{choices: []RouteChoice{{AccountKey: "one"}}}
	executor := &enforcementExecutor{results: map[codex.AccountKey][]attemptResult{}}
	enforcer := testHTTPEnforcer(t, chooser, executor, fsutil.NewMemFS())
	request := strongHTTPProtocolRequest(t, "thread", "turn", CodexRequestTurn, "")
	request.PreviousResponseID = "response-old"
	_, _, _, err := enforcer.Do(context.Background(), CodexRouteRequirements{RequestedModel: "gpt-5.4"}, request, protocolHTTPRequest(request))
	if !errors.Is(err, ErrCodexContinuity) || len(executor.accounts) != 0 {
		t.Fatalf("continuation error=%v attempts=%v", err, executor.accounts)
	}
}

func TestCodexHTTPEnforcerCanaryRecordsContinuityMismatch(t *testing.T) {
	fsys := fsutil.NewMemFS()
	enforcer := testHTTPEnforcer(t, &sequenceRouteChooser{choices: []RouteChoice{{AccountKey: "one"}}}, &enforcementExecutor{results: map[codex.AccountKey][]attemptResult{}}, fsys)
	canary := testCodexCanary(t, fsys)
	enforcer.SetCanary(canary)
	request := strongHTTPProtocolRequest(t, "thread", "turn", CodexRequestTurn, "")
	request.PreviousResponseID = "response-old"

	_, _, _, err := enforcer.Do(context.Background(), CodexRouteRequirements{RequestedModel: request.Model}, request, protocolHTTPRequest(request))
	if !errors.Is(err, ErrCodexContinuity) {
		t.Fatalf("continuity error = %v", err)
	}
	if state := canary.State(); state.KeyedMismatches != 1 {
		t.Fatalf("canary state = %+v", state)
	}
}

func TestCodexHTTPEnforcerCanaryRecordsUnknownLifecycleEvent(t *testing.T) {
	fsys := fsutil.NewMemFS()
	body := "data: {\"type\":\"response.created\",\"response\":{\"id\":\"response\"}}\n\n" +
		"data: {\"type\":\"response.future_event\"}\n\n" +
		"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"response\"}}\n\n"
	executor := &enforcementExecutor{results: map[codex.AccountKey][]attemptResult{"one": {{status: http.StatusOK, body: body}}}}
	enforcer := testHTTPEnforcer(t, &sequenceRouteChooser{choices: []RouteChoice{{AccountKey: "one"}}}, executor, fsys)
	canary := testCodexCanary(t, fsys)
	enforcer.SetCanary(canary)
	request := strongHTTPProtocolRequest(t, "thread", "turn", CodexRequestTurn, "")

	response, _, _, err := enforcer.Do(context.Background(), CodexRouteRequirements{RequestedModel: request.Model}, request, protocolHTTPRequest(request))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	if state := canary.State(); state.UnexplainedLifecycles != 1 {
		t.Fatalf("canary state = %+v", state)
	}
}

func TestLegacyCodexHTTPEnforcerDoesNotTouchCanaryDuringAdmittedStream(t *testing.T) {
	canaryFS := &failingDurableFS{MemFS: fsutil.NewMemFS()}
	canary := testCodexCanary(t, canaryFS)
	canaryFS.failWrite = true
	executor := &enforcementExecutor{results: map[codex.AccountKey][]attemptResult{
		"one": {{status: http.StatusOK, body: completedSSE("response")}},
	}}
	enforcer := testHTTPEnforcer(t, &sequenceRouteChooser{choices: []RouteChoice{{AccountKey: "one"}}}, executor, fsutil.NewMemFS())
	enforcer.SetCanary(canary)
	request := strongHTTPProtocolRequest(t, "thread", "turn", CodexRequestTurn, "")

	response, _, _, err := enforcer.Do(context.Background(), CodexRouteRequirements{RequestedModel: request.Model}, request, protocolHTTPRequest(request))
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if err != nil || !bytes.Contains(data, []byte(`response.completed`)) {
		t.Fatalf("stream data=%q error=%v", data, err)
	}
	if health := enforcer.Observer.Health(); health.CanaryErrors != 0 {
		t.Fatalf("health = %+v", health)
	}
	if state := canary.State(); state.AdmittedTurns != 0 {
		t.Fatalf("legacy enforcer credited canary: %+v", state)
	}
}

func TestLegacyCodexHTTPEnforcerDoesNotCreditCanaryAdmissions(t *testing.T) {
	fsys := fsutil.NewMemFS()
	executor := &enforcementExecutor{results: map[codex.AccountKey][]attemptResult{
		"one": {
			{status: http.StatusOK, body: completedSSE("response-one")},
			{status: http.StatusOK, body: completedSSE("response-two")},
			{status: http.StatusOK, body: completedSSE("response-three")},
		},
	}}
	enforcer := testHTTPEnforcer(t, &sequenceRouteChooser{choices: []RouteChoice{{AccountKey: "one"}}}, executor, fsys)
	canary := testCodexCanary(t, fsys)
	enforcer.SetCanary(canary)
	request := strongHTTPProtocolRequest(t, "thread", "turn", CodexRequestTurn, "")

	for range 2 {
		response, _, _, err := enforcer.Do(context.Background(), CodexRouteRequirements{RequestedModel: request.Model}, request, protocolHTTPRequest(request))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
	}
	next := strongHTTPProtocolRequest(t, "thread", "turn-two", CodexRequestTurn, "")
	response, _, _, err := enforcer.Do(context.Background(), CodexRouteRequirements{RequestedModel: next.Model}, next, protocolHTTPRequest(next))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	if state := canary.State(); state.AdmittedTurns != 0 {
		t.Fatalf("canary state = %+v", state)
	}
}

func TestCodexHTTPEnforcerRestartRehydratesAccountBinding(t *testing.T) {
	fsys := fsutil.NewMemFS()
	request := strongHTTPProtocolRequest(t, "thread", "turn", CodexRequestTurn, "")
	firstExecutor := &enforcementExecutor{results: map[codex.AccountKey][]attemptResult{"one": {{status: http.StatusOK, body: completedSSE("response")}}}}
	first := testHTTPEnforcer(t, &sequenceRouteChooser{choices: []RouteChoice{{AccountKey: "one"}}}, firstExecutor, fsys)
	response, _, _, err := first.Do(context.Background(), CodexRouteRequirements{RequestedModel: "gpt-5.4"}, request, protocolHTTPRequest(request))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()

	secondExecutor := &enforcementExecutor{results: map[codex.AccountKey][]attemptResult{"one": {{status: http.StatusOK, body: completedSSE("response-two")}}}}
	restarted := testHTTPEnforcer(t, &sequenceRouteChooser{choices: []RouteChoice{{AccountKey: "two"}}}, secondExecutor, fsys)
	response, choice, _, err := restarted.Do(context.Background(), CodexRouteRequirements{RequestedModel: "gpt-5.4"}, request, protocolHTTPRequest(request))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	if choice.AccountKey != "one" {
		t.Fatalf("restored choice = %q", choice.AccountKey)
	}
}

func TestCodexHTTPEnforcerCompactUsesResponsesNamespace(t *testing.T) {
	request := strongHTTPProtocolRequest(t, "thread", "turn", CodexRequestCompaction, CodexCompactionMidTurn)
	if key := NewCodexLeaseKey(request.Metadata.Metadata); key.Lane.Namespace != CodexResponsesNamespace {
		t.Fatalf("namespace = %q", key.Lane.Namespace)
	}
}

func TestCodexHTTPEnforcerMidTurnCompactionRequiresExistingLease(t *testing.T) {
	chooser := &sequenceRouteChooser{choices: []RouteChoice{{AccountKey: "one"}}}
	executor := &enforcementExecutor{results: map[codex.AccountKey][]attemptResult{}}
	enforcer := testHTTPEnforcer(t, chooser, executor, fsutil.NewMemFS())
	request := strongHTTPProtocolRequest(t, "thread", "turn", CodexRequestCompaction, CodexCompactionMidTurn)
	_, _, _, err := enforcer.Do(context.Background(), CodexRouteRequirements{RequestedModel: request.Model}, request, protocolHTTPRequest(request))
	if !errors.Is(err, ErrCodexContinuity) || chooser.calls != 0 || len(executor.accounts) != 0 {
		t.Fatalf("error=%v selector calls=%d attempts=%v", err, chooser.calls, executor.accounts)
	}
}

func TestCodexHTTPEnforcerPreTurnCompactionRequiresBothCapacityBuckets(t *testing.T) {
	chooser := &sequenceRouteChooser{choices: []RouteChoice{{AccountKey: "one"}}}
	executor := &enforcementExecutor{results: map[codex.AccountKey][]attemptResult{"one": {{status: http.StatusOK, body: `{}`}}}}
	enforcer := testHTTPEnforcer(t, chooser, executor, fsutil.NewMemFS())
	request := strongHTTPProtocolRequest(t, "thread", "turn", CodexRequestCompaction, CodexCompactionPreTurn)
	response, _, _, err := enforcer.Do(context.Background(), CodexRouteRequirements{RequestedModel: codexSparkModel}, request, protocolHTTPRequest(request))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	buckets := routeBuckets(codexSparkModel, chooser.lastRequirements.RequiredModels, "pro")
	if len(buckets) != 2 || buckets[0] != CapacityBucketForModel(codexSparkModel) || buckets[1] != CapacityBucketBase {
		t.Fatalf("pre-turn buckets = %v", buckets)
	}
}

func TestCodexHTTPEnforcerParsesCompressedStrongMetadataWithoutChangingReplay(t *testing.T) {
	chooser := &sequenceRouteChooser{choices: []RouteChoice{{AccountKey: "one"}}}
	executor := &enforcementExecutor{results: map[codex.AccountKey][]attemptResult{"one": {{status: http.StatusOK, body: completedSSE("response")}}}}
	enforcer := testHTTPEnforcer(t, chooser, executor, fsutil.NewMemFS())
	decoded := []byte(`{"type":"response.create","model":"gpt-5.4","client_metadata":{"x-codex-turn-metadata":{"session_id":"session","thread_id":"thread","turn_id":"turn","request_kind":"turn"}}}`)
	encoded := encodeCodexZstd(t, decoded)
	header := make(http.Header)
	header.Set("Content-Encoding", "zstd")
	request, enforce, err := enforcer.Parse(encoded, header)
	if err != nil || !enforce {
		t.Fatalf("enforce=%v error=%v", enforce, err)
	}
	upstream, _ := http.NewRequest(http.MethodPost, "https://example.test/responses", bytes.NewReader(encoded))
	upstream.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(encoded)), nil }
	response, _, _, err := enforcer.Do(context.Background(), CodexRouteRequirements{RequestedModel: request.Model}, request, upstream)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	if len(executor.bodies) != 1 || !bytes.Equal(executor.bodies[0], encoded) {
		t.Fatal("compressed request replay changed")
	}
}

func TestCodexHTTPEnforcerFailsClosedWhenZstdInspectionFailsWithoutPlaintextSignal(t *testing.T) {
	chooser := &sequenceRouteChooser{choices: []RouteChoice{{AccountKey: "one"}}}
	executor := &enforcementExecutor{results: map[codex.AccountKey][]attemptResult{}}
	enforcer := testHTTPEnforcer(t, chooser, executor, fsutil.NewMemFS())
	decodedOversize := encodeCodexZstd(t, bytes.Repeat([]byte("a"), DefaultCodexZstdLimits.MaxDecodedBytes+1))
	excessiveExpansion := encodeCodexZstd(t, bytes.Repeat([]byte("b"), 1<<20))
	malformedSignalled := encodeCodexZstd(t, []byte(`{"client_metadata":{"x-codex-turn-metadata":"{"}}`))
	tests := []struct {
		name     string
		body     []byte
		encoding string
	}{
		{name: "malformed frame", body: []byte("not-zstd"), encoding: "zstd"},
		{name: "decoded oversize", body: decodedOversize, encoding: "zstd"},
		{name: "excessive expansion", body: excessiveExpansion, encoding: "zstd"},
		{name: "unsupported encoding", body: []byte(`{}`), encoding: "gzip"},
		{name: "decoded malformed metadata", body: malformedSignalled, encoding: "zstd"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			header := make(http.Header)
			header.Set("Content-Encoding", test.encoding)
			_, enforce, err := enforcer.Parse(test.body, header)
			if err == nil || enforce {
				t.Fatalf("enforce=%v error=%v", enforce, err)
			}
		})
	}
	for name, values := range map[string][]string{
		"duplicate identity":          {"identity", "identity"},
		"conflicting identity zstd":   {"identity", "zstd"},
		"conflicting comma separated": {"identity, zstd"},
	} {
		t.Run(name, func(t *testing.T) {
			header := http.Header{"Content-Encoding": append([]string(nil), values...)}
			_, enforce, err := enforcer.Parse([]byte(`{"type":"response.create","model":"gpt-5.4"}`), header)
			if err == nil || enforce {
				t.Fatalf("enforce=%v error=%v", enforce, err)
			}
		})
	}

	plain := encodeCodexZstd(t, []byte(`{"type":"response.create","model":"gpt-5.4"}`))
	header := make(http.Header)
	header.Set("Content-Encoding", "zstd")
	if _, enforce, err := enforcer.Parse(plain, header); err != nil || enforce {
		t.Fatalf("valid un-signalled request enforce=%v error=%v", enforce, err)
	}
	if chooser.calls != 0 || len(executor.accounts) != 0 {
		t.Fatalf("selector calls=%d attempts=%v", chooser.calls, executor.accounts)
	}
}

func TestCodexHTTPEnforcerStreamingZstdLimitsFailBeforeDispatch(t *testing.T) {
	chooser := &sequenceRouteChooser{choices: []RouteChoice{{AccountKey: "one"}}}
	executor := &enforcementExecutor{results: map[codex.AccountKey][]attemptResult{}}
	enforcer := testHTTPEnforcer(t, chooser, executor, fsutil.NewMemFS())
	noise := deterministicCodexZstdNoise(128 << 10)
	decodedOversizeBody := bytes.Repeat(noise, DefaultCodexZstdLimits.MaxDecodedBytes/len(noise)+1)
	decodedOversizeBody = decodedOversizeBody[:DefaultCodexZstdLimits.MaxDecodedBytes+1]
	decodedOversize := encodeCodexZstdStreamingWindow(t, decodedOversizeBody, 1<<20)
	if len(decodedOversizeBody) > len(decodedOversize)*DefaultCodexZstdLimits.MaxExpansion {
		t.Fatalf("decoded-size fixture ratio = %d/%d, want within %d", len(decodedOversizeBody), len(decodedOversize), DefaultCodexZstdLimits.MaxExpansion)
	}
	if len(decodedOversize) > DefaultCodexZstdLimits.MaxEncodedBytes {
		t.Fatalf("decoded-size fixture encoded bytes = %d, want within %d", len(decodedOversize), DefaultCodexZstdLimits.MaxEncodedBytes)
	}
	excessiveExpansionBody := bytes.Repeat([]byte("b"), 1<<20)
	excessiveExpansion := encodeCodexZstdStreamingWindow(t, excessiveExpansionBody, 128<<10)
	if len(excessiveExpansionBody) <= len(excessiveExpansion)*DefaultCodexZstdLimits.MaxExpansion {
		t.Fatalf("expansion fixture ratio = %d/%d, want over %d", len(excessiveExpansionBody), len(excessiveExpansion), DefaultCodexZstdLimits.MaxExpansion)
	}
	concatenatedExpansion := append(
		encodeCodexZstd(t, bytes.Repeat([]byte("f"), 2<<10)),
		excessiveExpansion...,
	)
	tests := []struct {
		name    string
		body    []byte
		wantErr string
	}{
		{
			name:    "decoded size",
			body:    decodedOversize,
			wantErr: "Codex decoded request exceeds limit",
		},
		{
			name:    "expansion ratio",
			body:    excessiveExpansion,
			wantErr: "Codex zstd expansion ratio exceeds limit",
		},
		{
			name:    "concatenated known-size expansion ratio",
			body:    concatenatedExpansion,
			wantErr: "Codex zstd expansion ratio exceeds limit",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			header := make(http.Header)
			header.Set("Content-Encoding", "zstd")
			_, enforce, err := enforcer.Parse(test.body, header)
			if err == nil || err.Error() != test.wantErr || enforce {
				t.Fatalf("enforce=%v error=%v, want %q", enforce, err, test.wantErr)
			}
		})
	}
	if chooser.calls != 0 || len(executor.accounts) != 0 {
		t.Fatalf("selector calls=%d attempts=%v, want no dispatch", chooser.calls, executor.accounts)
	}
}

func TestCodexHTTPEnforcerRejectsHTTPPrewarmWithoutSocketLineage(t *testing.T) {
	enforcer := testHTTPEnforcer(t, &sequenceRouteChooser{}, &enforcementExecutor{}, fsutil.NewMemFS())
	body := []byte(`{"type":"response.create","client_metadata":{"x-codex-turn-metadata":{"session_id":"session","thread_id":"thread","turn_id":"","request_kind":"prewarm"}}}`)
	_, enforce, err := enforcer.Parse(body, nil)
	if !errors.Is(err, ErrCodexContinuity) || enforce {
		t.Fatalf("enforce=%v error=%v", enforce, err)
	}
}

func TestCodexHTTPEnforcerParsesRequestTurnState(t *testing.T) {
	enforcer := testHTTPEnforcer(t, &sequenceRouteChooser{}, &enforcementExecutor{}, fsutil.NewMemFS())
	body := []byte(`{"type":"response.create","client_metadata":{"x-codex-turn-metadata":{"session_id":"session","thread_id":"thread","turn_id":"turn","request_kind":"turn"}}}`)
	header := make(http.Header)
	header.Set("x-codex-turn-state", "state-one")
	request, enforce, err := enforcer.Parse(body, header)
	if err != nil || !enforce || !request.HasTurnState || request.TurnState != "state-one" {
		t.Fatalf("request=%#v enforce=%v error=%v", request, enforce, err)
	}
}

func TestCodexHTTPEnforcerPinsAndValidatesTurnState(t *testing.T) {
	stateHeader := make(http.Header)
	stateHeader.Set("x-codex-turn-state", "state-one")
	executor := &enforcementExecutor{results: map[codex.AccountKey][]attemptResult{
		"one": {
			{status: http.StatusOK, header: stateHeader, body: completedSSE("response-one")},
			{status: http.StatusOK, body: completedSSE("response-two")},
		},
	}}
	enforcer := testHTTPEnforcer(t, &sequenceRouteChooser{choices: []RouteChoice{{AccountKey: "one"}}}, executor, fsutil.NewMemFS())
	request := strongHTTPProtocolRequest(t, "thread", "turn", CodexRequestTurn, "")

	for range 2 {
		response, _, _, err := enforcer.Do(context.Background(), CodexRouteRequirements{RequestedModel: request.Model}, request, protocolHTTPRequest(request))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
	}
	if got := executor.headers[1].Get("x-codex-turn-state"); got != "state-one" {
		t.Fatalf("forwarded turn state = %q", got)
	}

	request.HasTurnState = true
	request.TurnState = "state-two"
	_, _, _, err := enforcer.Do(context.Background(), CodexRouteRequirements{RequestedModel: request.Model}, request, protocolHTTPRequest(request))
	if !errors.Is(err, ErrCodexContinuity) || len(executor.accounts) != 2 {
		t.Fatalf("error=%v attempts=%v", err, executor.accounts)
	}
}

func TestCodexHTTPFenceOnlyRestoresRetainedAuthority(t *testing.T) {
	fsys := fsutil.NewMemFS()
	store := openTestCodexLeaseStore(t, fsys)
	request := strongHTTPProtocolRequest(t, "thread", "turn", CodexRequestTurn, "")
	lease := CodexTurnLease{
		Key:           NewCodexLeaseKey(request.Metadata.Metadata),
		State:         LeaseBoundQuiescent,
		AccountKey:    "one",
		Generation:    4,
		ModeEpoch:     6,
		Authoritative: true,
		LastSeen:      time.Now(),
	}
	if err := store.CommitCurrentLeases([]CodexTurnLease{lease}); err != nil {
		t.Fatal(err)
	}
	chooser := &sequenceRouteChooser{choices: []RouteChoice{{AccountKey: "two"}}}
	executor := &enforcementExecutor{results: map[codex.AccountKey][]attemptResult{
		"one": {{status: http.StatusOK, body: completedSSE("response")}},
	}}
	enforcer, err := NewCodexHTTPEnforcerWithRetainedEpochs(testHTTPRouter(chooser, executor), 9, false, []uint64{6}, store)
	if err != nil {
		t.Fatal(err)
	}
	response, choice, _, err := enforcer.Do(context.Background(), CodexRouteRequirements{RequestedModel: request.Model}, request, protocolHTTPRequest(request))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	if choice.AccountKey != "one" || chooser.calls != 0 {
		t.Fatalf("choice=%q selector calls=%d", choice.AccountKey, chooser.calls)
	}
}

func TestCodexHTTPRollbackKeepsExactAuthorityFence(t *testing.T) {
	dir := filepath.Join(testutil.PrivateRoot(t), "state")
	httpRequirements := testCodexRequirements(CodexRoutingHTTP)
	wsRequirements := testCodexRequirements(CodexRoutingWebSocket)
	if err := testSaveCodexReadinessMarker(t, dir, testCodexMarker(httpRequirements)); err != nil {
		t.Fatal(err)
	}
	config := &Config{CodexTurnRouting: CodexRoutingEnforce, CodexWSTurnRouting: CodexRoutingOff}
	enforced, err := openCodexRoutingRuntimeAt(dir, config, httpRequirements, wsRequirements)
	if err != nil {
		t.Fatal(err)
	}

	store := openTestCodexLeaseStore(t, fsutil.NewMemFS())
	request := strongHTTPProtocolRequest(t, "thread", "turn", CodexRequestTurn, "")
	if err := store.CommitCurrentLeases([]CodexTurnLease{{
		Key:           NewCodexLeaseKey(request.Metadata.Metadata),
		State:         LeaseBoundQuiescent,
		AccountKey:    "one",
		Generation:    4,
		ModeEpoch:     enforced.HTTP.AuthoritativeEpoch,
		Authoritative: true,
		LastSeen:      time.Now(),
	}}); err != nil {
		t.Fatal(err)
	}

	config.CodexTurnRouting = CodexRoutingOff
	rolledBack, err := openCodexRoutingRuntimeAt(dir, config, httpRequirements, wsRequirements)
	if err != nil {
		t.Fatal(err)
	}
	chooser := &sequenceRouteChooser{choices: []RouteChoice{{AccountKey: "two"}}}
	executor := &enforcementExecutor{results: map[codex.AccountKey][]attemptResult{
		"one": {{status: http.StatusOK, body: completedSSE("response")}},
	}}
	enforcer, err := NewCodexHTTPEnforcerWithRetainedEpochs(testHTTPRouter(chooser, executor), rolledBack.HTTP.ModeEpoch, false, rolledBack.HTTP.RetainedAuthoritativeEpochs, store)
	if err != nil {
		t.Fatal(err)
	}
	response, choice, _, err := enforcer.Do(context.Background(), CodexRouteRequirements{RequestedModel: request.Model}, request, protocolHTTPRequest(request))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	if choice.AccountKey != "one" || chooser.calls != 0 {
		t.Fatalf("choice=%q selector calls=%d runtime=%+v", choice.AccountKey, chooser.calls, rolledBack.HTTP)
	}
}

func TestCodexHTTPFenceOnlyLeavesUnseenTurnToLegacyRoute(t *testing.T) {
	chooser := &sequenceRouteChooser{choices: []RouteChoice{{AccountKey: "two"}}}
	executor := &enforcementExecutor{results: map[codex.AccountKey][]attemptResult{}}
	store := openTestCodexLeaseStore(t, fsutil.NewMemFS())
	enforcer, err := NewCodexHTTPEnforcerWithRetainedEpochs(testHTTPRouter(chooser, executor), 9, false, []uint64{6}, store)
	if err != nil {
		t.Fatal(err)
	}
	request := strongHTTPProtocolRequest(t, "thread", "unseen", CodexRequestTurn, "")
	_, _, _, err = enforcer.Do(context.Background(), CodexRouteRequirements{RequestedModel: request.Model}, request, protocolHTTPRequest(request))
	if !errors.Is(err, ErrCodexNoAuthorityFence) || chooser.calls != 0 || len(executor.accounts) != 0 {
		t.Fatalf("error=%v selector calls=%d attempts=%v", err, chooser.calls, executor.accounts)
	}
}

func TestCodexHTTPFenceOnlyServerFallbackUsesLegacyRoute(t *testing.T) {
	chooser := &sequenceRouteChooser{choices: []RouteChoice{{AccountKey: "two"}}}
	executor := &enforcementExecutor{results: map[codex.AccountKey][]attemptResult{
		"two": {{status: http.StatusOK, body: completedSSE("response")}},
	}}
	router := testHTTPRouter(chooser, executor)
	enforcer, err := NewCodexHTTPEnforcerWithRetainedEpochs(router, 9, false, []uint64{6}, openTestCodexLeaseStore(t, fsutil.NewMemFS()))
	if err != nil {
		t.Fatal(err)
	}
	server := &Server{CodexRequests: router, CodexHTTPEnforcer: enforcer}
	request := strongHTTPProtocolRequest(t, "thread", "unseen", CodexRequestTurn, "")
	response, choice, observation, err := server.doCodexHTTPRoute(context.Background(), request.Model, request, protocolHTTPRequest(request), nil, nil, false, true)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if choice.AccountKey != "two" || observation != nil || chooser.calls != 1 || len(executor.accounts) != 1 {
		t.Fatalf("choice=%q observation=%v selector calls=%d attempts=%v", choice.AccountKey, observation, chooser.calls, executor.accounts)
	}
}

func TestCodexHTTPObserveReusesFirstActualRouteForSameTurn(t *testing.T) {
	chooser := &sequenceRouteChooser{choices: []RouteChoice{
		{AccountKey: "one", RequestedModel: "gpt-5.4", EffectiveModel: "gpt-5.4"},
		{AccountKey: "two", RequestedModel: "gpt-5.4", EffectiveModel: "gpt-5.4"},
	}}
	executor := &enforcementExecutor{results: map[codex.AccountKey][]attemptResult{
		"one": {
			{status: http.StatusOK, body: completedSSE("response-one")},
			{status: http.StatusOK, body: completedSSE("response-two")},
		},
		"two": {{status: http.StatusOK, body: completedSSE("response-drift")}},
	}}
	router := testHTTPRouter(chooser, executor)
	observer := newCodexTurnObserverWithKey(NewCodexTurnLeaseManager(9, false, nil), nil, []byte("01234567890123456789012345678901"))
	server := &Server{CodexRequests: router, CodexObserver: observer}
	request := strongHTTPProtocolRequest(t, "thread", "turn", CodexRequestTurn, "")
	body := []byte(`{"type":"response.create","model":"gpt-5.4","client_metadata":{"x-codex-turn-metadata":{"session_id":"session","thread_id":"thread","turn_id":"turn","request_kind":"turn"}}}`)
	route := func(request CodexProtocolRequest, body []byte) error {
		response, choice, observation, err := server.doCodexHTTPRoute(context.Background(), request.Model, request, protocolHTTPRequest(request), body, nil, false, false)
		if err != nil {
			return err
		}
		observation.Selected(choice, false)
		observation.ResponseHeaders(response.StatusCode, response.Header)
		observeCodexResponseBody(response, observation)
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		return nil
	}

	for range 2 {
		if err := route(request, body); err != nil {
			t.Fatal(err)
		}
	}
	next := strongHTTPProtocolRequest(t, "thread", "turn-next", CodexRequestTurn, "")
	nextBody := []byte(`{"type":"response.create","model":"gpt-5.4","client_metadata":{"x-codex-turn-metadata":{"session_id":"session","thread_id":"thread","turn_id":"turn-next","request_kind":"turn"}}}`)
	if err := route(next, nextBody); err != nil {
		t.Fatal(err)
	}
	if err := route(request, body); !errors.Is(err, ErrCodexStaleTurn) {
		t.Fatalf("stale route error = %v", err)
	}

	if chooser.calls != 2 || !slices.Equal(executor.accounts, []codex.AccountKey{"one", "one", "two"}) {
		t.Fatalf("selector calls=%d attempts=%v", chooser.calls, executor.accounts)
	}
}

func TestCodexHTTPObserveRestrictsBoundSessionToPool(t *testing.T) {
	chooser := &sequenceRouteChooser{choices: []RouteChoice{
		{AccountKey: "one", RequestedModel: "gpt-5.4", EffectiveModel: "gpt-5.4"},
		{AccountKey: "two", RequestedModel: "gpt-5.4", EffectiveModel: "gpt-5.4"},
	}}
	executor := &enforcementExecutor{results: map[codex.AccountKey][]attemptResult{
		"two": {{status: http.StatusOK, body: completedSSE("response-two")}},
	}}
	router := testHTTPRouter(chooser, executor)
	observer := newCodexTurnObserverWithKey(NewCodexTurnLeaseManager(9, false, nil), nil, []byte("01234567890123456789012345678901"))
	key := []byte("abcdefghijklmnopqrstuvwxyz012345")
	server := &Server{
		CodexRequests: router,
		CodexObserver: observer,
		SessionPolicy: NewSessionPolicyResolver(key, routingPolicyV2ForTest(RoutingPolicyV1{
			SchemaVersion: 1, AuthorityGeneration: 1, RoutingGeneration: 1, EffectiveGeneration: 1,
			Pools:           []AccountPoolV1{{Name: "team", Members: []codex.AccountKey{"two"}}},
			SessionBindings: []SessionBindingV1{{SessionDigest: keyedSessionDigest(key, []byte("session")), Pool: "team"}},
		})),
	}
	request := strongHTTPProtocolRequest(t, "thread", "turn", CodexRequestTurn, "")
	body := []byte(`{"type":"response.create","model":"gpt-5.4","client_metadata":{"x-codex-turn-metadata":{"session_id":"session","thread_id":"thread","turn_id":"turn","request_kind":"turn"}}}`)
	ctx := withRuntimeCallerAuthority(context.Background(), RuntimeCallerAuthorityV1{Domain: NormalCallerLocal, SubjectID: "local"})

	response, choice, observation, err := server.doCodexHTTPRoute(ctx, request.Model, request, protocolHTTPRequest(request), body, nil, false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if choice.AccountKey != "two" || observation == nil || chooser.calls != 1 || !slices.Equal(executor.accounts, []codex.AccountKey{"two"}) {
		t.Fatalf("choice=%q observation=%v selector calls=%d attempts=%v", choice.AccountKey, observation, chooser.calls, executor.accounts)
	}
}

func TestCodexHTTPObserveBlocksSuccessorUntilAttemptDrains(t *testing.T) {
	chooser := &sequenceRouteChooser{choices: []RouteChoice{
		{AccountKey: "one", RequestedModel: "gpt-5.4", EffectiveModel: "gpt-5.4"},
		{AccountKey: "two", RequestedModel: "gpt-5.4", EffectiveModel: "gpt-5.4"},
	}}
	executor := &enforcementExecutor{results: map[codex.AccountKey][]attemptResult{
		"one": {{status: http.StatusOK, body: completedSSE("response-one")}},
		"two": {{status: http.StatusOK, body: completedSSE("response-two")}},
	}}
	router := testHTTPRouter(chooser, executor)
	observer := newCodexTurnObserverWithKey(NewCodexTurnLeaseManager(9, false, nil), nil, []byte("01234567890123456789012345678901"))
	server := &Server{CodexRequests: router, CodexObserver: observer}
	first := strongHTTPProtocolRequest(t, "thread", "turn", CodexRequestTurn, "")
	firstBody := []byte(`{"type":"response.create","model":"gpt-5.4","client_metadata":{"x-codex-turn-metadata":{"session_id":"session","thread_id":"thread","turn_id":"turn","request_kind":"turn"}}}`)
	next := strongHTTPProtocolRequest(t, "thread", "turn-next", CodexRequestTurn, "")
	nextBody := []byte(`{"type":"response.create","model":"gpt-5.4","client_metadata":{"x-codex-turn-metadata":{"session_id":"session","thread_id":"thread","turn_id":"turn-next","request_kind":"turn"}}}`)

	response, choice, observation, err := server.doCodexHTTPRoute(context.Background(), first.Model, first, protocolHTTPRequest(first), firstBody, nil, false, false)
	if err != nil {
		t.Fatal(err)
	}
	observation.Selected(choice, false)
	observation.ResponseHeaders(response.StatusCode, response.Header)
	observeCodexResponseBody(response, observation)

	if _, _, _, err := server.doCodexHTTPRoute(context.Background(), next.Model, next, protocolHTTPRequest(next), nextBody, nil, false, false); !errors.Is(err, ErrCodexConcurrentTurn) {
		t.Fatalf("successor error = %v", err)
	}
	if chooser.calls != 1 || !slices.Equal(executor.accounts, []codex.AccountKey{"one"}) {
		t.Fatalf("before drain selector calls=%d attempts=%v", chooser.calls, executor.accounts)
	}

	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	response, choice, observation, err = server.doCodexHTTPRoute(context.Background(), next.Model, next, protocolHTTPRequest(next), nextBody, nil, false, false)
	if err != nil {
		t.Fatal(err)
	}
	observation.Selected(choice, false)
	observation.ResponseHeaders(response.StatusCode, response.Header)
	observeCodexResponseBody(response, observation)
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	if chooser.calls != 2 || !slices.Equal(executor.accounts, []codex.AccountKey{"one", "two"}) {
		t.Fatalf("after drain selector calls=%d attempts=%v", chooser.calls, executor.accounts)
	}
}

func TestCodexHTTPObserveDoesNotFailOverPinnedTurnOnHardLimit(t *testing.T) {
	chooser := &sequenceRouteChooser{choices: []RouteChoice{
		{AccountKey: "one", RequestedModel: "gpt-5.4", EffectiveModel: "gpt-5.4"},
		{AccountKey: "two", RequestedModel: "gpt-5.4", EffectiveModel: "gpt-5.4"},
	}}
	executor := &enforcementExecutor{results: map[codex.AccountKey][]attemptResult{
		"one": {
			{status: http.StatusOK, body: completedSSE("response-one")},
			{status: http.StatusTooManyRequests, body: `{"error":{"type":"insufficient_quota"}}`},
		},
		"two": {{status: http.StatusOK, body: completedSSE("response-two")}},
	}}
	router := testHTTPRouter(chooser, executor)
	observer := newCodexTurnObserverWithKey(NewCodexTurnLeaseManager(9, false, nil), nil, []byte("01234567890123456789012345678901"))
	server := &Server{CodexRequests: router, CodexObserver: observer}
	request := strongHTTPProtocolRequest(t, "thread", "turn", CodexRequestTurn, "")
	body := []byte(`{"type":"response.create","model":"gpt-5.4","client_metadata":{"x-codex-turn-metadata":{"session_id":"session","thread_id":"thread","turn_id":"turn","request_kind":"turn"}}}`)

	for index, wantStatus := range []int{http.StatusOK, http.StatusTooManyRequests} {
		response, choice, observation, err := server.doCodexHTTPRoute(context.Background(), request.Model, request, protocolHTTPRequest(request), body, nil, false, false)
		if err != nil {
			t.Fatal(err)
		}
		if response.StatusCode != wantStatus {
			t.Fatalf("response %d status = %d", index, response.StatusCode)
		}
		observation.Selected(choice, false)
		observation.ResponseHeaders(response.StatusCode, response.Header)
		observeCodexResponseBody(response, observation)
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
	}
	if chooser.calls != 1 || !slices.Equal(executor.accounts, []codex.AccountKey{"one", "one"}) {
		t.Fatalf("selector calls=%d attempts=%v", chooser.calls, executor.accounts)
	}
}

func TestCodexHTTPObserveReturnsPinnedAuthResponseUnchanged(t *testing.T) {
	header := http.Header{"X-Upstream": {"one", "two"}}
	chooser := &sequenceRouteChooser{choices: []RouteChoice{{AccountKey: "one", RequestedModel: "gpt-5.4", EffectiveModel: "gpt-5.4"}}}
	executor := &enforcementExecutor{results: map[codex.AccountKey][]attemptResult{
		"one": {
			{status: http.StatusOK, body: completedSSE("response-one")},
			{status: http.StatusForbidden, header: header, body: "exact rejection"},
		},
	}}
	router := testHTTPRouter(chooser, executor)
	observer := newCodexTurnObserverWithKey(NewCodexTurnLeaseManager(9, false, nil), nil, []byte("01234567890123456789012345678901"))
	server := &Server{CodexRequests: router, CodexObserver: observer}
	request := strongHTTPProtocolRequest(t, "thread", "turn", CodexRequestTurn, "")
	body := []byte(`{"type":"response.create","model":"gpt-5.4","client_metadata":{"x-codex-turn-metadata":{"session_id":"session","thread_id":"thread","turn_id":"turn","request_kind":"turn"}}}`)

	first, choice, observation, err := server.doCodexHTTPRoute(context.Background(), request.Model, request, protocolHTTPRequest(request), body, nil, false, false)
	if err != nil {
		t.Fatal(err)
	}
	observation.Selected(choice, false)
	observation.ResponseHeaders(first.StatusCode, first.Header)
	observeCodexResponseBody(first, observation)
	_, _ = io.Copy(io.Discard, first.Body)
	_ = first.Body.Close()

	response, choice, _, err := server.doCodexHTTPRoute(context.Background(), request.Model, request, protocolHTTPRequest(request), body, nil, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if response == nil || response.StatusCode != http.StatusForbidden || choice.AccountKey != "one" || !slices.Equal(response.Header.Values("X-Upstream"), []string{"one", "two"}) {
		t.Fatalf("response=%v choice=%q", response, choice.AccountKey)
	}
	defer response.Body.Close()
	gotBody, readErr := io.ReadAll(response.Body)
	if readErr != nil || string(gotBody) != "exact rejection" {
		t.Fatalf("body=%q error=%v", gotBody, readErr)
	}
	if chooser.calls != 1 || !slices.Equal(executor.accounts, []codex.AccountKey{"one", "one"}) {
		t.Fatalf("selector calls=%d attempts=%v", chooser.calls, executor.accounts)
	}
}

func TestCodexHTTPEnforcerObservesUnaryCompactWithoutSSE(t *testing.T) {
	chooser := &sequenceRouteChooser{choices: []RouteChoice{{AccountKey: "one"}}}
	executor := &enforcementExecutor{results: map[codex.AccountKey][]attemptResult{
		"one": {{status: http.StatusOK, body: `{"id":"compact-response","output":[{"type":"compaction","encrypted_content":"opaque"}]}`}},
	}}
	enforcer := testHTTPEnforcer(t, chooser, executor, fsutil.NewMemFS())
	server := &Server{CodexHTTPEnforcer: enforcer}
	request := strongHTTPProtocolRequest(t, "thread", "turn", CodexRequestCompaction, CodexCompactionStandalone)

	response, _, observation, err := server.doCodexHTTPRoute(context.Background(), request.Model, request, protocolHTTPRequest(request), nil, nil, true, true)
	if err != nil {
		t.Fatal(err)
	}
	if observation != nil {
		t.Fatalf("unexpected fallback observation: %v", observation)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	lease, found := enforcer.Leases.Get(NewCodexLeaseKey(request.Metadata.Metadata))
	if !found || lease.State != LeaseBoundQuiescent || lease.ResponseAnchor != "compact-response" || !lease.HasEncryptedState {
		t.Fatalf("lease=%#v found=%v", lease, found)
	}
	if health := enforcer.Observer.Health(); health.Unknown != 0 {
		t.Fatalf("health=%#v", health)
	}
}

func TestCodexHTTPEnforcementSharesObservedWebSocketLease(t *testing.T) {
	store := openTestCodexLeaseStore(t, fsutil.NewMemFS())
	shared := NewCodexTurnLeaseManager(8, false, nil)
	observer := newCodexTurnObserverWithKey(shared, store, []byte("01234567890123456789012345678901"))
	request := strongHTTPProtocolRequest(t, "thread", "turn", CodexRequestTurn, "")
	body := []byte(`{"type":"response.create","model":"gpt-5.4","client_metadata":{"x-codex-turn-metadata":{"session_id":"session","thread_id":"thread","turn_id":"turn","request_kind":"turn"}}}`)

	webSocket := observer.BeginWebSocket(context.Background(), body, nil, 3)
	webSocket.Selected(RouteChoice{AccountKey: "one", RequestedModel: "gpt-5.4", EffectiveModel: "gpt-5.4"}, false)
	webSocket.ResponseHeaders(http.StatusSwitchingProtocols, nil)
	webSocket.ObserveWebSocketEvent([]byte(`{"type":"response.completed","response":{"id":"response-one"}}`))
	webSocket.Finish(nil)

	chooser := &sequenceRouteChooser{choices: []RouteChoice{{AccountKey: "two", RequestedModel: "gpt-5.4", EffectiveModel: "gpt-5.4"}}}
	executor := &enforcementExecutor{results: map[codex.AccountKey][]attemptResult{
		"one": {{status: http.StatusOK, body: completedSSE("response-two")}},
	}}
	enforcer, err := NewCodexHTTPEnforcerWithSharedLeases(testHTTPRouter(chooser, executor), 9, true, nil, store, shared)
	if err != nil {
		t.Fatal(err)
	}
	response, choice, _, err := enforcer.Do(context.Background(), CodexRouteRequirements{RequestedModel: request.Model}, request, protocolHTTPRequest(request))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if choice.AccountKey != "one" || chooser.calls != 0 || !slices.Equal(executor.accounts, []codex.AccountKey{"one"}) {
		t.Fatalf("choice=%q selector calls=%d attempts=%v", choice.AccountKey, chooser.calls, executor.accounts)
	}
}

func testHTTPEnforcer(t *testing.T, chooser CodexRouteChooser, executor ExplicitAccountExecutor, fsys fsutil.DurableFileSystem) *CodexHTTPEnforcer {
	t.Helper()
	store := openTestCodexLeaseStore(t, fsys)
	enforcer, err := NewCodexHTTPEnforcer(testHTTPRouter(chooser, executor), 7, store)
	if err != nil {
		t.Fatal(err)
	}
	return enforcer
}

func testCodexCanary(t *testing.T, fsys fsutil.DurableFileSystem) *CodexCanaryRecorder {
	t.Helper()
	canary, err := StartCodexCanary(fsys, "/state/canary.json", nil, CodexCanaryTuple{
		CQBuild:              "build",
		ClientBuild:          "client",
		ParserSchema:         1,
		LeaseSchema:          1,
		SemanticsRevision:    "semantics",
		RetryBudget:          1,
		FixtureHash:          "fixture",
		ReadinessFingerprint: strings.Repeat("a", 64),
	}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return canary
}

func testHTTPRouter(chooser CodexRouteChooser, executor ExplicitAccountExecutor) *CodexRequestRouter {
	accounts := []codex.LogicalAccount{}
	for _, key := range []codex.AccountKey{"one", "two"} {
		accounts = append(accounts, codex.LogicalAccount{
			Key: key, Identity: codex.AccountIdentity{AccountID: "strong-account-" + string(key), UserID: "strong-user-" + string(key)}, Routable: true,
			Candidates: []codex.CredentialCandidate{{
				Ref: codex.CandidateRef{AccountKey: key, CandidateID: codex.CandidateID(key + "-candidate")}, Revision: "revision",
				Source: codex.SourceManaged, CQAuthored: true, AccessExpiresAt: time.Now().Add(time.Hour), Routable: true,
			}},
		})
	}
	return &CodexRequestRouter{Scope: &CodexRequestScope{Chooser: chooser, Inventory: staticCredentialInventory{inventory: codex.Inventory{Accounts: accounts}}}, Executor: executor}
}

func strongHTTPProtocolRequest(t *testing.T, thread, turn string, kind CodexRequestKind, phase CodexCompactionPhase) CodexProtocolRequest {
	t.Helper()
	metadata := CodexTurnMetadata{SessionID: "session", ThreadID: thread, TurnID: turn, RequestKind: kind, CompactionPhase: phase}
	return CodexProtocolRequest{Type: "response.create", Model: "gpt-5.4", Metadata: CodexTurnMetadataResult{Metadata: metadata, Source: CodexTurnMetadataNested, Found: true, Strong: true}}
}

func protocolHTTPRequest(request CodexProtocolRequest) *http.Request {
	body := []byte(`{"type":"response.create","model":"gpt-5.4"}`)
	req, _ := http.NewRequest(http.MethodPost, "https://example.test/responses", bytes.NewReader(body))
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
	return req
}

func completedSSE(responseID string) string {
	return "data: {\"type\":\"response.created\",\"response\":{\"id\":\"" + responseID + "\"}}\n\n" +
		"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"" + responseID + "\"}}\n\n"
}
