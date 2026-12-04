package proxy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	codex "github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/quota"
)

func TestCodexHTTPRequestPlanFactoryBuildsOnceAndBeginsDurably(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_700_000_000, 0).UTC()
	inventory := codex.Inventory{Accounts: []codex.LogicalAccount{
		frozenDispatchTestLogicalAccount("account-b",
			frozenDispatchCandidate("account-b", "candidate-b", "revision-b", codex.SourceExternal, false, time.Time{}),
		),
		frozenDispatchTestLogicalAccount("account-a",
			frozenDispatchCandidate("account-a", "candidate-managed", "revision-managed", codex.SourceManaged, true, now.Add(time.Hour)),
			frozenDispatchCandidate("account-a", "candidate-accepted", "revision-accepted", codex.SourceSystem, false, now.Add(2*time.Hour)),
		),
	}}
	events := make([]string, 0, 7)
	inventorySource := &codexHTTPRequestPlanTestInventory{inventory: inventory, events: &events}
	snapshotter := &codexHTTPRequestPlanTestSnapshotter{
		snapshot: CodexLeaseRouteSnapshot{
			JournalGeneration:  13,
			Provisional:        map[codex.AccountKey]int{"account-b": 2},
			AffinityAccountKey: "account-a",
		},
		events: &events,
	}
	handle := &CodexLeaseRequestHandle{account: "account-a"}
	runtime := &codexHTTPRequestPlanTestRuntime{handle: handle, events: &events}
	headroomCalls := 0
	headroom := CodexRequestHeadroomFunc(func(_ context.Context, body []byte, mode HeadroomMode) ([]byte, int, error) {
		events = append(events, "headroom")
		headroomCalls++
		if mode != HeadroomModeCache {
			t.Fatalf("Headroom mode = %v, want cache", mode)
		}
		return body, 7, nil
	})

	factory := &CodexHTTPRequestPlanFactory{
		Inventory:         inventorySource,
		Capacity:          NewCodexCapacityLedger(func() time.Time { return now }, time.Hour),
		Routes:            snapshotter,
		Runtime:           runtime,
		DefaultAccountKey: "account-b",
		Authority: CodexLeaseAuthorityPolicy{
			ModeEpoch:                   9,
			Authoritative:               true,
			RetainedAuthoritativeEpochs: []uint64{7},
		},
		Headroom:     headroom,
		HeadroomMode: HeadroomModeCache,
		Now:          func() time.Time { return now },
	}
	var inspected *CodexFrozenRequestInspection
	var frozenByOperation *CodexFrozenRequest
	factory.operations = codexHTTPRequestPlanFactoryOperations{
		inspect: func(ctx context.Context, encoded []byte, headers http.Header) (*CodexFrozenRequestInspection, error) {
			events = append(events, "inspect")
			var err error
			inspected, err = InspectCodexNativeRequest(ctx, encoded, headers)
			return inspected, err
		},
		buildDispatch: func(ctx context.Context, input CodexFrozenDispatchInput) (CodexFrozenDispatchPlan, error) {
			events = append(events, "plan")
			return BuildCodexFrozenDispatchPlan(ctx, input)
		},
		freeze: func(ctx context.Context, inspection *CodexFrozenRequestInspection, choice RouteChoice, headroom CodexRequestHeadroom, mode HeadroomMode) (*CodexFrozenRequest, error) {
			events = append(events, "freeze")
			var err error
			frozenByOperation, err = inspection.Freeze(ctx, choice, headroom, mode)
			return frozenByOperation, err
		},
	}

	probe, err := newCodexInstalledHTTPGateProbe(sha256.Sum256([]byte("plan-listener")))
	if err != nil {
		t.Fatal(err)
	}
	trace := probe.begin(codexInstalledHTTPProbeResponses)
	ctx := withCodexInstalledHTTPTrace(context.Background(), trace)
	result, err := factory.Build(ctx, CodexHTTPRequestPlanInput{
		Encoded:          frozenRequestBody("gpt-5", CodexRequestTurn, "private-request-material"),
		Headers:          http.Header{"X-Private": {"private-header-material"}},
		AcceptedRevision: "revision-accepted",
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	defer result.Frozen.Release()

	wantEvents := []string{"inspect", "inventory", "snapshot", "plan", "freeze", "headroom", "begin"}
	if !slices.Equal(events, wantEvents) {
		t.Fatalf("events = %v, want %v", events, wantEvents)
	}
	if headroomCalls != 1 || inventorySource.calls != 1 || snapshotter.calls != 1 || runtime.calls != 1 {
		t.Fatalf("calls: headroom=%d inventory=%d snapshot=%d begin=%d", headroomCalls, inventorySource.calls, snapshotter.calls, runtime.calls)
	}
	if result.Frozen != frozenByOperation || result.Lifecycle == nil || result.Lifecycle.AccountKey() != handle.AccountKey() {
		t.Fatalf("ownership result = %#v", result)
	}
	if _, err := inspected.Protocol(); !errors.Is(err, ErrCodexFrozenRequestReleased) {
		t.Fatalf("inspection remains owned after Freeze: %v", err)
	}
	choices := result.Dispatch.Accounts()
	if len(choices) != 2 || choices[0].Choice().AccountKey != "account-a" || choices[1].Choice().AccountKey != "account-b" {
		t.Fatalf("dispatch choices = %#v", choices)
	}

	wantKey := LeaseKey{Lane: LaneKey{Session: "session", Thread: "thread", Namespace: CodexResponsesNamespace}, Turn: "turn"}
	if snapshotter.key != wantKey || !slices.Equal(snapshotter.accounts, []codex.AccountKey{"account-b", "account-a"}) || !reflect.DeepEqual(snapshotter.authority, factory.Authority) {
		t.Fatalf("snapshot request = key %#v accounts %v authority %#v", snapshotter.key, snapshotter.accounts, snapshotter.authority)
	}
	wantSlots := []CodexLeaseAttemptSlotPlan{
		{AccountKey: "account-a", CandidateID: "candidate-accepted", Kind: CodexAttemptSlotDirect},
		{AccountKey: "account-a", CandidateID: "candidate-managed", Kind: CodexAttemptSlotDirect},
		{AccountKey: "account-a", CandidateID: "candidate-managed", Kind: CodexAttemptSlotEligibleManagedRefresh},
		{AccountKey: "account-b", CandidateID: "candidate-b", Kind: CodexAttemptSlotDirect},
	}
	wantLeasePlan := CodexLeaseRequestPlan{
		Key:             wantKey,
		Accounts:        []codex.AccountKey{"account-b", "account-a"},
		Authority:       factory.Authority,
		RequestKind:     CodexRequestTurn,
		RequestedModel:  "gpt-5",
		EffectiveModel:  "gpt-5",
		RequiredBuckets: []CapacityBucket{CapacityBucketBase},
		Slots:           wantSlots,
		InitialSlot:     1,
	}
	if !reflect.DeepEqual(runtime.plan, wantLeasePlan) {
		t.Fatalf("lease plan = %#v, want %#v", runtime.plan, wantLeasePlan)
	}
	if result.Frozen.HeadroomSavings() != 7 {
		t.Fatalf("Headroom savings = %d, want 7", result.Frozen.HeadroomSavings())
	}
	trace.mu.Lock()
	probeFacts := trace.plan
	trace.mu.Unlock()
	if probeFacts.inspectCalls != 1 || probeFacts.freezeCalls != 1 || probeFacts.transformed ||
		probeFacts.encodeCalls != 0 || probeFacts.headroomTransforms != 0 {
		t.Fatalf("unchanged Headroom probe facts = %#v", probeFacts)
	}
	choice, err := result.Frozen.Choice()
	if err != nil || !reflect.DeepEqual(choice, choices[0].Choice()) {
		t.Fatalf("frozen choice = %#v, %v", choice, err)
	}
}

func TestCodexHTTPRequestPlanFactoryTracesFreezeAndDurableBeginBoundaries(t *testing.T) {
	t.Parallel()

	tracePath := filepath.Join(t.TempDir(), "routes.jsonl")
	diagnostics, err := OpenDiagnosticsWriter(tracePath)
	if err != nil {
		t.Fatal(err)
	}
	factory := codexHTTPRequestPlanTestFactory(&codexHTTPRequestPlanTestRuntime{
		handle: &CodexLeaseRequestHandle{account: "account"},
	})
	ctx := withCodexTrace(context.Background(), diagnostics, nil, CodexTraceStart{Transport: "http"})
	prepared, err := factory.Build(ctx, CodexHTTPRequestPlanInput{
		Encoded: frozenRequestBody("gpt-5", CodexRequestTurn, "private-body"),
	})
	if err != nil {
		_ = diagnostics.Close()
		t.Fatal(err)
	}
	prepared.Frozen.Release()
	if err := diagnostics.Close(); err != nil {
		t.Fatal(err)
	}

	events := readCodexTraceEvents(t, tracePath)
	want := []string{
		"request_freeze/started",
		"request_freeze/success",
		"lease_begin/started",
		"lease_begin/success",
	}
	got := make([]string, 0, len(want))
	for _, event := range events {
		for _, expected := range want {
			if event.Phase+"/"+event.Outcome == expected {
				got = append(got, expected)
			}
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("phase boundaries = %v, want %v", got, want)
	}
}

func TestCodexHTTPRequestPlanFactoryRegistersReceiptAfterDurableBegin(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	store, err := NewCodexTurnReceiptStore(bytes.NewReader(bytes.Repeat([]byte{0x51}, 32)), func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	runtime := &codexHTTPRequestPlanTestRuntime{handle: &CodexLeaseRequestHandle{account: "account"}}
	factory := codexHTTPRequestPlanTestFactory(runtime)
	factory.TransportKind = "http"
	factory.TurnReceipts = store
	body := []byte(strings.TrimSuffix(string(frozenRequestBody("gpt-5.6-sol", CodexRequestTurn, "private-body")), "}") + `,"reasoning":{"effort":"high"}}`)

	prepared, err := factory.Build(context.Background(), CodexHTTPRequestPlanInput{Encoded: body})
	if err != nil {
		t.Fatal(err)
	}
	defer prepared.Frozen.Release()
	receipt, found := store.lookup([]byte("session"), []byte("turn"))
	if !found {
		t.Fatal("receipt not registered")
	}
	if receipt.State != CodexTurnReceiptPlanned || receipt.Transport != CodexTurnReceiptTransportHTTP ||
		receipt.RequestKind != "turn" || receipt.RequestLineage != "previous_response_id_absent" ||
		receipt.RequestedModelClass != "gpt_5_6_sol" || receipt.RequestedReasoningEffort != "high" ||
		receipt.CompactionPhase != "not_applicable" || receipt.RouteReason != CodexTurnReceiptRouteFairnessSelect ||
		receipt.PlannedAccountHint != redactedAccountHint("codex", "account") || receipt.ActualAccountHint != "" ||
		receipt.ShadowComparison != CodexTurnReceiptShadowNotApplicable || receipt.ShadowAlternativeAccountHint != "" {
		t.Fatalf("receipt = %+v", receipt)
	}
	if prepared.receipt == nil {
		t.Fatal("prepared receipt handle unavailable")
	}
	if _, ok := prepared.Lifecycle.(*codexTurnReceiptLifecycle); !ok {
		t.Fatalf("lifecycle = %T, want receipt wrapper", prepared.Lifecycle)
	}

	failingStore, err := NewCodexTurnReceiptStore(bytes.NewReader(bytes.Repeat([]byte{0x52}, 32)), func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	failingRuntime := &codexHTTPRequestPlanTestRuntime{err: errors.New("begin failed")}
	failingFactory := codexHTTPRequestPlanTestFactory(failingRuntime)
	failingFactory.TransportKind = "http"
	failingFactory.TurnReceipts = failingStore
	if _, err := failingFactory.Build(context.Background(), CodexHTTPRequestPlanInput{Encoded: body}); err == nil {
		t.Fatal("failed begin succeeded")
	}
	if _, found := failingStore.lookup([]byte("session"), []byte("turn")); found {
		t.Fatal("failed begin registered receipt")
	}

	compaction := frozenRequestBody("gpt-5.6-sol", CodexRequestCompaction, "private-compaction")
	compactionRuntime := &codexHTTPRequestPlanTestRuntime{handle: &CodexLeaseRequestHandle{account: "account"}}
	compactionFactory := codexHTTPRequestPlanTestFactory(compactionRuntime)
	compactionFactory.TransportKind = "http"
	compactionFactory.TurnReceipts = failingStore
	if prepared, err := compactionFactory.Build(context.Background(), CodexHTTPRequestPlanInput{Encoded: compaction}); err == nil {
		prepared.Frozen.Release()
	}
	if _, found := failingStore.lookup([]byte("session"), []byte("turn")); found {
		t.Fatal("compaction registered root Stop receipt")
	}
}

func TestCodexHTTPRequestPlanFactoryRecordsNoAffinityAlternativeWithoutChangingRoute(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 8, 23, 12, 0, 0, 0, time.UTC)
	capacity := NewCodexCapacityLedger(func() time.Time { return now }, time.Hour)
	frozenDispatchObserveCapacity(t, capacity, "account-a", CapacityBucketBase, 20, now)
	frozenDispatchObserveCapacity(t, capacity, "account-b", CapacityBucketBase, 80, now)
	accounts := []codex.LogicalAccount{
		frozenDispatchTestLogicalAccount("account-a", frozenDispatchCandidate("account-a", "candidate-a", "revision-a", codex.SourceSystem, false, now.Add(time.Hour))),
		frozenDispatchTestLogicalAccount("account-b", frozenDispatchCandidate("account-b", "candidate-b", "revision-b", codex.SourceSystem, false, now.Add(time.Hour))),
	}
	store, err := NewCodexTurnReceiptStore(bytes.NewReader(bytes.Repeat([]byte{0x53}, 32)), func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	factory := &CodexHTTPRequestPlanFactory{
		Inventory: &codexHTTPRequestPlanTestInventory{inventory: codex.Inventory{Accounts: accounts}},
		Capacity:  capacity,
		Routes: &codexHTTPRequestPlanTestSnapshotter{snapshot: CodexLeaseRouteSnapshot{
			JournalGeneration:       1,
			AffinityPresent:         true,
			AffinityAccountKey:      "account-a",
			AffinityEffectiveModel:  "gpt-5.6-sol",
			AffinityCacheAdmittedAt: now.Add(-time.Minute),
		}},
		Runtime:           &codexHTTPRequestPlanTestRuntime{handle: &CodexLeaseRequestHandle{account: "account-a"}},
		DefaultAccountKey: "account-b",
		Authority:         CodexLeaseAuthorityPolicy{ModeEpoch: 1, Authoritative: true},
		Now:               func() time.Time { return now },
		TransportKind:     "http",
		TurnReceipts:      store,
	}
	body := []byte(strings.TrimSuffix(string(frozenRequestBody("gpt-5.6-sol", CodexRequestTurn, "private-body")), "}") + `,"reasoning":{"effort":"high"}}`)

	prepared, err := factory.Build(context.Background(), CodexHTTPRequestPlanInput{Encoded: body})
	if err != nil {
		t.Fatal(err)
	}
	defer prepared.Frozen.Release()
	if got := prepared.Dispatch.Accounts()[0].Choice().AccountKey; got != "account-a" {
		t.Fatalf("actual account = %q, want account-a", got)
	}
	receipt, found := store.lookup([]byte("session"), []byte("turn"))
	if !found {
		t.Fatal("receipt not registered")
	}
	if receipt.ShadowComparison != CodexTurnReceiptShadowAlternativeAccount || receipt.ShadowAlternativeAccountHint != redactedAccountHint("codex", "account-b") {
		t.Fatalf("shadow receipt = %+v", receipt)
	}
}

func TestCodexHTTPRequestPlanFactoryPinsUnboundRequest(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	accounts := []codex.LogicalAccount{
		frozenDispatchTestLogicalAccount("account-a",
			frozenDispatchCandidate("account-a", "candidate-a", "revision-a", codex.SourceSystem, false, now.Add(time.Hour))),
		frozenDispatchTestLogicalAccount("account-c",
			frozenDispatchCandidate("account-c", "candidate-c", "revision-c", codex.SourceSystem, false, now.Add(time.Hour))),
	}
	runtime := &codexHTTPRequestPlanTestRuntime{handle: &CodexLeaseRequestHandle{account: "account-c"}}
	factory := &CodexHTTPRequestPlanFactory{
		Inventory:         &codexHTTPRequestPlanTestInventory{inventory: codex.Inventory{Accounts: accounts}},
		Routes:            &codexHTTPRequestPlanTestSnapshotter{snapshot: CodexLeaseRouteSnapshot{JournalGeneration: 1}},
		Runtime:           runtime,
		DefaultAccountKey: "account-a",
		PinnedAccountKey:  "account-c",
		Authority:         CodexLeaseAuthorityPolicy{ModeEpoch: 1, Authoritative: true},
		Now:               func() time.Time { return now },
	}

	result, err := factory.Build(context.Background(), CodexHTTPRequestPlanInput{
		Encoded: frozenRequestBody("gpt-5", CodexRequestTurn, "private-body"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer result.Frozen.Release()
	dispatch := result.Dispatch.Accounts()
	if len(dispatch) != 1 || dispatch[0].Choice().AccountKey != "account-c" {
		t.Fatalf("dispatch = %#v, want pinned account only", dispatch)
	}
	if len(runtime.plan.Slots) == 0 || runtime.plan.Slots[0].AccountKey != "account-c" {
		t.Fatalf("durable slots = %#v, want pinned account", runtime.plan.Slots)
	}
}

func TestCodexHTTPRequestPlanFactoryPreservesHardBoundAccountOverPin(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	accounts := []codex.LogicalAccount{
		frozenDispatchTestLogicalAccount("account-a",
			frozenDispatchCandidate("account-a", "candidate-a", "revision-a", codex.SourceSystem, false, now.Add(time.Hour))),
		frozenDispatchTestLogicalAccount("account-c",
			frozenDispatchCandidate("account-c", "candidate-c", "revision-c", codex.SourceSystem, false, now.Add(time.Hour))),
	}
	runtime := &codexHTTPRequestPlanTestRuntime{handle: &CodexLeaseRequestHandle{account: "account-a"}}
	factory := &CodexHTTPRequestPlanFactory{
		Inventory: &codexHTTPRequestPlanTestInventory{inventory: codex.Inventory{Accounts: accounts}},
		Routes: &codexHTTPRequestPlanTestSnapshotter{snapshot: CodexLeaseRouteSnapshot{
			JournalGeneration: 1,
			BoundAccountKey:   "account-a",
		}},
		Runtime:           runtime,
		DefaultAccountKey: "account-a",
		PinnedAccountKey:  "account-c",
		Authority:         CodexLeaseAuthorityPolicy{ModeEpoch: 1, Authoritative: true},
		Now:               func() time.Time { return now },
	}

	result, err := factory.Build(context.Background(), CodexHTTPRequestPlanInput{
		Encoded: frozenRequestBody("gpt-5", CodexRequestTurn, "private-body"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer result.Frozen.Release()
	dispatch := result.Dispatch.Accounts()
	if len(dispatch) != 1 || dispatch[0].Choice().AccountKey != "account-a" {
		t.Fatalf("dispatch = %#v, want hard-bound account", dispatch)
	}
}

func TestCodexHTTPRequestPlanFactoryPinOverridesSoftAffinity(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	accounts := []codex.LogicalAccount{
		frozenDispatchTestLogicalAccount("account-a",
			frozenDispatchCandidate("account-a", "candidate-a", "revision-a", codex.SourceSystem, false, now.Add(time.Hour))),
		frozenDispatchTestLogicalAccount("account-c",
			frozenDispatchCandidate("account-c", "candidate-c", "revision-c", codex.SourceSystem, false, now.Add(time.Hour))),
	}
	runtime := &codexHTTPRequestPlanTestRuntime{handle: &CodexLeaseRequestHandle{account: "account-c"}}
	factory := &CodexHTTPRequestPlanFactory{
		Inventory: &codexHTTPRequestPlanTestInventory{inventory: codex.Inventory{Accounts: accounts}},
		Routes: &codexHTTPRequestPlanTestSnapshotter{snapshot: CodexLeaseRouteSnapshot{
			JournalGeneration:       1,
			AffinityPresent:         true,
			AffinityAccountKey:      "account-a",
			AffinityCacheAdmittedAt: now.Add(-time.Minute),
			AffinityEffectiveModel:  "gpt-5.6-sol",
		}},
		Runtime:           runtime,
		DefaultAccountKey: "account-a",
		PinnedAccountKey:  "account-c",
		Authority:         CodexLeaseAuthorityPolicy{ModeEpoch: 1, Authoritative: true},
		Now:               func() time.Time { return now },
	}

	result, err := factory.Build(context.Background(), CodexHTTPRequestPlanInput{
		Encoded: frozenRequestBody("gpt-5.6-sol", CodexRequestTurn, "private-body"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer result.Frozen.Release()
	dispatch := result.Dispatch.Accounts()
	if len(dispatch) != 1 || dispatch[0].Choice().AccountKey != "account-c" {
		t.Fatalf("dispatch = %#v, want pin to override soft affinity", dispatch)
	}
}

func TestCodexHTTPRequestPlanFactoryPlansPrewarmWithoutDurableAuthority(t *testing.T) {
	t.Parallel()
	runtime := &codexHTTPRequestPlanTestRuntime{}
	factory := codexHTTPRequestPlanTestFactory(runtime)
	snapshotter := factory.Routes.(*codexHTTPRequestPlanTestSnapshotter)
	payload := []byte(`{"type":"response.create","model":"gpt-5.6-sol","generate":false,"client_metadata":{"x-codex-turn-metadata":"{\"session_id\":\"session\",\"thread_id\":\"thread\",\"turn_id\":\"\",\"request_kind\":\"prewarm\"}"},"input":[]}`)

	dispatch, err := factory.planWebSocketPrewarm(context.Background(), CodexHTTPRequestPlanInput{Encoded: payload})
	if err != nil {
		t.Fatal(err)
	}
	accounts := dispatch.Accounts()
	if len(accounts) != 1 || accounts[0].Choice().AccountKey != "account" {
		t.Fatalf("dispatch = %#v", accounts)
	}
	if runtime.calls != 0 || snapshotter.calls != 0 {
		t.Fatalf("durable calls = runtime %d snapshot %d", runtime.calls, snapshotter.calls)
	}
}

func TestCodexHTTPRequestPlanFactoryPinsWebSocketPrewarm(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_700_000_000, 0).UTC()
	factory := &CodexHTTPRequestPlanFactory{
		Inventory: &codexHTTPRequestPlanTestInventory{inventory: codex.Inventory{Accounts: []codex.LogicalAccount{
			frozenDispatchTestLogicalAccount("account-a",
				frozenDispatchCandidate("account-a", "candidate-a", "revision-a", codex.SourceSystem, false, now.Add(time.Hour))),
			frozenDispatchTestLogicalAccount("account-c",
				frozenDispatchCandidate("account-c", "candidate-c", "revision-c", codex.SourceSystem, false, now.Add(time.Hour))),
		}}},
		DefaultAccountKey: "account-a",
		PinnedAccountKey:  "account-c",
		Now:               func() time.Time { return now },
	}
	payload := []byte(`{"type":"response.create","model":"gpt-5.6-sol","generate":false,"client_metadata":{"x-codex-turn-metadata":"{\"session_id\":\"session\",\"thread_id\":\"thread\",\"turn_id\":\"\",\"request_kind\":\"prewarm\"}"},"input":[]}`)

	dispatch, err := factory.planWebSocketPrewarm(context.Background(), CodexHTTPRequestPlanInput{Encoded: payload})
	if err != nil {
		t.Fatal(err)
	}
	accounts := dispatch.Accounts()
	if len(accounts) != 1 || accounts[0].Choice().AccountKey != "account-c" {
		t.Fatalf("dispatch = %#v, want pinned account only", accounts)
	}
}

func TestCodexHTTPRequestPlanFactoryAppliesSessionPolicyToWebSocketPrewarm(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_700_000_000, 0).UTC()
	key := []byte("01234567890123456789012345678901")
	factory := &CodexHTTPRequestPlanFactory{
		Inventory: &codexHTTPRequestPlanTestInventory{inventory: codex.Inventory{Accounts: []codex.LogicalAccount{
			frozenDispatchTestLogicalAccount("account-a", frozenDispatchCandidate("account-a", "candidate-a", "revision-a", codex.SourceSystem, false, now.Add(time.Hour))),
			frozenDispatchTestLogicalAccount("account-b", frozenDispatchCandidate("account-b", "candidate-b", "revision-b", codex.SourceSystem, false, now.Add(time.Hour))),
		}}},
		DefaultAccountKey: "account-a",
		SessionPolicy: NewSessionPolicyResolver(key, routingPolicyV2ForTest(RoutingPolicyV1{
			SchemaVersion: 1, RoutingGeneration: 7,
			Pools:           []AccountPoolV1{{Name: "bound", Members: []codex.AccountKey{"account-b"}}},
			SessionBindings: []SessionBindingV1{{SessionDigest: keyedSessionDigest(key, []byte("session")), Pool: "bound"}},
		})),
		Now: func() time.Time { return now },
	}
	payload := []byte(`{"type":"response.create","model":"gpt-5.6-sol","generate":false,"client_metadata":{"x-codex-turn-metadata":"{\"session_id\":\"session\",\"thread_id\":\"thread\",\"turn_id\":\"\",\"request_kind\":\"prewarm\"}"},"input":[]}`)
	caller := RuntimeCallerAuthorityV1{Domain: NormalCallerLocal, SubjectID: "local", ConsumptionDigest: strings.Repeat("a", 64)}
	dispatch, err := factory.planWebSocketPrewarm(withRuntimeCallerAuthority(context.Background(), caller), CodexHTTPRequestPlanInput{Encoded: payload})
	if err != nil {
		t.Fatal(err)
	}
	accounts := dispatch.Accounts()
	if len(accounts) != 1 || accounts[0].Choice().AccountKey != "account-b" {
		t.Fatalf("dispatch = %#v", accounts)
	}
}

func TestCodexHTTPRequestPlanFactoryPrewarmsCyberAccount(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	policy := RoutingPolicyV2{
		SchemaVersion: 2, RoutingGeneration: 7,
		Pools: []AccountPoolV2{{ID: testPoolIDA, Name: "Cyber", Value: 10, Members: []codex.AccountKey{"cyber"}}},
	}
	eligibility := NewCyberEligibilityStore(&RoutingPolicyStore{current: &policy})
	eligibility.ReplaceAccount("ordinary", map[string]map[string]CyberAccessState{"gpt-6-sol": {"daybreak_blue": CyberAccessIneligible}})
	eligibility.ReplaceAccount("cyber", map[string]map[string]CyberAccessState{"gpt-6-sol": {"daybreak_blue": CyberAccessEligible}})
	factory := &CodexHTTPRequestPlanFactory{
		Inventory: &codexHTTPRequestPlanTestInventory{inventory: codex.Inventory{Accounts: []codex.LogicalAccount{
			frozenDispatchTestLogicalAccount("ordinary", frozenDispatchCandidate("ordinary", "ordinary-candidate", "ordinary-revision", codex.SourceSystem, false, now.Add(time.Hour))),
			frozenDispatchTestLogicalAccount("cyber", frozenDispatchCandidate("cyber", "cyber-candidate", "cyber-revision", codex.SourceSystem, false, now.Add(time.Hour))),
		}}},
		DefaultAccountKey: "ordinary", SessionPolicy: NewSessionPolicyResolver(make([]byte, 32), policy),
		CyberEligibility: eligibility, Now: func() time.Time { return now },
	}
	payload := []byte(`{"type":"response.create","model":"gpt-6-sol","generate":false,"access_programs":{"cyber":"daybreak_blue"},"client_metadata":{"x-codex-turn-metadata":"{\"session_id\":\"session\",\"thread_id\":\"thread\",\"turn_id\":\"\",\"request_kind\":\"prewarm\"}"},"input":[]}`)
	ctx := withRuntimeCallerAuthority(context.Background(), RuntimeCallerAuthorityV1{Domain: NormalCallerLocal, SubjectID: "local"})
	dispatch, err := factory.planWebSocketPrewarm(ctx, CodexHTTPRequestPlanInput{Encoded: payload})
	if err != nil {
		t.Fatal(err)
	}
	accounts := dispatch.Accounts()
	if len(accounts) != 1 || accounts[0].Choice().AccountKey != "cyber" {
		t.Fatalf("Cyber prewarm accounts = %#v", accounts)
	}
}

func TestCodexHTTPRequestPlanFactoryAppliesPoolValueToWebSocketPrewarm(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_700_000_000, 0).UTC()
	factory := &CodexHTTPRequestPlanFactory{
		Inventory: &codexHTTPRequestPlanTestInventory{inventory: codex.Inventory{Accounts: []codex.LogicalAccount{
			frozenDispatchTestLogicalAccount("account-valued", frozenDispatchCandidate("account-valued", "candidate-valued", "revision-valued", codex.SourceSystem, false, now.Add(time.Hour))),
			frozenDispatchTestLogicalAccount("account-ordinary", frozenDispatchCandidate("account-ordinary", "candidate-ordinary", "revision-ordinary", codex.SourceSystem, false, now.Add(time.Hour))),
		}}},
		DefaultAccountKey: "account-valued",
		SessionPolicy: NewSessionPolicyResolver(make([]byte, 32), RoutingPolicyV2{
			SchemaVersion: 2, RoutingGeneration: 7,
			Pools: []AccountPoolV2{{ID: testPoolIDA, Name: "Cyber", Value: 10, Members: []codex.AccountKey{"account-valued"}}},
		}),
		Now: func() time.Time { return now },
	}
	payload := []byte(`{"type":"response.create","model":"gpt-5.6-sol","generate":false,"client_metadata":{"x-codex-turn-metadata":"{\"session_id\":\"session\",\"thread_id\":\"thread\",\"turn_id\":\"\",\"request_kind\":\"prewarm\"}"},"input":[]}`)
	dispatch, err := factory.planWebSocketPrewarm(context.Background(), CodexHTTPRequestPlanInput{Encoded: payload})
	if err != nil {
		t.Fatal(err)
	}
	accounts := dispatch.Accounts()
	if len(accounts) != 2 || accounts[0].Choice().AccountKey != "account-ordinary" || accounts[0].Value() != 0 || accounts[1].Value() != 10 {
		t.Fatalf("dispatch = %#v", accounts)
	}
}

func TestCodexHTTPRequestPlanFactoryPrioritisesExpiringWeeklyQuota(t *testing.T) {
	t.Parallel()

	for _, prewarm := range []bool{false, true} {
		t.Run(fmt.Sprintf("prewarm=%t", prewarm), func(t *testing.T) {
			runtime := &codexHTTPRequestPlanTestRuntime{handle: &CodexLeaseRequestHandle{account: "next"}}
			factory := codexHTTPRequestPlanTestFactory(runtime)
			now := factory.Now()
			capacity := NewCodexCapacityLedger(factory.Now, quotaSnapshotMaxAge)
			var inventory codex.Inventory
			for _, entry := range []struct {
				account   codex.AccountKey
				weekly    time.Duration
				short     time.Duration
				remaining int
			}{
				{account: "depleted", weekly: 3 * time.Hour, short: time.Hour, remaining: 0},
				{account: "next", weekly: 3*time.Hour + 33*time.Minute, short: 4 * time.Hour, remaining: 28},
				{account: "following", weekly: 18*time.Hour + 41*time.Minute, short: 2 * time.Hour, remaining: 28},
				{account: "later", weekly: 6 * 24 * time.Hour, short: time.Minute, remaining: 89},
			} {
				account := frozenDispatchTestLogicalAccount(entry.account,
					frozenDispatchCandidate(entry.account, "candidate", "revision", codex.SourceExternal, false, now.Add(time.Hour)))
				account.Active = entry.account == "next"
				inventory.Accounts = append(inventory.Accounts, account)
				exactRemaining := float64(entry.remaining)
				capacity.ObserveLivePositiveQuotaSnapshot(capacity.NewObservationStream(), entry.account, QuotaSnapshot{
					FetchedAt: now,
					Result: quota.Result{Status: quota.StatusOK, Windows: map[quota.WindowName]quota.Window{
						quota.Window5Hour: {RemainingPct: 100, ResetAtUnix: now.Add(entry.short).Unix()},
						quota.Window7Day:  {RemainingPct: entry.remaining, RemainingPctExact: &exactRemaining, ResetAtUnix: now.Add(entry.weekly).Unix()},
					}},
				})
			}
			factory.Capacity = capacity
			factory.Inventory = &codexHTTPRequestPlanTestInventory{inventory: inventory}
			factory.DefaultAccountKey = "later"
			factory.Routes = &codexHTTPRequestPlanTestSnapshotter{snapshot: CodexLeaseRouteSnapshot{
				JournalGeneration: 1, AffinityPresent: true, AffinityAccountKey: "later",
				AffinityEffectiveModel: "gpt-5.6-sol", AffinityCacheAdmittedAt: now.Add(-time.Minute),
			}}
			factory.SessionPolicy = NewSessionPolicyResolver(make([]byte, 32), RoutingPolicyV2{
				SchemaVersion: 2, RoutingGeneration: 7,
				Pools: []AccountPoolV2{{ID: testPoolIDA, Name: "Priority", Value: 10, Members: []codex.AccountKey{"next"}}},
			})

			var dispatch CodexFrozenDispatchPlan
			if prewarm {
				payload := []byte(`{"type":"response.create","model":"gpt-5.6-sol","generate":false,"client_metadata":{"x-codex-turn-metadata":"{\"session_id\":\"session\",\"thread_id\":\"thread\",\"turn_id\":\"\",\"request_kind\":\"prewarm\"}"},"input":[]}`)
				var err error
				dispatch, err = factory.planWebSocketPrewarm(context.Background(), CodexHTTPRequestPlanInput{Encoded: payload})
				if err != nil {
					t.Fatal(err)
				}
			} else {
				prepared, err := factory.Build(context.Background(), CodexHTTPRequestPlanInput{
					Encoded: frozenRequestBody("gpt-5.6-sol", CodexRequestTurn, "request"),
				})
				if err != nil {
					t.Fatal(err)
				}
				defer prepared.Frozen.Release()
				dispatch = prepared.Dispatch
			}
			var got []codex.AccountKey
			for _, account := range dispatch.Accounts() {
				got = append(got, account.Choice().AccountKey)
			}
			if want := []codex.AccountKey{"next", "following", "later", "depleted"}; !slices.Equal(got, want) {
				t.Fatalf("account order = %v, want %v", got, want)
			}
		})
	}
}

func TestCodexHTTPRequestPlanFactoryPreservesSystemAccount(t *testing.T) {
	t.Parallel()

	for _, prewarm := range []bool{false, true} {
		t.Run(fmt.Sprintf("prewarm=%t", prewarm), func(t *testing.T) {
			runtime := &codexHTTPRequestPlanTestRuntime{handle: &CodexLeaseRequestHandle{account: "ordinary"}}
			factory := codexHTTPRequestPlanTestFactory(runtime)
			now := factory.Now()
			system := frozenDispatchTestLogicalAccount("system",
				frozenDispatchCandidate("system", "system-candidate", "system-revision", codex.SourceSystem, false, now.Add(time.Hour)))
			system.Active = true
			ordinary := frozenDispatchTestLogicalAccount("ordinary",
				frozenDispatchCandidate("ordinary", "ordinary-candidate", "ordinary-revision", codex.SourceManaged, true, now.Add(time.Hour)))
			factory.Inventory = &codexHTTPRequestPlanTestInventory{inventory: codex.Inventory{Accounts: []codex.LogicalAccount{system, ordinary}}}
			factory.DefaultAccountKey = "system"
			factory.Routes.(*codexHTTPRequestPlanTestSnapshotter).snapshot.AffinityAccountKey = "system"
			factory.SessionPolicy = NewSessionPolicyResolver(make([]byte, 32), RoutingPolicyV2{
				SchemaVersion: 2, RoutingGeneration: 7,
				Pools: []AccountPoolV2{{ID: testPoolIDA, Name: "Cyber", Value: ^PoolValue(0), Members: []codex.AccountKey{"ordinary"}}},
			})
			input := CodexHTTPRequestPlanInput{Encoded: frozenRequestBody("gpt-5.6-sol", CodexRequestTurn, "private-body")}
			var dispatch CodexFrozenDispatchPlan
			if prewarm {
				input.Encoded = []byte(`{"type":"response.create","model":"gpt-5.6-sol","generate":false,"client_metadata":{"x-codex-turn-metadata":{"session_id":"session","thread_id":"thread","turn_id":"","request_kind":"prewarm"}},"input":[]}`)
				var err error
				dispatch, err = factory.planWebSocketPrewarm(context.Background(), input)
				if err != nil {
					t.Fatal(err)
				}
			} else {
				result, err := factory.Build(context.Background(), input)
				if err != nil {
					t.Fatal(err)
				}
				defer result.Frozen.Release()
				dispatch = result.Dispatch
			}
			accounts := dispatch.Accounts()
			if len(accounts) != 2 || accounts[0].Choice().AccountKey != "ordinary" || accounts[1].Choice().AccountKey != "system" {
				t.Fatalf("dispatch = %+v, want ordinary account before system account", accounts)
			}
			candidates := codexTraceDispatchCandidates(dispatch)
			if len(candidates) != 2 || !candidates[0].SystemAccount || candidates[1].SystemAccount {
				t.Fatalf("system-account trace classification = %+v", candidates)
			}
		})
	}
}

func TestCodexHTTPRequestPlanFactoryAdoptsReadyWebSocketPrewarm(t *testing.T) {
	testCodexHTTPRequestPlanFactoryAdoptsReadyWebSocketPrewarm(t, false)
}

func TestCodexHTTPRequestPlanFactoryBindsDaybreakAfterPrewarmAdoption(t *testing.T) {
	testCodexHTTPRequestPlanFactoryAdoptsReadyWebSocketPrewarm(t, true)
}

func testCodexHTTPRequestPlanFactoryAdoptsReadyWebSocketPrewarm(t *testing.T, daybreak bool) {
	t.Helper()
	t.Parallel()
	ctx := context.Background()
	coordinator, _, now := openCodexLeaseRuntimeTestCoordinator(t)
	runtimeLease := newCodexLeaseRuntimeTest(t, coordinator)
	account := frozenDispatchTestLogicalAccount("account-a",
		frozenDispatchCandidate("account-a", "candidate-a", "revision-a", codex.SourceSystem, false, now.Add(time.Hour)),
	)
	factory := &CodexHTTPRequestPlanFactory{
		Inventory:         &codexHTTPRequestPlanTestInventory{inventory: codex.Inventory{Accounts: []codex.LogicalAccount{account}}},
		Routes:            coordinator,
		Runtime:           runtimeLease,
		DefaultAccountKey: "account-a",
		Authority:         CodexLeaseAuthorityPolicy{ModeEpoch: 9, Authoritative: true},
		Now:               func() time.Time { return *now },
	}
	var routing *RoutingPolicyStore
	if daybreak {
		fsys, directory, publisher, key := newRoutingPolicyAuthorityForTest(t)
		var err error
		routing, err = OpenRoutingPolicyStore(ctx, fsys, directory, publisher, bytes.NewReader(make([]byte, 32)), key)
		if err != nil {
			t.Fatal(err)
		}
		if err := routing.Publish(RoutingPolicyV2{
			SchemaVersion: 2, AuthorityGeneration: 1, RoutingGeneration: 1, EffectiveGeneration: 1,
			Pools: []AccountPoolV2{{ID: testPoolIDA, Name: "Cyber", Members: []codex.AccountKey{"account-a"}}},
		}); err != nil {
			t.Fatal(err)
		}
		factory.SessionPolicy = routing.Resolver()
		factory.CyberEligibility = NewCyberEligibilityStore(routing)
		factory.CyberEligibility.ReplaceAccount("account-a", map[string]map[string]CyberAccessState{
			"gpt-5.6-sol": {"daybreak_blue": CyberAccessEligible},
		})
		ctx = withRuntimeCallerAuthority(ctx, RuntimeCallerAuthorityV1{Domain: NormalCallerLocal, SubjectID: "local"})
	}

	prewarm := []byte(`{"type":"response.create","model":"gpt-5.6-sol","generate":false,"client_metadata":{"x-codex-turn-metadata":"{\"session_id\":\"session-a\",\"thread_id\":\"thread-a\",\"turn_id\":\"\",\"request_kind\":\"prewarm\"}"},"input":[]}`)
	if daybreak {
		prewarm = []byte(strings.TrimSuffix(string(prewarm), "}") + `,"access_programs":{"cyber":"daybreak_blue"}}`)
	}
	dispatch, err := factory.planWebSocketPrewarm(ctx, CodexHTTPRequestPlanInput{Encoded: prewarm})
	if err != nil || len(dispatch.Accounts()) != 1 {
		t.Fatalf("prewarm dispatch = %#v, %v", dispatch.Accounts(), err)
	}
	reservation, err := factory.beginWebSocketPrewarm(CodexHTTPRequestPlanInput{Encoded: prewarm})
	if err != nil {
		t.Fatal(err)
	}
	reservation, err = factory.bindWebSocketPrewarm(reservation, "account-a", 41, 43)
	if err != nil {
		t.Fatal(err)
	}
	reservation, err = factory.readyWebSocketPrewarm(reservation, "prewarm-a", "")
	if err != nil {
		t.Fatal(err)
	}
	turn := []byte(`{"type":"response.create","model":"gpt-5.6-sol","previous_response_id":"prewarm-a","client_metadata":{"x-codex-turn-metadata":{"session_id":"session-a","thread_id":"thread-a","turn_id":"turn-a","request_kind":"turn"}},"input":[]}`)
	if daybreak {
		if len(routing.Current().SessionBindings) != 0 {
			t.Fatal("prewarm alone created a Daybreak binding")
		}
		turn = []byte(strings.TrimSuffix(string(turn), "}") + `,"access_programs":{"cyber":"daybreak_blue"}}`)
	}
	prepared, err := factory.adoptWebSocketPrewarm(ctx, CodexHTTPRequestPlanInput{Encoded: turn}, reservation, func(_ context.Context, account codex.AccountKey, fence CodexPrewarmAdoptionFence) error {
		if account != "account-a" || fence.ReservationGeneration != reservation.Generation || fence.DownstreamSocketGeneration != 41 || fence.UpstreamSocketGeneration != 43 {
			t.Fatalf("adoption fence = %q/%#v", account, fence)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer prepared.Frozen.Release()
	if prepared.leaseHandle == nil || !prepared.leaseHandle.record.AdoptedPrewarm || prepared.leaseHandle.AccountKey() != "account-a" {
		t.Fatalf("adopted request = %#v", prepared.leaseHandle)
	}
	if prepared.leaseHandle.record.CorrelationHash != coordinator.store.hash("correlation", "prewarm-a") {
		t.Fatal("adopted response anchor was not bound")
	}
	if daybreak {
		if bindings := routing.Current().SessionBindings; len(bindings) != 1 || bindings[0].PoolID != testPoolIDA {
			t.Fatalf("adoption did not persist a Cyber pool binding: %+v", bindings)
		}
	}
}

func TestCodexHTTPRequestPlanFactoryMakesFairnessEligibleAtGPT56CacheFloor(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 8, 10, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name             string
		model            string
		affinityModel    string
		cacheAdmittedAt  time.Time
		bound            bool
		boundRequires    bool
		requiresAccount  bool
		encryptedRequest bool
		unresolved       bool
		hardZero         bool
		want             codex.AccountKey
		wantDecision     codexRuntimeDecision
		wantAccounts     int
		wantContinuity   bool
		wantErr          error
	}{
		{name: "warm before boundary", model: "gpt-5.6-sol", affinityModel: "gpt-5.6-sol", cacheAdmittedAt: now.Add(-30*time.Minute + time.Second), want: "account-a", wantDecision: codexRuntimeDecisionAffinityReuse, wantAccounts: 2},
		{name: "normalised warm model", model: "gpt-5.6-sol[1m]", affinityModel: "gpt-5.6-sol[1m]", cacheAdmittedAt: now.Add(-30*time.Minute + time.Second), want: "account-a", wantDecision: codexRuntimeDecisionAffinityReuse, wantAccounts: 2},
		{name: "fairness eligible at boundary", model: "gpt-5.6-sol", affinityModel: "gpt-5.6-sol", cacheAdmittedAt: now.Add(-30 * time.Minute), want: "account-b", wantDecision: codexRuntimeDecisionFairnessSelect, wantAccounts: 2},
		{name: "fairness eligible after boundary", model: "gpt-5.6-sol", affinityModel: "gpt-5.6-sol", cacheAdmittedAt: now.Add(-31 * time.Minute), want: "account-b", wantDecision: codexRuntimeDecisionFairnessSelect, wantAccounts: 2},
		{name: "unknown future policy stays sticky", model: "gpt-5.7-codex", affinityModel: "gpt-5.7-codex", cacheAdmittedAt: now.Add(-24 * time.Hour), want: "account-a", wantDecision: codexRuntimeDecisionAffinityReuse, wantAccounts: 2},
		{name: "unknown dashed alias stays sticky", model: "gpt-5.6-private", affinityModel: "gpt-5.6-private", cacheAdmittedAt: now.Add(-24 * time.Hour), want: "account-a", wantDecision: codexRuntimeDecisionAffinityReuse, wantAccounts: 2},
		{name: "missing timing stays sticky", model: "gpt-5.6-sol", affinityModel: "gpt-5.6-sol", want: "account-a", wantDecision: codexRuntimeDecisionAffinityReuse, wantAccounts: 2},
		{name: "clock rollback stays sticky", model: "gpt-5.6-sol", affinityModel: "gpt-5.6-sol", cacheAdmittedAt: now.Add(time.Minute), want: "account-a", wantDecision: codexRuntimeDecisionAffinityReuse, wantAccounts: 2},
		{name: "model change has no reusable cache", model: "gpt-5.6-codex", affinityModel: "gpt-5.6-sol", cacheAdmittedAt: now.Add(-time.Minute), want: "account-b", wantDecision: codexRuntimeDecisionFairnessSelect, wantAccounts: 2},
		{name: "required predecessor remains preferred after floor", model: "gpt-5.6-sol", affinityModel: "gpt-5.6-sol", cacheAdmittedAt: now.Add(-time.Hour), requiresAccount: true, want: "account-a", wantDecision: codexRuntimeDecisionAffinityReuse, wantAccounts: 2},
		{name: "required predecessor remains preferred after model change", model: "gpt-5.6-codex", affinityModel: "gpt-5.6-sol", cacheAdmittedAt: now.Add(-time.Minute), requiresAccount: true, want: "account-a", wantDecision: codexRuntimeDecisionAffinityReuse, wantAccounts: 2},
		{name: "required predecessor yields after hard zero", model: "gpt-5.6-sol", affinityModel: "gpt-5.6-sol", cacheAdmittedAt: now.Add(-time.Hour), requiresAccount: true, hardZero: true, want: "account-b", wantDecision: codexRuntimeDecisionFairnessSelect, wantAccounts: 1},
		{name: "encrypted request permits fairness after floor", model: "gpt-5.6-sol", affinityModel: "gpt-5.6-sol", cacheAdmittedAt: now.Add(-time.Hour), encryptedRequest: true, want: "account-b", wantDecision: codexRuntimeDecisionFairnessSelect, wantAccounts: 2},
		{name: "exact turn remains bound after floor", model: "gpt-5.6-sol", affinityModel: "gpt-5.6-sol", cacheAdmittedAt: now.Add(-time.Hour), bound: true, want: "account-a", wantDecision: codexRuntimeDecisionNone, wantAccounts: 1},
		{name: "indeterminate turn remains pinned for full create", model: "gpt-5.6-sol", affinityModel: "gpt-5.6-sol", cacheAdmittedAt: now.Add(-time.Hour), bound: true, boundRequires: true, want: "account-a", wantDecision: codexRuntimeDecisionNone, wantAccounts: 1, wantContinuity: true},
		{name: "warm unresolved account permits fairness", model: "gpt-5.6-sol", affinityModel: "gpt-5.6-sol", cacheAdmittedAt: now.Add(-time.Minute), unresolved: true, want: "account-b", wantDecision: codexRuntimeDecisionFairnessSelect, wantAccounts: 2},
		{name: "unknown-policy unresolved account permits fairness", model: "gpt-5.7-codex", affinityModel: "gpt-5.7-codex", cacheAdmittedAt: now.Add(-time.Hour), unresolved: true, want: "account-b", wantDecision: codexRuntimeDecisionFairnessSelect, wantAccounts: 2},
		{name: "private-policy unresolved account permits fairness", model: "gpt-5.6-private", affinityModel: "gpt-5.6-private", cacheAdmittedAt: now.Add(-time.Hour), unresolved: true, want: "account-b", wantDecision: codexRuntimeDecisionFairnessSelect, wantAccounts: 2},
		{name: "future cache clock unresolved account permits fairness", model: "gpt-5.6-sol", affinityModel: "gpt-5.6-sol", cacheAdmittedAt: now.Add(time.Minute), unresolved: true, want: "account-b", wantDecision: codexRuntimeDecisionFairnessSelect, wantAccounts: 2},
		{name: "floor reached unresolved account permits fairness", model: "gpt-5.6-sol", affinityModel: "gpt-5.6-sol", cacheAdmittedAt: now.Add(-30 * time.Minute), unresolved: true, want: "account-b", wantDecision: codexRuntimeDecisionFairnessSelect, wantAccounts: 2},
		{name: "hard unresolved account fails closed", model: "gpt-5.6-sol", affinityModel: "gpt-5.6-sol", cacheAdmittedAt: now.Add(-time.Hour), unresolved: true, requiresAccount: true, wantErr: ErrCodexLeaseAuthorityMismatch},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			inventory := codex.Inventory{Accounts: []codex.LogicalAccount{
				frozenDispatchTestLogicalAccount("account-a", frozenDispatchCandidate("account-a", "candidate-a", "revision-a", codex.SourceSystem, false, now.Add(time.Hour))),
				frozenDispatchTestLogicalAccount("account-b", frozenDispatchCandidate("account-b", "candidate-b", "revision-b", codex.SourceSystem, false, now.Add(time.Hour))),
			}}
			snapshot := CodexLeaseRouteSnapshot{
				Classification:          CodexRestoredLaneUnseen,
				JournalGeneration:       1,
				AffinityPresent:         true,
				AffinityCacheAdmittedAt: test.cacheAdmittedAt,
				AffinityEffectiveModel:  test.affinityModel,
				AffinityRequiresAccount: test.requiresAccount,
				Provisional:             map[codex.AccountKey]int{"account-a": 1},
			}
			if !test.unresolved {
				snapshot.AffinityAccountKey = "account-a"
			}
			if test.bound {
				snapshot.Classification = CodexRestoredLaneCurrent
				snapshot.BoundAccountKey = "account-a"
				snapshot.BoundRequiresAccount = test.boundRequires
			}
			capacity := NewCodexCapacityLedger(func() time.Time { return now }, time.Hour)
			if test.hardZero {
				capacity.Observe(CapacityFact{AccountKey: "account-a", Bucket: CapacityBucketBase, Source: CapacitySourceHardLimit, ConnectionGeneration: 1, Sequence: 1, RemainingPct: 0, ObservedAt: now, Confidence: CapacityConfidenceAuthoritative})
			}
			handleAccount := test.want
			if handleAccount == "" {
				handleAccount = "account-b"
			}
			runtime := &codexHTTPRequestPlanTestRuntime{handle: &CodexLeaseRequestHandle{account: handleAccount}}
			factory := &CodexHTTPRequestPlanFactory{
				Inventory:         &codexHTTPRequestPlanTestInventory{inventory: inventory},
				Capacity:          capacity,
				Routes:            &codexHTTPRequestPlanTestSnapshotter{snapshot: snapshot},
				Runtime:           runtime,
				DefaultAccountKey: "account-b",
				Authority:         CodexLeaseAuthorityPolicy{ModeEpoch: 1, Authoritative: true},
				Now:               func() time.Time { return now },
			}

			encoded := frozenRequestBody(test.model, CodexRequestTurn, "private-body")
			if test.encryptedRequest {
				encoded = []byte(strings.TrimSuffix(string(encoded), "}") + `,"encrypted_content":"opaque"}`)
			}
			result, err := factory.Build(context.Background(), CodexHTTPRequestPlanInput{Encoded: encoded})
			if test.wantErr != nil {
				if !errors.Is(err, test.wantErr) {
					t.Fatalf("Build error = %v, want %v", err, test.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer result.Frozen.Release()
			accounts := result.Dispatch.Accounts()
			if len(accounts) == 0 || accounts[0].Choice().AccountKey != test.want {
				t.Fatalf("first dispatch account = %#v, want %q", accounts, test.want)
			}
			if len(accounts) != test.wantAccounts {
				t.Fatalf("dispatch account count = %d, want %d", len(accounts), test.wantAccounts)
			}
			if len(accounts) != 0 && accounts[0].decision != test.wantDecision {
				t.Fatalf("first dispatch decision = %q, want %q", accounts[0].decision, test.wantDecision)
			}
			if runtime.plan.RequiresAccountContinuity != test.wantContinuity {
				t.Fatalf("durable account continuity = %v, want %v", runtime.plan.RequiresAccountContinuity, test.wantContinuity)
			}
			if test.wantContinuity {
				for _, slot := range runtime.plan.Slots {
					if slot.AccountKey != "account-a" {
						t.Fatalf("durable continuity slots = %#v, want only account-a", runtime.plan.Slots)
					}
				}
			}
		})
	}
}

func TestCodexGPT56PromptCacheModelRecognisesOnlyInstalledPolicy(t *testing.T) {
	t.Parallel()
	tests := []struct {
		model string
		want  bool
	}{
		{model: "gpt-5.6-sol", want: true},
		{model: "gpt-5.6-sol[1m]", want: true},
		{model: "gpt-5.6"},
		{model: "gpt-5.6-private"},
		{model: "gpt-5.6-sol-extra"},
		{model: "GPT-5.6-SOL"},
		{model: " gpt-5.6-sol"},
	}
	for _, test := range tests {
		test := test
		t.Run(test.model, func(t *testing.T) {
			t.Parallel()
			if got := codexGPT56PromptCacheModel(test.model); got != test.want {
				t.Fatalf("codexGPT56PromptCacheModel(%q) = %v, want %v", test.model, got, test.want)
			}
		})
	}
}

func TestCodexHTTPRequestPlanFactoryPrefersExactBoundForPortableEncryptedInput(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 8, 10, 12, 0, 0, 0, time.UTC)
	inventory := codex.Inventory{Accounts: []codex.LogicalAccount{
		frozenDispatchTestLogicalAccount("account-a", frozenDispatchCandidate("account-a", "candidate-a", "revision-a", codex.SourceSystem, false, now.Add(time.Hour))),
		frozenDispatchTestLogicalAccount("account-b", frozenDispatchCandidate("account-b", "candidate-b", "revision-b", codex.SourceSystem, false, now.Add(time.Hour))),
	}}
	runtime := &codexHTTPRequestPlanTestRuntime{handle: &CodexLeaseRequestHandle{account: "account-b"}}
	factory := &CodexHTTPRequestPlanFactory{
		Inventory: &codexHTTPRequestPlanTestInventory{inventory: inventory},
		Routes: &codexHTTPRequestPlanTestSnapshotter{snapshot: CodexLeaseRouteSnapshot{
			Classification:          CodexRestoredLaneCurrent,
			BoundAccountKey:         "account-b",
			AffinityPresent:         true,
			AffinityAccountKey:      "account-a",
			AffinityCacheAdmittedAt: now.Add(-time.Minute),
			AffinityEffectiveModel:  "gpt-5.6-sol",
			JournalGeneration:       1,
		}},
		Runtime:           runtime,
		DefaultAccountKey: "account-a",
		Authority:         CodexLeaseAuthorityPolicy{ModeEpoch: 1, Authoritative: true},
		Now:               func() time.Time { return now },
	}
	encoded := []byte(strings.TrimSuffix(string(frozenRequestBody("gpt-5.6-sol", CodexRequestTurn, "private-body")), "}") + `,"encrypted_content":"opaque"}`)
	result, err := factory.Build(context.Background(), CodexHTTPRequestPlanInput{Encoded: encoded})
	if err != nil {
		t.Fatal(err)
	}
	defer result.Frozen.Release()
	accounts := result.Dispatch.Accounts()
	if len(accounts) != 1 || accounts[0].Choice().AccountKey != "account-b" || accounts[0].decision != codexRuntimeDecisionNone {
		t.Fatalf("hard exact-turn dispatch = %#v, want bound account-b only", accounts)
	}
	if runtime.plan.RequiresAccountContinuity {
		t.Fatal("encrypted input was incorrectly carried as durable account continuity")
	}
}

func TestCodexHTTPRequestPlanFactoryAdoptsAuthenticatedCallerContinuity(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 8, 25, 12, 0, 0, 0, time.UTC)
	account := frozenDispatchTestLogicalAccount(
		"account-a",
		frozenDispatchCandidate("account-a", "candidate-a", "revision-a", codex.SourceSystem, false, now.Add(time.Hour)),
	)
	runtime := &codexHTTPRequestPlanTestRuntime{handle: &CodexLeaseRequestHandle{account: "account-a"}}
	factory := &CodexHTTPRequestPlanFactory{
		Inventory: &codexHTTPRequestPlanTestInventory{inventory: codex.Inventory{Accounts: []codex.LogicalAccount{account}}},
		Routes: &codexHTTPRequestPlanTestSnapshotter{snapshot: CodexLeaseRouteSnapshot{
			JournalGeneration: 1,
		}},
		Runtime:           runtime,
		DefaultAccountKey: "account-a",
		Authority:         CodexLeaseAuthorityPolicy{ModeEpoch: 1, Authoritative: true},
		Now:               func() time.Time { return now },
	}
	body := []byte(strings.Replace(
		string(frozenRequestBody("gpt-5.6-sol", CodexRequestTurn, "private-body")),
		`,"input":`,
		`,"previous_response_id":"rescue-response","input":`,
		1,
	))
	bound, err := bindRuntimeCallerCredentials(bytes.Repeat([]byte{0x42}, sha256.Size), []NormalCallerCredentialV1{{
		Domain:    NormalCallerCodex,
		Bearer:    "caller-token",
		SubjectID: "account-a\x00candidate-a\x00revision-a",
	}})
	if err != nil {
		t.Fatal(err)
	}
	caller := RuntimeCallerAuthorityV1{
		SchemaVersion:     1,
		Kind:              "provider_branch_admission_consumed_v1",
		Domain:            NormalCallerCodex,
		SubjectID:         bound[0].SubjectID,
		BearerFingerprint: "fingerprint",
		IndexEpoch:        1,
		AdmissionID:       strings.Repeat("a", 32),
		SingleUseNonce:    strings.Repeat("b", 32),
		RequestNonce:      strings.Repeat("c", 32),
		Method:            http.MethodPost,
		RequestURI:        "/responses",
		ValidUntil:        time.Now().Add(time.Hour),
		ConsumptionDigest: "consumption",
		MAC:               "mac",
	}
	var prepared CodexPreparedHTTPRequest
	var buildErr error
	handler := normalWorkerHandler(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		prepared, buildErr = factory.Build(request.Context(), CodexHTTPRequestPlanInput{Encoded: body})
	}), bound)
	request := httptest.NewRequest(http.MethodPost, "http://cq.test/responses", nil)
	request = request.WithContext(withRuntimeCallerAuthority(request.Context(), caller))
	handler.ServeHTTP(httptest.NewRecorder(), request)
	if buildErr != nil {
		t.Fatalf("Build through bound normal caller: %v", buildErr)
	}
	defer prepared.Frozen.Release()
	accounts := prepared.Dispatch.Accounts()
	if len(accounts) != 1 || accounts[0].Choice().AccountKey != "account-a" {
		t.Fatalf("dispatch accounts = %#v, want authenticated account-a", accounts)
	}
	if !runtime.plan.RequiresAccountContinuity {
		t.Fatal("adopted rescue continuation was not durably account-bound")
	}
	if !runtime.plan.authenticatedCallerContinuity {
		t.Fatal("authenticated caller adoption was not carried into the durable request plan")
	}
}

func TestCodexHTTPRequestPlanFactoryCarriesAuthenticatedBoundRetryContinuity(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 8, 27, 5, 0, 0, 0, time.UTC)
	callerAccount := frozenDispatchTestLogicalAccount(
		"account-a",
		frozenDispatchCandidate("account-a", "candidate-a", "revision-a", codex.SourceSystem, false, now.Add(time.Hour)),
	)
	boundAccount := frozenDispatchTestLogicalAccount(
		"account-b",
		frozenDispatchCandidate("account-b", "candidate-b", "revision-b", codex.SourceSystem, false, now.Add(time.Hour)),
	)
	runtime := &codexHTTPRequestPlanTestRuntime{handle: &CodexLeaseRequestHandle{account: "account-b"}}
	factory := &CodexHTTPRequestPlanFactory{
		Inventory: &codexHTTPRequestPlanTestInventory{inventory: codex.Inventory{Accounts: []codex.LogicalAccount{callerAccount, boundAccount}}},
		Routes: &codexHTTPRequestPlanTestSnapshotter{snapshot: CodexLeaseRouteSnapshot{
			Classification:    CodexRestoredLaneCurrent,
			BoundAccountKey:   "account-b",
			JournalGeneration: 1,
		}},
		Runtime:           runtime,
		DefaultAccountKey: "account-a",
		Authority:         CodexLeaseAuthorityPolicy{ModeEpoch: 1, Authoritative: true},
		Now:               func() time.Time { return now },
	}
	body := []byte(strings.Replace(
		string(frozenRequestBody("gpt-5.6-sol", CodexRequestTurn, "private-body")),
		`,"input":`,
		`,"previous_response_id":"response-a","encrypted_content":"opaque","input":`,
		1,
	))
	bound, err := bindRuntimeCallerCredentials(bytes.Repeat([]byte{0x43}, sha256.Size), []NormalCallerCredentialV1{{
		Domain:    NormalCallerCodex,
		Bearer:    "caller-token",
		SubjectID: "account-a\x00candidate-a\x00revision-a",
	}})
	if err != nil {
		t.Fatal(err)
	}
	caller := RuntimeCallerAuthorityV1{
		SchemaVersion:     1,
		Kind:              "provider_branch_admission_consumed_v1",
		Domain:            NormalCallerCodex,
		SubjectID:         bound[0].SubjectID,
		BearerFingerprint: "fingerprint",
		IndexEpoch:        1,
		AdmissionID:       strings.Repeat("a", 32),
		SingleUseNonce:    strings.Repeat("b", 32),
		RequestNonce:      strings.Repeat("c", 32),
		Method:            http.MethodPost,
		RequestURI:        "/responses",
		ValidUntil:        time.Now().Add(time.Hour),
		ConsumptionDigest: "consumption",
		MAC:               "mac",
	}
	var prepared CodexPreparedHTTPRequest
	var buildErr error
	handler := normalWorkerHandler(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		prepared, buildErr = factory.Build(request.Context(), CodexHTTPRequestPlanInput{Encoded: body})
	}), bound)
	request := httptest.NewRequest(http.MethodPost, "http://cq.test/responses", nil)
	request = request.WithContext(withRuntimeCallerAuthority(request.Context(), caller))
	handler.ServeHTTP(httptest.NewRecorder(), request)
	if buildErr != nil {
		t.Fatalf("Build through bound normal caller: %v", buildErr)
	}
	defer prepared.Frozen.Release()
	accounts := prepared.Dispatch.Accounts()
	if len(accounts) != 1 || accounts[0].Choice().AccountKey != "account-b" {
		t.Fatalf("bound retry dispatch = %#v, want account-b", accounts)
	}
	if !runtime.plan.RequiresAccountContinuity || !runtime.plan.authenticatedCallerContinuity {
		t.Fatalf("bound retry continuity = required %t authenticated %t, want true/true", runtime.plan.RequiresAccountContinuity, runtime.plan.authenticatedCallerContinuity)
	}
}

func TestCodexHTTPRequestPlanFactoryPreservesAuthenticatedContinuationAcrossSessionPool(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 8, 28, 9, 0, 0, 0, time.UTC)
	privateSubject := "private-system-account"
	privateCandidate := "private-system-candidate"
	privateRevision := "private-system-revision"
	callerAccount := frozenDispatchTestLogicalAccount(
		codex.AccountKey(privateSubject),
		frozenDispatchCandidate(codex.AccountKey(privateSubject), codex.CandidateID(privateCandidate), codex.Revision(privateRevision), codex.SourceSystem, false, now.Add(time.Hour)),
	)
	boundAccount := frozenDispatchTestLogicalAccount(
		"account-b",
		frozenDispatchCandidate("account-b", "candidate-b", "revision-b", codex.SourceManaged, false, now.Add(time.Hour)),
	)
	runtime := &codexHTTPRequestPlanTestRuntime{handle: &CodexLeaseRequestHandle{account: "account-b"}}
	factory := &CodexHTTPRequestPlanFactory{
		Inventory: &codexHTTPRequestPlanTestInventory{inventory: codex.Inventory{Accounts: []codex.LogicalAccount{callerAccount, boundAccount}}},
		Routes: &codexHTTPRequestPlanTestSnapshotter{snapshot: CodexLeaseRouteSnapshot{
			Classification:        CodexRestoredLaneCurrent,
			BoundAccountKey:       "account-b",
			BoundIdentity:         CodexJournalRecordIdentity{LaneDigest: "lane", TurnDigest: "turn", ModeEpoch: 1, Authoritative: true},
			BoundRecordGeneration: 1,
			JournalGeneration:     1,
		}},
		Runtime:           runtime,
		DefaultAccountKey: "account-b",
		Authority:         CodexLeaseAuthorityPolicy{ModeEpoch: 1, Authoritative: true},
		Now:               func() time.Time { return now },
	}
	key := []byte("01234567890123456789012345678901")
	factory.SessionPolicy = NewSessionPolicyResolver(key, routingPolicyV2ForTest(RoutingPolicyV1{
		SchemaVersion: 1, AuthorityGeneration: 1, RoutingGeneration: 7, EffectiveGeneration: 1,
		Pools:           []AccountPoolV1{{Name: "pool-b", Members: []codex.AccountKey{"account-b"}}},
		SessionBindings: []SessionBindingV1{{SessionDigest: keyedSessionDigest(key, []byte("session")), Pool: "pool-b"}},
	}))
	factory.DispatchPermits = &sessionPolicyPermitRecorder{}
	caller := RuntimeCallerAuthorityV1{
		Domain: NormalCallerCodex, SubjectID: privateSubject, IndexEpoch: 42, ConsumptionDigest: strings.Repeat("a", 64),
	}
	ctx, diagnostics := withRouteDiagnostics(context.Background())
	ctx = withRuntimeCallerAuthority(ctx, caller)
	ctx = withRuntimeCallerIdentity(ctx, privateSubject+"\x00"+privateCandidate+"\x00"+privateRevision)

	prepared, err := factory.Build(ctx, CodexHTTPRequestPlanInput{
		Encoded: frozenRequestBody("gpt-5.6-sol", CodexRequestTurn, "tool result without repeated turn state"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer prepared.Frozen.Release()
	accounts := prepared.Dispatch.Accounts()
	if len(accounts) != 1 || accounts[0].Choice().AccountKey != "account-b" {
		t.Fatalf("continuation dispatch = %#v, want pool-bound account-b", accounts)
	}
	if !runtime.plan.RequiresAccountContinuity || !runtime.plan.authenticatedCallerContinuity {
		t.Fatalf("pool continuation = required %t authenticated %t, want true/true", runtime.plan.RequiresAccountContinuity, runtime.plan.authenticatedCallerContinuity)
	}
	event := RouteEvent{Provider: "codex"}
	event.applyRouteDiagnostics(diagnostics)
	if event.CallerDomain != string(NormalCallerCodex) || event.CallerIdentityPresent == nil || !*event.CallerIdentityPresent {
		t.Fatalf("caller trace = %#v, want Codex caller with identity", event)
	}
	if event.CallerContinuityMapped == nil || !*event.CallerContinuityMapped || event.CallerRoutingMapped == nil || *event.CallerRoutingMapped {
		t.Fatalf("caller mapping trace = %#v, want continuity=true routing=false", event)
	}
	if event.CallerIndexEpoch != 42 {
		t.Fatalf("caller index epoch = %d, want 42", event.CallerIndexEpoch)
	}
	encoded, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{privateSubject, privateCandidate, privateRevision} {
		if strings.Contains(string(encoded), private) {
			t.Fatalf("caller trace exposed private value %q: %s", private, encoded)
		}
	}
}

func TestCodexHTTPRequestPlanFactoryRejectsStalePoolPolicy(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	key := []byte("01234567890123456789012345678901")
	policy := RoutingPolicyV2{
		SchemaVersion: 2, AuthorityGeneration: 1, RoutingGeneration: 1, EffectiveGeneration: 1,
		Pools:           []AccountPoolV2{{ID: testPoolIDA, Name: "Ordinary", Members: []codex.AccountKey{"ordinary"}}},
		SessionBindings: []SessionBindingV2{{SessionDigest: keyedSessionDigest(key, []byte("session")), PoolID: testPoolIDA}},
	}
	runtime := &codexHTTPRequestPlanTestRuntime{handle: &CodexLeaseRequestHandle{account: "ordinary"}}
	factory := &CodexHTTPRequestPlanFactory{
		Inventory: &codexHTTPRequestPlanTestInventory{inventory: codex.Inventory{Accounts: []codex.LogicalAccount{
			frozenDispatchTestLogicalAccount("ordinary", frozenDispatchCandidate("ordinary", "candidate-ordinary", "revision", codex.SourceManaged, false, now.Add(time.Hour))),
		}}},
		Routes:  &codexHTTPRequestPlanTestSnapshotter{snapshot: CodexLeaseRouteSnapshot{Classification: CodexRestoredLaneUnseen, JournalGeneration: 1}},
		Runtime: runtime, DefaultAccountKey: "ordinary",
		SessionPolicy: NewSessionPolicyResolver(key, policy), DispatchPermits: &sessionPolicyPermitRecorder{},
		Authority: CodexLeaseAuthorityPolicy{ModeEpoch: 1, Authoritative: true}, Now: func() time.Time { return now },
	}
	factory.operations.buildDispatch = func(ctx context.Context, input CodexFrozenDispatchInput) (CodexFrozenDispatchPlan, error) {
		advanceRoutingPolicy(&policy)
		factory.SessionPolicy.Replace(policy)
		return BuildCodexFrozenDispatchPlan(ctx, input)
	}
	ctx := withRuntimeCallerAuthority(context.Background(), RuntimeCallerAuthorityV1{
		Domain: NormalCallerLocal, SubjectID: "local", ConsumptionDigest: strings.Repeat("a", 64),
	})
	prepared, err := factory.Build(ctx, CodexHTTPRequestPlanInput{Encoded: frozenRequestBody("gpt-6-sol", CodexRequestTurn, "full history")})
	if prepared.Frozen != nil {
		prepared.Frozen.Release()
	}
	var planErr *CodexHTTPRequestPlanError
	if !errors.As(err, &planErr) || planErr.Reason != CodexRequestFailureSessionPolicyUnavailable {
		t.Fatalf("concurrent routing policy update returned %v, want session policy unavailable", err)
	}
}

func TestCodexHTTPRequestPlanFactoryFreezesPortableFallbacksAfterPoolAndCapabilityFiltering(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	key := []byte("01234567890123456789012345678901")
	predicate := CapabilityPredicateCoreV1{
		SchemaVersion: 1, Capability: "model.invoke", ProductSurface: string(NormalCallerLocal),
		AccessPath: "responses", AuthMode: "oauth", RequestedModel: "gpt-5", EffectiveModel: "gpt-5",
	}

	for _, test := range []struct {
		name   string
		policy RoutingPolicyV2
	}{
		{
			name: "pool exclusion",
			policy: RoutingPolicyV2{
				SchemaVersion: 2, AuthorityGeneration: 1, RoutingGeneration: 7, EffectiveGeneration: 7,
				Pools:           []AccountPoolV2{{ID: testPoolIDA, Name: "pool", Members: []codex.AccountKey{"account-a", "account-b"}}},
				SessionBindings: []SessionBindingV2{{SessionDigest: keyedSessionDigest(key, []byte("session")), PoolID: testPoolIDA}},
			},
		},
		{
			name: "capability exclusion",
			policy: RoutingPolicyV2{
				SchemaVersion: 2, AuthorityGeneration: 1, RoutingGeneration: 7, EffectiveGeneration: 7,
				Pools:                []AccountPoolV2{{ID: testPoolIDA, Name: "pool", Members: []codex.AccountKey{"account-a", "account-b", "account-c"}}},
				SessionBindings:      []SessionBindingV2{{SessionDigest: keyedSessionDigest(key, []byte("session")), PoolID: testPoolIDA}},
				CapabilityPool:       testPoolIDA,
				CapabilityPredicates: []CapabilityPredicateCoreV1{predicate},
				CapabilityRoutingEvidence: []CapabilityRoutingEvidenceV1{
					capabilityEvidenceForTest("account-a", "private-account-account-a", predicate, "a", nil, CapabilityEvidenceEligible, 7, now),
					capabilityEvidenceForTest("account-b", "private-account-account-b", predicate, "b", nil, CapabilityEvidenceEligible, 7, now),
					capabilityEvidenceForTest("account-c", "private-account-account-c", predicate, "c", nil, CapabilityEvidenceIneligible, 7, now),
				},
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			inventory := codex.Inventory{Accounts: []codex.LogicalAccount{
				frozenDispatchTestLogicalAccount("account-a", frozenDispatchCandidate("account-a", "candidate-a", "revision-a", codex.SourceSystem, false, now.Add(time.Hour))),
				frozenDispatchTestLogicalAccount("account-b", frozenDispatchCandidate("account-b", "candidate-b", "revision-b", codex.SourceSystem, false, now.Add(time.Hour))),
				frozenDispatchTestLogicalAccount("account-c", frozenDispatchCandidate("account-c", "candidate-c", "revision-c", codex.SourceSystem, false, now.Add(time.Hour))),
			}}
			runtime := &codexHTTPRequestPlanTestRuntime{handle: &CodexLeaseRequestHandle{account: "account-a"}}
			permits := &sessionPolicyPermitRecorder{}
			factory := &CodexHTTPRequestPlanFactory{
				Inventory: &codexHTTPRequestPlanTestInventory{inventory: inventory},
				Routes: &codexHTTPRequestPlanTestSnapshotter{snapshot: CodexLeaseRouteSnapshot{
					JournalGeneration: 1, BoundAccountKey: "account-a",
				}},
				Runtime:           runtime,
				DefaultAccountKey: "account-a",
				Authority:         CodexLeaseAuthorityPolicy{ModeEpoch: 1, Authoritative: true},
				Now:               func() time.Time { return now },
				SessionPolicy:     NewSessionPolicyResolver(key, test.policy),
				DispatchPermits:   permits,
			}
			ctx := withRuntimeCallerAuthority(context.Background(), RuntimeCallerAuthorityV1{
				Domain: NormalCallerLocal, SubjectID: "local", ConsumptionDigest: strings.Repeat("a", 64),
			})

			prepared, err := factory.Build(ctx, CodexHTTPRequestPlanInput{
				Encoded: frozenRequestBody("gpt-5", CodexRequestTurn, "private-body"),
			})
			if err != nil {
				t.Fatal(err)
			}
			defer prepared.Frozen.Release()
			ordinary := prepared.Dispatch.Accounts()
			fallbacks := prepared.Dispatch.AccountUnavailableFallbacks()
			if len(ordinary) != 1 || ordinary[0].Choice().AccountKey != "account-a" {
				t.Fatalf("ordinary dispatch = %#v, want only bound account-a", ordinary)
			}
			if len(fallbacks) != 1 || fallbacks[0].Choice().AccountKey != "account-b" {
				t.Fatalf("fallbacks = %#v, want only account-b", fallbacks)
			}
			if got, want := prepared.Dispatch.probe.routeCount, uint32(len(ordinary)+len(fallbacks)); got != want {
				t.Fatalf("installed probe route count = %d, want %d", got, want)
			}
			if reset := prepared.Dispatch.AccountUnavailableResetCandidates(); !slices.Equal(reset, []codex.AccountKey{"account-b"}) {
				t.Fatalf("reset candidates = %v, want only account-b", reset)
			}
			wantSlots := []CodexLeaseAttemptSlotPlan{
				{AccountKey: "account-a", CandidateID: "candidate-a", Kind: CodexAttemptSlotDirect},
				{AccountKey: "account-b", CandidateID: "candidate-b", Kind: CodexAttemptSlotDirect},
			}
			if !reflect.DeepEqual(runtime.plan.Slots, wantSlots) {
				t.Fatalf("lease slots = %#v, want %#v", runtime.plan.Slots, wantSlots)
			}
			if len(permits.requests) != 1 || !slices.Equal(permits.requests[0].AllowedAccounts, []codex.AccountKey{"account-a", "account-b"}) {
				t.Fatalf("permit requests = %#v", permits.requests)
			}
		})
	}
}

func TestCodexHTTPRequestAccountUnavailablePortableRejectsProviderContinuationState(t *testing.T) {
	for _, test := range []struct {
		name     string
		protocol CodexProtocolRequest
		want     bool
	}{
		{name: "portable", want: true},
		{name: "explicit empty previous response", protocol: CodexProtocolRequest{HasPreviousResponseID: true}},
		{name: "previous response", protocol: CodexProtocolRequest{PreviousResponseID: "response", HasPreviousResponseID: true}},
		{name: "turn state", protocol: CodexProtocolRequest{HasTurnState: true}},
		{name: "encrypted state", protocol: CodexProtocolRequest{HasEncryptedState: true}, want: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := codexHTTPRequestAccountUnavailablePortable(test.protocol); got != test.want {
				t.Fatalf("portable = %t, want %t", got, test.want)
			}
		})
	}
}

func TestCodexHTTPRequestPlanFactoryDetachesPortableQuotaExhaustedBoundAcrossTransports(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	capacity := NewCodexCapacityLedger(func() time.Time { return now }, time.Hour)
	frozenDispatchObserveCapacity(t, capacity, "cyber-low", CapacityBucketBase, 1, now)
	frozenDispatchObserveCapacity(t, capacity, "cyber-high", CapacityBucketBase, 100, now)
	frozenDispatchObserveCapacity(t, capacity, "unpooled", CapacityBucketBase, 99, now)
	inventory := codex.Inventory{Accounts: []codex.LogicalAccount{
		frozenDispatchTestLogicalAccount("cyber-low", frozenDispatchCandidate("cyber-low", "candidate-low", "revision-low", codex.SourceSystem, false, now.Add(time.Hour))),
		frozenDispatchTestLogicalAccount("cyber-high", frozenDispatchCandidate("cyber-high", "candidate-high", "revision-high", codex.SourceExternal, false, now.Add(time.Hour))),
		frozenDispatchTestLogicalAccount("unpooled", frozenDispatchCandidate("unpooled", "candidate-unpooled", "revision-unpooled", codex.SourceExternal, false, now.Add(time.Hour))),
	}}
	key := []byte("01234567890123456789012345678901")
	policy := RoutingPolicyV2{
		SchemaVersion: 2, AuthorityGeneration: 1, RoutingGeneration: 7, EffectiveGeneration: 1,
		Pools: []AccountPoolV2{{ID: testPoolIDA, Name: "Cyber", Value: 10, Members: []codex.AccountKey{"cyber-low", "cyber-high"}}},
	}

	for _, transport := range []string{"http", "websocket"} {
		t.Run(transport, func(t *testing.T) {
			runtime := &codexHTTPRequestPlanTestRuntime{handle: &CodexLeaseRequestHandle{account: "unpooled"}}
			factory := &CodexHTTPRequestPlanFactory{
				Inventory: &codexHTTPRequestPlanTestInventory{inventory: inventory},
				Capacity:  capacity,
				Routes: &codexHTTPRequestPlanTestSnapshotter{snapshot: CodexLeaseRouteSnapshot{
					Classification:            CodexRestoredLaneCurrent,
					JournalGeneration:         2,
					BoundAccountKey:           "cyber-low",
					BoundIdentity:             CodexJournalRecordIdentity{LaneDigest: "lane", TurnDigest: "turn", ModeEpoch: 1, Authoritative: true},
					BoundRecordGeneration:     1,
					AffinityAccountKey:        "cyber-low",
					QuotaExhaustedAccountKeys: []codex.AccountKey{"cyber-low"},
				}},
				Runtime:           runtime,
				SessionPolicy:     NewSessionPolicyResolver(key, policy),
				DefaultAccountKey: "unpooled",
				Authority:         CodexLeaseAuthorityPolicy{ModeEpoch: 1, Authoritative: true},
				Now:               func() time.Time { return now },
				TransportKind:     transport,
			}
			caller := RuntimeCallerAuthorityV1{Domain: NormalCallerCodex, SubjectID: "cyber-low", IndexEpoch: 1}
			ctx := withRuntimeCallerAuthority(context.Background(), caller)
			ctx = withRuntimeCallerIdentity(ctx, "cyber-low\x00candidate-low\x00revision-low")

			prepared, err := factory.Build(ctx, CodexHTTPRequestPlanInput{
				Encoded: frozenRequestBody("gpt-5.6-sol", CodexRequestTurn, "portable-request"),
			})
			if err != nil {
				t.Fatal(err)
			}
			defer prepared.Frozen.Release()
			accounts := prepared.Dispatch.Accounts()
			if len(accounts) == 0 || accounts[0].Choice().AccountKey != "unpooled" {
				t.Fatalf("dispatch accounts = %#v, want unpooled first", accounts)
			}
			if runtime.plan.RequiresAccountContinuity || runtime.plan.authenticatedCallerContinuity {
				t.Fatalf("portable exhausted continuity = required %t authenticated %t", runtime.plan.RequiresAccountContinuity, runtime.plan.authenticatedCallerContinuity)
			}
		})
	}
}

func TestCodexHTTPRequestPlanFactoryKeepsFallbackForRewrittenModel(t *testing.T) {
	t.Parallel()

	runtime := &codexHTTPRequestPlanTestRuntime{handle: &CodexLeaseRequestHandle{account: "bound"}}
	factory := codexHTTPRequestPlanTestFactory(runtime)
	now := factory.Now()
	var inventory codex.Inventory
	for _, key := range []codex.AccountKey{"bound", "fallback", "native"} {
		account := frozenDispatchTestLogicalAccount(key,
			frozenDispatchCandidate(key, "candidate", "revision", codex.SourceExternal, false, now.Add(time.Hour)))
		if key != "native" {
			account.Identity.PlanType = "plus"
		}
		inventory.Accounts = append(inventory.Accounts, account)
	}
	factory.Inventory = &codexHTTPRequestPlanTestInventory{inventory: inventory}
	factory.Routes = &codexHTTPRequestPlanTestSnapshotter{snapshot: CodexLeaseRouteSnapshot{
		JournalGeneration: 1, BoundAccountKey: "bound",
	}}
	factory.Capacity = NewCodexCapacityLedger(factory.Now, quotaSnapshotMaxAge)
	frozenDispatchObserveCapacity(t, factory.Capacity, "fallback", CapacityBucketBase, 66, now)
	factory.Capacity.ObserveQuotaSnapshot("native", QuotaSnapshot{
		FetchedAt: now,
		Result: quota.Result{Windows: map[quota.WindowName]quota.Window{
			quota.WindowName("7d:" + codexSparkModel): {RemainingPct: 28, ResetAtUnix: now.Add(time.Hour).Unix()},
		}},
	})

	prepared, err := factory.Build(context.Background(), CodexHTTPRequestPlanInput{
		Encoded: frozenRequestBody(codexSparkModel, CodexRequestTurn, "full history"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer prepared.Frozen.Release()
	if choice := prepared.Dispatch.Accounts()[0].Choice(); choice.AccountKey != "bound" || choice.EffectiveModel != codexFallbackModel {
		t.Fatalf("primary = %+v, want bound account and rewritten model", choice)
	}
	if fallback := prepared.Dispatch.AccountUnavailableFallbacks(); len(fallback) != 1 || fallback[0].Choice().AccountKey != "fallback" {
		t.Fatalf("fallbacks = %+v, want the account supporting the rewritten route", fallback)
	}
	if reset := prepared.Dispatch.AccountUnavailableResetCandidates(); !slices.Equal(reset, []codex.AccountKey{"fallback"}) {
		t.Fatalf("reset candidates = %v, want only fallback", reset)
	}
}

func TestCodexHTTPRequestPlanFactoryFreezesDetachedFullCreateResetCandidates(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	for _, test := range []struct {
		name           string
		accounts       []codex.AccountKey
		unavailable    []codex.AccountKey
		quotaExhausted []codex.AccountKey
		want           []codex.AccountKey
	}{
		{name: "eligible alternate", accounts: []codex.AccountKey{"account-a", "account-b"}, want: []codex.AccountKey{"account-b"}},
		{name: "only selected account", accounts: []codex.AccountKey{"account-a"}},
		{name: "request unavailable remains retryable", accounts: []codex.AccountKey{"account-a", "account-b"}, unavailable: []codex.AccountKey{"account-b"}, want: []codex.AccountKey{"account-b"}},
		{name: "alternate quota exhausted", accounts: []codex.AccountKey{"account-a", "account-b"}, quotaExhausted: []codex.AccountKey{"account-b"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			inventory := codex.Inventory{Accounts: make([]codex.LogicalAccount, 0, len(test.accounts))}
			for _, account := range test.accounts {
				inventory.Accounts = append(inventory.Accounts, frozenDispatchTestLogicalAccount(
					account,
					frozenDispatchCandidate(account, codex.CandidateID("candidate-"+string(account)), codex.Revision("revision-"+string(account)), codex.SourceSystem, false, now.Add(time.Hour)),
				))
			}
			runtime := &codexHTTPRequestPlanTestRuntime{handle: &CodexLeaseRequestHandle{account: "account-a"}}
			factory := &CodexHTTPRequestPlanFactory{
				Inventory: &codexHTTPRequestPlanTestInventory{inventory: inventory},
				Routes: &codexHTTPRequestPlanTestSnapshotter{snapshot: CodexLeaseRouteSnapshot{
					JournalGeneration: 1, BoundAccountKey: "account-a", UnavailableAccountKeys: test.unavailable, QuotaExhaustedAccountKeys: test.quotaExhausted,
				}},
				Runtime:           runtime,
				DefaultAccountKey: "account-a",
				Authority:         CodexLeaseAuthorityPolicy{ModeEpoch: 1, Authoritative: true},
				Now:               func() time.Time { return now },
			}
			body := []byte(strings.TrimSuffix(string(frozenRequestBody("gpt-5", CodexRequestTurn, "private-body")), "}") + `,"previous_response_id":"response-a"}`)

			prepared, err := factory.Build(context.Background(), CodexHTTPRequestPlanInput{Encoded: body})
			if err != nil {
				t.Fatal(err)
			}
			defer prepared.Frozen.Release()
			if got := prepared.Dispatch.AccountUnavailableFallbacks(); len(got) != 0 {
				t.Fatalf("nonportable fallbacks = %#v, want none", got)
			}
			got := prepared.Dispatch.AccountUnavailableResetCandidates()
			if !slices.Equal(got, test.want) {
				t.Fatalf("reset candidates = %v, want %v", got, test.want)
			}
			if len(got) != 0 {
				got[0] = "mutated"
				if reread := prepared.Dispatch.AccountUnavailableResetCandidates(); !slices.Equal(reread, test.want) {
					t.Fatalf("reset candidates aliased caller memory: %v", reread)
				}
			}
		})
	}
}

func TestCodexHTTPRequestPlanFactoryProbesOneQuotaExhaustedAccount(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	inventory := codex.Inventory{Accounts: []codex.LogicalAccount{
		frozenDispatchTestLogicalAccount("account-a", frozenDispatchCandidate("account-a", "candidate-a", "revision-a", codex.SourceSystem, false, now.Add(time.Hour))),
		frozenDispatchTestLogicalAccount("account-b", frozenDispatchCandidate("account-b", "candidate-b", "revision-b", codex.SourceSystem, false, now.Add(time.Hour))),
	}}
	for _, test := range []struct {
		name           string
		quotaExhausted []codex.AccountKey
		overload       bool
		wantProbe      bool
		wantAccount    codex.AccountKey
	}{
		{name: "unexhausted alternate", quotaExhausted: []codex.AccountKey{"account-a"}, wantAccount: "account-b"},
		{name: "all exhausted", quotaExhausted: []codex.AccountKey{"account-a", "account-b"}, wantProbe: true, wantAccount: "account-b"},
		{name: "unexhausted alternate overloaded", quotaExhausted: []codex.AccountKey{"account-a"}, overload: true, wantProbe: true, wantAccount: "account-a"},
	} {
		t.Run(test.name, func(t *testing.T) {
			runtime := &codexHTTPRequestPlanTestRuntime{handle: &CodexLeaseRequestHandle{account: test.wantAccount}}
			capacity := NewCodexCapacityLedger(func() time.Time { return now }, time.Hour)
			if test.overload {
				frozenDispatchObserveCapacity(t, capacity, "account-a", CapacityBucketBase, 61, now)
				frozenDispatchObserveCapacity(t, capacity, "account-b", CapacityBucketBase, 57, now)
				capacity.observeRouteOverload(RouteChoice{AccountKey: "account-b", EffectiveModel: "gpt-5"}, now.Add(time.Minute))
			}
			factory := &CodexHTTPRequestPlanFactory{
				Inventory: &codexHTTPRequestPlanTestInventory{inventory: inventory},
				Routes: &codexHTTPRequestPlanTestSnapshotter{snapshot: CodexLeaseRouteSnapshot{
					Classification: CodexRestoredLaneUnseen, JournalGeneration: 1, QuotaExhaustedAccountKeys: test.quotaExhausted,
				}},
				Runtime:           runtime,
				Capacity:          capacity,
				TransportKind:     "websocket",
				DefaultAccountKey: "account-b",
				Authority:         CodexLeaseAuthorityPolicy{ModeEpoch: 1, Authoritative: true},
				Now:               func() time.Time { return now },
			}

			prepared, err := factory.Build(context.Background(), CodexHTTPRequestPlanInput{
				Encoded: frozenRequestBody("gpt-5", CodexRequestTurn, "private-body"),
			})
			if err != nil {
				t.Fatal(err)
			}
			defer prepared.Frozen.Release()
			accounts := prepared.Dispatch.Accounts()
			if len(accounts) != 1 || accounts[0].Choice().AccountKey != test.wantAccount {
				t.Fatalf("dispatch accounts = %#v, want only %s", accounts, test.wantAccount)
			}
			if runtime.plan.QuotaExhaustionProbe != test.wantProbe {
				t.Fatalf("quota exhaustion probe = %t, want %t", runtime.plan.QuotaExhaustionProbe, test.wantProbe)
			}
			if slots := runtime.plan.Slots; len(slots) != 1 || slots[0].AccountKey != test.wantAccount {
				t.Fatalf("lease slots = %#v, want only %s", slots, test.wantAccount)
			}
		})
	}
}

func TestCodexHTTPRequestPlanFactoryScopesAuthUnavailableToAdmittedPortableReset(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	inventory := codex.Inventory{Accounts: []codex.LogicalAccount{
		frozenDispatchTestLogicalAccount("account-a", frozenDispatchCandidate("account-a", "candidate-a", "revision-a", codex.SourceSystem, false, now.Add(time.Hour))),
		frozenDispatchTestLogicalAccount("account-b", frozenDispatchCandidate("account-b", "candidate-b", "revision-b", codex.SourceSystem, false, now.Add(time.Hour))),
	}}
	for _, test := range []struct {
		name            string
		restartableHead bool
		want            codex.AccountKey
	}{
		{name: "admitted reset excludes unavailable account", want: "account-b"},
		{name: "rejected retry may retry recovered account", restartableHead: true, want: "account-a"},
	} {
		t.Run(test.name, func(t *testing.T) {
			runtime := &codexHTTPRequestPlanTestRuntime{handle: &CodexLeaseRequestHandle{account: test.want}}
			snapshot := CodexLeaseRouteSnapshot{
				JournalGeneration:     1,
				RestartableFailedHead: test.restartableHead,
				UnavailableAccountKeys: []codex.AccountKey{
					"account-a",
				},
			}
			if !test.restartableHead {
				snapshot.Classification = CodexRestoredLaneCurrent
				snapshot.BoundAccountKey = "account-a"
				snapshot.AffinityPresent = true
				snapshot.AffinityAccountKey = "account-a"
			}
			factory := &CodexHTTPRequestPlanFactory{
				Inventory:         &codexHTTPRequestPlanTestInventory{inventory: inventory},
				Routes:            &codexHTTPRequestPlanTestSnapshotter{snapshot: snapshot},
				Runtime:           runtime,
				DefaultAccountKey: "account-a",
				Authority:         CodexLeaseAuthorityPolicy{ModeEpoch: 1, Authoritative: true},
				Now:               func() time.Time { return now },
			}

			prepared, err := factory.Build(context.Background(), CodexHTTPRequestPlanInput{
				Encoded: frozenRequestBody("gpt-5", CodexRequestTurn, "private-body"),
			})
			if err != nil {
				t.Fatal(err)
			}
			defer prepared.Frozen.Release()
			accounts := prepared.Dispatch.Accounts()
			if len(accounts) == 0 || accounts[0].Choice().AccountKey != test.want {
				t.Fatalf("dispatch accounts = %#v, want %s first", accounts, test.want)
			}
			if runtime.plan.QuotaExhaustionProbe {
				t.Fatal("auth-unavailable reset was marked as quota probe")
			}
		})
	}
}

func TestCodexHTTPRequestPlanFactoryRoutesAuthenticatedUnstableCallerThroughPinnedAccount(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 8, 28, 10, 0, 0, 0, time.UTC)
	callerAccount := frozenDispatchTestLogicalAccount(
		"unstable-caller",
		frozenDispatchCandidate("unstable-caller", "system-candidate", "system-revision", codex.SourceSystem, false, now.Add(time.Hour)),
	)
	callerAccount.Unstable = true
	routingAccount := frozenDispatchTestLogicalAccount(
		"managed-route",
		frozenDispatchCandidate("managed-route", "managed-candidate", "managed-revision", codex.SourceManaged, true, now.Add(time.Hour)),
	)
	runtime := &codexHTTPRequestPlanTestRuntime{handle: &CodexLeaseRequestHandle{account: "managed-route"}}
	factory := &CodexHTTPRequestPlanFactory{
		Inventory: &codexHTTPRequestPlanTestInventory{inventory: codex.Inventory{Accounts: []codex.LogicalAccount{callerAccount, routingAccount}}},
		Routes: &codexHTTPRequestPlanTestSnapshotter{snapshot: CodexLeaseRouteSnapshot{
			JournalGeneration: 1,
		}},
		Runtime:           runtime,
		DefaultAccountKey: "managed-route",
		PinnedAccountKey:  "managed-route",
		Authority:         CodexLeaseAuthorityPolicy{ModeEpoch: 1, Authoritative: true},
		Now:               func() time.Time { return now },
	}
	ctx := withRuntimeCallerAuthority(context.Background(), RuntimeCallerAuthorityV1{Domain: NormalCallerCodex})
	ctx = withRuntimeCallerIdentity(ctx, "unstable-caller\x00system-candidate\x00system-revision")

	prepared, err := factory.Build(ctx, CodexHTTPRequestPlanInput{
		Encoded: frozenRequestBody("gpt-5", CodexRequestTurn, "private-body"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer prepared.Frozen.Release()
	accounts := prepared.Dispatch.Accounts()
	if len(accounts) != 1 || accounts[0].Choice().AccountKey != "managed-route" {
		t.Fatalf("dispatch = %#v, want pinned managed route", accounts)
	}
	if runtime.calls != 1 || runtime.plan.InitialSlot == 0 || runtime.plan.Slots[runtime.plan.InitialSlot-1].AccountKey != "managed-route" {
		t.Fatalf("lease begin = calls %d plan %#v, want pinned managed route", runtime.calls, runtime.plan)
	}
}

func TestCodexHTTPRequestPlanFactorySurvivesCallerRevisionRotation(t *testing.T) {
	t.Parallel()
	coordinator, _, _ := openCodexLeaseRuntimeTestCoordinator(t)
	runtimeLease := newCodexLeaseRuntimeTest(t, coordinator)
	factory := codexHTTPRequestPlanTestFactory(runtimeLease)
	factory.Routes = coordinator
	factory.Authority = CodexLeaseAuthorityPolicy{ModeEpoch: 9, Authoritative: true}
	ctx := withRuntimeCallerAuthority(context.Background(), RuntimeCallerAuthorityV1{Domain: NormalCallerCodex})
	ctx = withRuntimeCallerIdentity(ctx, "account\x00candidate\x00revision")

	first, err := factory.Build(ctx, CodexHTTPRequestPlanInput{
		Encoded: frozenRequestBody("gpt-5", CodexRequestTurn, "first request"),
	})
	if err != nil {
		t.Fatal(err)
	}
	first.Frozen.Release()
	admitted, err := first.leaseHandle.MarkDispatchedContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	admitted, err = admitted.AdmitWebSocketContext(ctx, CodexWebSocketAdmissionEvidence{
		DownstreamGeneration: 1,
		UpstreamGeneration:   1,
		TurnState:            "private-websocket-turn-state",
		HasTurnState:         true,
	})
	if err != nil {
		t.Fatal(err)
	}
	admitted, err = admitted.ProviderCompleted(CodexHTTPCompletionEvidence{
		CodexHTTPResponseEvidence: CodexHTTPResponseEvidence{
			ResponseAnchor:    "response-a",
			HasResponseAnchor: true,
		},
		EndTurn: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admitted.Drain(); err != nil {
		t.Fatal(err)
	}
	factory.Inventory.(*codexHTTPRequestPlanTestInventory).inventory.Accounts[0].Candidates[0].Revision = "refreshed-revision"

	continuationBody := frozenRequestBody("gpt-5", CodexRequestTurn, "tool result")
	continuation, err := factory.Build(ctx, CodexHTTPRequestPlanInput{Encoded: continuationBody})
	if err != nil {
		var planErr *CodexHTTPRequestPlanError
		if errors.As(err, &planErr) {
			t.Fatalf("continuation after WebSocket turn-state admission = stage %s reason %s", planErr.Code, planErr.Reason)
		}
		t.Fatalf("continuation after WebSocket turn-state admission = %T %v", err, err)
	}
	defer continuation.Frozen.Release()
	if continuation.leaseHandle.AccountKey() != "account" || continuation.leaseHandle.RequestGeneration() != 2 {
		t.Fatalf("continuation authority = account %q generation %d, want account/2", continuation.leaseHandle.AccountKey(), continuation.leaseHandle.RequestGeneration())
	}
	dispatched, err := continuation.leaseHandle.MarkDispatchedContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	continued, err := dispatched.AdmitWebSocketContext(ctx, CodexWebSocketAdmissionEvidence{
		DownstreamGeneration: 1,
		UpstreamGeneration:   1,
		ResponseID:           "response-b",
		ResponseCreated:      true,
	})
	if err != nil {
		t.Fatalf("continuation admission on reconnected socket: %v", err)
	}
	continued, err = continued.ProviderCompleted(CodexHTTPCompletionEvidence{
		CodexHTTPResponseEvidence: CodexHTTPResponseEvidence{ResponseAnchor: "response-b", HasResponseAnchor: true},
		EndTurn:                   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := continued.Drain(); err != nil {
		t.Fatal(err)
	}
}

func TestCodexHTTPRequestPlanFactoryProbesStatefulBoundAccountForAuthenticatedPortableRetry(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_700_000_000, 0).UTC()
	coordinator, _, _ := openCodexLeaseRuntimeTestCoordinator(t)
	runtimeLease := newCodexLeaseRuntimeTest(t, coordinator)
	seed := codexLeaseRuntimeTestPlan("turn", []CodexLeaseAttemptSlotPlan{
		{AccountKey: "account", CandidateID: "candidate-stale", Kind: CodexAttemptSlotDirect},
		{AccountKey: "account", CandidateID: "candidate-current", Kind: CodexAttemptSlotDirect},
	})
	seed.Key.Lane.Session = "session"
	seed.Key.Lane.Thread = "thread"
	seed.RequestedModel = "gpt-5"
	seed.EffectiveModel = "gpt-5"
	seed.RequiredBuckets = []CapacityBucket{CapacityBucketBase}
	handle, err := runtimeLease.BeginRequest(seed)
	if err != nil {
		t.Fatal(err)
	}
	handle, err = handle.MarkDispatched()
	if err != nil {
		t.Fatal(err)
	}
	handle, err = handle.RecordQuotaExhaustedContext(context.Background(), 2)
	if err != nil {
		t.Fatal(err)
	}
	handle, err = handle.MarkDispatched()
	if err != nil {
		t.Fatal(err)
	}
	handle, err = handle.AdmitWebSocketContext(context.Background(), CodexWebSocketAdmissionEvidence{
		DownstreamGeneration: 1,
		UpstreamGeneration:   1,
		TurnState:            "private-turn-state",
		HasTurnState:         true,
	})
	if err != nil {
		t.Fatal(err)
	}
	handle, err = handle.ProviderCompleted(CodexHTTPCompletionEvidence{EndTurn: false})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := handle.Drain(); err != nil {
		t.Fatal(err)
	}

	account := frozenDispatchTestLogicalAccount(
		"account",
		frozenDispatchCandidate("account", "candidate-stale", "revision-stale", codex.SourceSystem, false, now.Add(time.Hour)),
		frozenDispatchCandidate("account", "candidate-current", "revision-current", codex.SourceSystem, false, now.Add(time.Hour)),
	)
	factory := &CodexHTTPRequestPlanFactory{
		Inventory:         &codexHTTPRequestPlanTestInventory{inventory: codex.Inventory{Accounts: []codex.LogicalAccount{account}}},
		Routes:            coordinator,
		Runtime:           runtimeLease,
		DefaultAccountKey: "account",
		Authority:         seed.Authority,
		Now:               func() time.Time { return now },
	}
	ctx := withRuntimeCallerAuthority(context.Background(), RuntimeCallerAuthorityV1{Domain: NormalCallerCodex})
	ctx = withRuntimeCallerIdentity(ctx, "account\x00candidate-current\x00revision-current")

	prepared, err := factory.Build(ctx, CodexHTTPRequestPlanInput{
		Encoded: frozenRequestBody("gpt-5", CodexRequestTurn, "portable retry"),
	})
	if err != nil {
		var planErr *CodexHTTPRequestPlanError
		if errors.As(err, &planErr) {
			t.Fatalf("authenticated portable retry = stage %s reason %s", planErr.Code, planErr.Reason)
		}
		t.Fatal(err)
	}
	defer prepared.Frozen.Release()
	if prepared.leaseHandle.AccountKey() != "account" || prepared.leaseHandle.RequestGeneration() != 2 {
		t.Fatalf("retry authority = account %q generation %d, want account/2", prepared.leaseHandle.AccountKey(), prepared.leaseHandle.RequestGeneration())
	}
}

func TestCodexHTTPRequestPlanFactoryKeepsRecoveredStatefulAccountWithHealthyAlternate(t *testing.T) {
	t.Parallel()
	for _, transport := range []string{"http", "websocket"} {
		t.Run(transport, func(t *testing.T) {
			now := time.Unix(1_700_000_000, 0).UTC()
			coordinator, _, _ := openCodexLeaseRuntimeTestCoordinator(t)
			runtimeLease := newCodexLeaseRuntimeTest(t, coordinator)
			seed := codexLeaseRuntimeTestPlan("turn", []CodexLeaseAttemptSlotPlan{
				{AccountKey: "account", CandidateID: "candidate-stale", Kind: CodexAttemptSlotDirect},
				{AccountKey: "account", CandidateID: "candidate-current", Kind: CodexAttemptSlotDirect},
			})
			seed.Key.Lane.Session = "session"
			seed.Key.Lane.Thread = "thread"
			seed.RequestedModel = "gpt-5"
			seed.EffectiveModel = "gpt-5"
			seed.RequiredBuckets = []CapacityBucket{CapacityBucketBase}
			handle, err := runtimeLease.BeginRequest(seed)
			if err != nil {
				t.Fatal(err)
			}
			handle, err = handle.MarkDispatched()
			if err != nil {
				t.Fatal(err)
			}
			handle, err = handle.RecordQuotaExhaustedContext(context.Background(), 2)
			if err != nil {
				t.Fatal(err)
			}
			handle, err = handle.MarkDispatched()
			if err != nil {
				t.Fatal(err)
			}
			handle, err = handle.AdmitWebSocketContext(context.Background(), CodexWebSocketAdmissionEvidence{
				DownstreamGeneration: 1,
				UpstreamGeneration:   1,
				TurnState:            "private-turn-state",
				HasTurnState:         true,
			})
			if err != nil {
				t.Fatal(err)
			}
			handle, err = handle.ProviderCompleted(CodexHTTPCompletionEvidence{EndTurn: false})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := handle.Drain(); err != nil {
				t.Fatal(err)
			}

			// Model an existing journal: a successful non-probe request retained the
			// earlier quota rejection, despite completing on that same account.
			snapshot, err := coordinator.LoadRouteSnapshot(context.Background(), seed.Key, seed.Accounts, seed.Authority)
			if err != nil {
				t.Fatal(err)
			}
			if !snapshot.BoundRequestCompleted || !reflect.DeepEqual(snapshot.QuotaExhaustedAccountKeys, []codex.AccountKey{"account"}) {
				t.Fatalf("recovered journal = %#v, want completed account with stale quota marker", snapshot)
			}

			account := frozenDispatchTestLogicalAccount(
				"account",
				frozenDispatchCandidate("account", "candidate-stale", "revision-stale", codex.SourceSystem, false, now.Add(time.Hour)),
				frozenDispatchCandidate("account", "candidate-current", "revision-current", codex.SourceSystem, false, now.Add(time.Hour)),
			)
			factory := &CodexHTTPRequestPlanFactory{
				Inventory: &codexHTTPRequestPlanTestInventory{inventory: codex.Inventory{Accounts: []codex.LogicalAccount{account, frozenDispatchTestLogicalAccount(
					"alternate",
					frozenDispatchCandidate("alternate", "candidate-alt", "revision-alt", codex.SourceManaged, true, now.Add(time.Hour)),
				)}}},
				TransportKind:     transport,
				Routes:            coordinator,
				Runtime:           runtimeLease,
				DefaultAccountKey: "account",
				Authority:         seed.Authority,
				Now:               func() time.Time { return now },
			}
			ctx := withRuntimeCallerAuthority(context.Background(), RuntimeCallerAuthorityV1{Domain: NormalCallerCodex})
			ctx = withRuntimeCallerIdentity(ctx, "account\x00candidate-current\x00revision-current")

			prepared, err := factory.Build(ctx, CodexHTTPRequestPlanInput{
				Encoded: frozenRequestBody("gpt-5", CodexRequestTurn, "portable retry"),
			})
			if err != nil {
				var planErr *CodexHTTPRequestPlanError
				if errors.As(err, &planErr) {
					t.Fatalf("authenticated portable retry = stage %s reason %s", planErr.Code, planErr.Reason)
				}
				t.Fatal(err)
			}
			defer prepared.Frozen.Release()
			if prepared.leaseHandle.AccountKey() != "account" || prepared.leaseHandle.RequestGeneration() != 2 {
				t.Fatalf("retry authority = account %q generation %d, want account/2", prepared.leaseHandle.AccountKey(), prepared.leaseHandle.RequestGeneration())
			}

			if !prepared.leaseHandle.record.QuotaExhaustionProbe {
				t.Fatal("recovered continuation must use the existing bound quota probe")
			}
			handle, err = prepared.leaseHandle.MarkDispatched()
			if err != nil {
				t.Fatal(err)
			}
			handle, err = handle.AdmitHTTP2xx()
			if err != nil {
				t.Fatal(err)
			}
			handle, err = handle.ProviderCompleted(CodexHTTPCompletionEvidence{EndTurn: true})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := handle.Drain(); err != nil {
				t.Fatal(err)
			}
			snapshot, err = coordinator.LoadRouteSnapshot(context.Background(), seed.Key, seed.Accounts, seed.Authority)
			if err != nil {
				t.Fatal(err)
			}
			if len(snapshot.QuotaExhaustedAccountKeys) != 0 {
				t.Fatalf("quota markers after completed recovery = %#v, want empty", snapshot.QuotaExhaustedAccountKeys)
			}
		})
	}
}

func TestCodexHTTPRequestPlanFactoryRejectsAuthenticatedCallerWithoutRoutableCandidate(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_700_000_000, 0).UTC()
	available := frozenDispatchTestLogicalAccount(
		"account-b",
		frozenDispatchCandidate("account-b", "candidate-b", "revision-b", codex.SourceSystem, false, now.Add(time.Hour)),
	)
	blocked := frozenDispatchTestLogicalAccount(
		"account-a",
		frozenDispatchCandidate("account-a", "candidate-a", "revision-b", codex.SourceSystem, false, now.Add(time.Hour)),
	)
	blocked.Candidates[0].DispatchBlocked = true

	for _, test := range []struct {
		name      string
		inventory codex.Inventory
	}{
		{name: "candidate absent", inventory: codex.Inventory{Accounts: []codex.LogicalAccount{available}}},
		{name: "candidate blocked", inventory: codex.Inventory{Accounts: []codex.LogicalAccount{blocked, available}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			runtime := &codexHTTPRequestPlanTestRuntime{handle: &CodexLeaseRequestHandle{account: "account-b"}}
			factory := &CodexHTTPRequestPlanFactory{
				Inventory: &codexHTTPRequestPlanTestInventory{inventory: test.inventory},
				Routes: &codexHTTPRequestPlanTestSnapshotter{snapshot: CodexLeaseRouteSnapshot{
					JournalGeneration: 1,
				}},
				Runtime:           runtime,
				DefaultAccountKey: "account-b",
				Authority:         CodexLeaseAuthorityPolicy{ModeEpoch: 1, Authoritative: true},
				Now:               func() time.Time { return now },
			}
			ctx := withRuntimeCallerAuthority(context.Background(), RuntimeCallerAuthorityV1{Domain: NormalCallerCodex})
			ctx = withRuntimeCallerIdentity(ctx, "account-a\x00candidate-a\x00revision-a")

			result, err := factory.Build(ctx, CodexHTTPRequestPlanInput{
				Encoded: frozenRequestBody("gpt-5", CodexRequestTurn, "private-body"),
			})
			if !errors.Is(err, ErrCodexLeaseAuthorityMismatch) {
				t.Fatalf("Build error = %v, want authority mismatch", err)
			}
			if runtime.calls != 0 || result.Frozen != nil || result.Lifecycle != nil || result.leaseHandle != nil {
				t.Fatalf("rejected caller retained ownership: begin calls %d result %#v", runtime.calls, result)
			}
		})
	}
}

func TestCodexHTTPRequestPlanFactoryRoutesFreshAuthenticatedCallerWithinSessionPool(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_700_000_000, 0).UTC()
	runtime := &codexHTTPRequestPlanTestRuntime{handle: &CodexLeaseRequestHandle{account: "account-b"}}
	factory := &CodexHTTPRequestPlanFactory{
		Inventory: &codexHTTPRequestPlanTestInventory{inventory: codex.Inventory{Accounts: []codex.LogicalAccount{
			frozenDispatchTestLogicalAccount("account-a", frozenDispatchCandidate("account-a", "candidate-a", "revision-a", codex.SourceSystem, false, now.Add(time.Hour))),
			frozenDispatchTestLogicalAccount("account-b", frozenDispatchCandidate("account-b", "candidate-b", "revision-b", codex.SourceSystem, false, now.Add(time.Hour))),
		}}},
		Routes: &codexHTTPRequestPlanTestSnapshotter{snapshot: CodexLeaseRouteSnapshot{
			JournalGeneration: 1,
		}},
		Runtime:           runtime,
		DefaultAccountKey: "account-a",
		Authority:         CodexLeaseAuthorityPolicy{ModeEpoch: 1, Authoritative: true},
		Now:               func() time.Time { return now },
	}
	key := []byte("01234567890123456789012345678901")
	factory.SessionPolicy = NewSessionPolicyResolver(key, routingPolicyV2ForTest(RoutingPolicyV1{
		SchemaVersion: 1, AuthorityGeneration: 1, RoutingGeneration: 7, EffectiveGeneration: 1,
		Pools:           []AccountPoolV1{{Name: "pool-b", Members: []codex.AccountKey{"account-b"}}},
		SessionBindings: []SessionBindingV1{{SessionDigest: keyedSessionDigest(key, []byte("session")), Pool: "pool-b"}},
	}))
	factory.DispatchPermits = &sessionPolicyPermitRecorder{}
	caller := RuntimeCallerAuthorityV1{
		Domain: NormalCallerCodex, SubjectID: "account-a", ConsumptionDigest: strings.Repeat("a", 64),
	}
	ctx := withRuntimeCallerAuthority(context.Background(), caller)
	ctx = withRuntimeCallerIdentity(ctx, "account-a\x00candidate-a\x00revision-a")

	prepared, err := factory.Build(ctx, CodexHTTPRequestPlanInput{
		Encoded: frozenRequestBody("gpt-5", CodexRequestTurn, "private-body"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer prepared.Frozen.Release()
	accounts := prepared.Dispatch.Accounts()
	if len(accounts) != 1 || accounts[0].Choice().AccountKey != "account-b" {
		t.Fatalf("dispatch = %#v, want account-b", accounts)
	}
	if runtime.calls != 1 || runtime.plan.RequiresAccountContinuity || runtime.plan.authenticatedCallerContinuity {
		t.Fatalf("fresh pool dispatch = calls %d required %t authenticated %t", runtime.calls, runtime.plan.RequiresAccountContinuity, runtime.plan.authenticatedCallerContinuity)
	}
}

func TestCodexHTTPRequestPlanFactoryRotatesSoftAffinityIntoNewSessionPool(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_700_000_000, 0).UTC()
	runtime := &codexHTTPRequestPlanTestRuntime{handle: &CodexLeaseRequestHandle{account: "account-b"}}
	factory := &CodexHTTPRequestPlanFactory{
		Inventory: &codexHTTPRequestPlanTestInventory{inventory: codex.Inventory{Accounts: []codex.LogicalAccount{
			frozenDispatchTestLogicalAccount("account-a", frozenDispatchCandidate("account-a", "candidate-a", "revision-a", codex.SourceSystem, false, now.Add(time.Hour))),
			frozenDispatchTestLogicalAccount("account-b", frozenDispatchCandidate("account-b", "candidate-b", "revision-b", codex.SourceSystem, false, now.Add(time.Hour))),
			frozenDispatchTestLogicalAccount("account-c", frozenDispatchCandidate("account-c", "candidate-c", "revision-c", codex.SourceSystem, false, now.Add(time.Hour))),
		}}},
		Routes: &codexHTTPRequestPlanTestSnapshotter{snapshot: CodexLeaseRouteSnapshot{
			JournalGeneration:       1,
			AffinityPresent:         true,
			AffinityAccountKey:      "account-c",
			AffinityEffectiveModel:  "gpt-5.6-sol",
			AffinityCacheAdmittedAt: now.Add(-time.Minute),
		}},
		Runtime:           runtime,
		DefaultAccountKey: "account-a",
		Authority:         CodexLeaseAuthorityPolicy{ModeEpoch: 1, Authoritative: true},
		Now:               func() time.Time { return now },
	}
	key := []byte("01234567890123456789012345678901")
	factory.SessionPolicy = NewSessionPolicyResolver(key, routingPolicyV2ForTest(RoutingPolicyV1{
		SchemaVersion: 1, AuthorityGeneration: 1, RoutingGeneration: 7, EffectiveGeneration: 1,
		Pools:           []AccountPoolV1{{Name: "pool-b", Members: []codex.AccountKey{"account-b"}}},
		SessionBindings: []SessionBindingV1{{SessionDigest: keyedSessionDigest(key, []byte("session")), Pool: "pool-b"}},
	}))
	factory.DispatchPermits = &sessionPolicyPermitRecorder{}
	caller := RuntimeCallerAuthorityV1{
		Domain: NormalCallerCodex, SubjectID: "account-a", ConsumptionDigest: strings.Repeat("a", 64),
	}
	ctx := withRuntimeCallerAuthority(context.Background(), caller)
	ctx = withRuntimeCallerIdentity(ctx, "account-a\x00candidate-a\x00revision-a")

	prepared, err := factory.Build(ctx, CodexHTTPRequestPlanInput{
		Encoded: frozenRequestBody("gpt-5.6-sol", CodexRequestTurn, "private-body"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer prepared.Frozen.Release()
	accounts := prepared.Dispatch.Accounts()
	if len(accounts) != 1 || accounts[0].Choice().AccountKey != "account-b" {
		t.Fatalf("dispatch = %#v, want account-b", accounts)
	}
	if runtime.calls != 1 || runtime.plan.RequiresAccountContinuity {
		t.Fatalf("portable pool dispatch = calls %d required %t", runtime.calls, runtime.plan.RequiresAccountContinuity)
	}
}

func TestCodexNativeHTTPExhaustedSessionPoolReturns429(t *testing.T) {
	t.Parallel()

	for _, kind := range []CodexRequestKind{CodexRequestTurn, CodexRequestCompaction} {
		for _, defaultKey := range []codex.AccountKey{"", "outside"} {
			t.Run(string(kind)+"/default="+string(defaultKey), func(t *testing.T) {
				now := time.Unix(1_700_000_000, 0).UTC()
				capacity := NewCodexCapacityLedger(func() time.Time { return now }, time.Hour)
				inventory := codex.Inventory{}
				for _, key := range []codex.AccountKey{"outside", "pool-a", "pool-b"} {
					inventory.Accounts = append(inventory.Accounts, frozenDispatchTestLogicalAccount(key,
						frozenDispatchCandidate(key, "candidate", "revision", codex.SourceSystem, false, now.Add(time.Hour))))
					remaining := 0
					if key == "outside" {
						remaining = 100
					}
					frozenDispatchObserveCapacity(t, capacity, key, CapacityBucketBase, remaining, now)
				}
				key := []byte("01234567890123456789012345678901")
				runtime := &codexHTTPRequestPlanTestRuntime{}
				factory := &CodexHTTPRequestPlanFactory{
					Inventory: &codexHTTPRequestPlanTestInventory{inventory: inventory},
					Capacity:  capacity,
					Routes: &codexHTTPRequestPlanTestSnapshotter{snapshot: CodexLeaseRouteSnapshot{
						JournalGeneration: 1,
					}},
					Runtime: runtime, DefaultAccountKey: defaultKey,
					Authority: CodexLeaseAuthorityPolicy{ModeEpoch: 1, Authoritative: true},
					Now:       func() time.Time { return now },
					SessionPolicy: NewSessionPolicyResolver(key, routingPolicyV2ForTest(RoutingPolicyV1{
						SchemaVersion: 1, AuthorityGeneration: 1, RoutingGeneration: 7, EffectiveGeneration: 1,
						Pools:           []AccountPoolV1{{Name: "Cyber", Members: []codex.AccountKey{"pool-a", "pool-b"}}},
						SessionBindings: []SessionBindingV1{{SessionDigest: keyedSessionDigest(key, []byte("session")), Pool: "Cyber"}},
					})),
				}
				dispatcher := &codexNativeHTTPDispatcher{}
				handler, err := NewCodexNativeHTTPHandler(factory, &CodexHTTPRequestSession{Executor: dispatcher}, "https://codex.example/")
				if err != nil {
					t.Fatal(err)
				}
				ctx := withRuntimeCallerAuthority(context.Background(), RuntimeCallerAuthorityV1{
					Domain: NormalCallerCodex, SubjectID: "outside", ConsumptionDigest: strings.Repeat("a", 64),
				})
				ctx = withRuntimeCallerIdentity(ctx, "outside\x00candidate\x00revision")
				path := "/responses"
				if kind == CodexRequestCompaction {
					path += "/compact"
				}
				request := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(frozenRequestBody("gpt-5", kind, "body"))).WithContext(ctx)
				writer := httptest.NewRecorder()
				handler.TryServe(writer, request, kind == CodexRequestCompaction)

				if writer.Code != http.StatusTooManyRequests {
					t.Fatalf("status = %d, want 429; body = %s", writer.Code, writer.Body.String())
				}
				var body struct {
					Error struct {
						Type string `json:"type"`
					} `json:"error"`
				}
				if err := json.Unmarshal(writer.Body.Bytes(), &body); err != nil || body.Error.Type != "usage_limit_reached" {
					t.Fatalf("error response = %s (decode error %v)", writer.Body.String(), err)
				}
				if runtime.calls != 0 || dispatcher.calls != 0 {
					t.Fatalf("exhausted pool began %d leases and %d upstream calls", runtime.calls, dispatcher.calls)
				}
			})
		}
	}
}

func TestCodexHTTPRequestPlanFactoryRejectsUnverifiedCallerContinuity(t *testing.T) {
	t.Parallel()
	factory := codexHTTPRequestPlanTestFactory(&codexHTTPRequestPlanTestRuntime{})
	body := []byte(strings.Replace(
		string(frozenRequestBody("gpt-5", CodexRequestTurn, "private-body")),
		`,"input":`,
		`,"previous_response_id":"rescue-response","input":`,
		1,
	))
	caller := RuntimeCallerAuthorityV1{Domain: NormalCallerCodex, SubjectID: "account\x00wrong-candidate\x00wrong-revision"}

	_, err := factory.Build(withRuntimeCallerAuthority(context.Background(), caller), CodexHTTPRequestPlanInput{Encoded: body})
	if !errors.Is(err, ErrCodexLeaseAuthorityMismatch) {
		t.Fatalf("Build error = %v, want authority mismatch", err)
	}
}

func TestCodexHTTPRequestPlanFactoryReleasesInspectionBeforeFreeze(t *testing.T) {
	t.Parallel()

	privateCause := errors.New("private-inventory-cause")
	var inspected *CodexFrozenRequestInspection
	factory := &CodexHTTPRequestPlanFactory{
		Inventory: &codexHTTPRequestPlanTestInventory{err: privateCause},
		Routes:    &codexHTTPRequestPlanTestSnapshotter{},
		Runtime:   &codexHTTPRequestPlanTestRuntime{},
		Authority: CodexLeaseAuthorityPolicy{ModeEpoch: 1, Authoritative: true},
	}
	factory.operations.inspect = func(ctx context.Context, encoded []byte, headers http.Header) (*CodexFrozenRequestInspection, error) {
		var err error
		inspected, err = InspectCodexNativeRequest(ctx, encoded, headers)
		return inspected, err
	}

	result, err := factory.Build(context.Background(), CodexHTTPRequestPlanInput{
		Encoded: frozenRequestBody("gpt-5", CodexRequestTurn, "private-body"),
	})
	if result.Frozen != nil || result.Lifecycle != nil {
		t.Fatalf("result retained ownership: %#v", result)
	}
	assertCodexHTTPRequestPlanError(t, err, CodexHTTPRequestPlanInventory, privateCause.Error())
	if _, protocolErr := inspected.Protocol(); !errors.Is(protocolErr, ErrCodexFrozenRequestReleased) {
		t.Fatalf("inspection was not released: %v", protocolErr)
	}
}

func TestCodexHTTPRequestPlanFactoryDerivesPreTurnCompactionCapacity(t *testing.T) {
	t.Parallel()

	handle := &CodexLeaseRequestHandle{account: "account"}
	runtime := &codexHTTPRequestPlanTestRuntime{handle: handle}
	factory := codexHTTPRequestPlanTestFactory(runtime)
	body := []byte(strings.Replace(
		string(frozenRequestBody("gpt-5", CodexRequestCompaction, "private-body")),
		`"compaction":"standalone_turn"`,
		`"compaction":"pre_turn"`,
		1,
	))

	result, err := factory.Build(context.Background(), CodexHTTPRequestPlanInput{Encoded: body})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	defer result.Frozen.Release()

	wantBuckets := []CapacityBucket{CapacityBucketBase, CapacityBucketForModel(codexSparkModel)}
	if runtime.plan.RequestKind != CodexRequestCompaction || runtime.plan.CompactionPhase != CodexCompactionPreTurn || !slices.Equal(runtime.plan.RequiredBuckets, wantBuckets) {
		t.Fatalf("compaction lease plan = kind %q phase %q buckets %v, want pre-turn %v", runtime.plan.RequestKind, runtime.plan.CompactionPhase, runtime.plan.RequiredBuckets, wantBuckets)
	}
}

func TestCodexHTTPRequestPlanFactoryProjectsPrivateContinuityEvidence(t *testing.T) {
	t.Parallel()

	runtime := &codexHTTPRequestPlanTestRuntime{handle: &CodexLeaseRequestHandle{account: "account"}}
	factory := codexHTTPRequestPlanTestFactory(runtime)
	snapshotter := factory.Routes.(*codexHTTPRequestPlanTestSnapshotter)
	snapshotter.snapshot.Classification = CodexRestoredLaneCurrent
	snapshotter.snapshot.BoundAccountKey = "account"
	body := []byte(strings.Replace(
		string(frozenRequestBody("gpt-5", CodexRequestTurn, "private-body")),
		`,"input":`,
		`,"previous_response_id":"private-response","encrypted_content":"private-encrypted","input":`,
		1,
	))

	result, err := factory.Build(context.Background(), CodexHTTPRequestPlanInput{
		Encoded: body,
		Headers: http.Header{"X-Codex-Turn-State": {"private-turn-state"}},
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	defer result.Frozen.Release()

	want := CodexLeaseRequestEvidence{
		PreviousResponseID: "private-response",
		TurnState:          "private-turn-state",
		HasTurnState:       true,
		HasEncryptedState:  true,
	}
	if runtime.plan.Evidence != want {
		t.Fatalf("evidence = %#v, want private continuity projection", runtime.plan.Evidence)
	}
	if !runtime.plan.RequiresAccountContinuity {
		t.Fatal("private continuity evidence did not freeze the durable account plan")
	}
}

func TestCodexHTTPRequestPlanFactoryReleasesFrozenOnBeginFailure(t *testing.T) {
	t.Parallel()

	privateCause := errors.New("private-runtime-cause")
	var frozen *CodexFrozenRequest
	factory := codexHTTPRequestPlanTestFactory(&codexHTTPRequestPlanTestRuntime{err: privateCause})
	factory.operations.freeze = func(ctx context.Context, inspection *CodexFrozenRequestInspection, choice RouteChoice, headroom CodexRequestHeadroom, mode HeadroomMode) (*CodexFrozenRequest, error) {
		var err error
		frozen, err = inspection.Freeze(ctx, choice, headroom, mode)
		return frozen, err
	}

	result, err := factory.Build(context.Background(), CodexHTTPRequestPlanInput{
		Encoded: frozenRequestBody("gpt-5", CodexRequestTurn, "private-body"),
	})
	if result.Frozen != nil || result.Lifecycle != nil {
		t.Fatalf("result retained ownership: %#v", result)
	}
	assertCodexHTTPRequestPlanError(t, err, CodexHTTPRequestPlanBegin, privateCause.Error())
	if _, protocolErr := frozen.Protocol(); !errors.Is(protocolErr, ErrCodexFrozenRequestReleased) {
		t.Fatalf("frozen request was not released: %v", protocolErr)
	}
}

func TestCodexHTTPRequestPlanFactoryWaitsForLongRunningPredecessor(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	runtime := &codexHTTPRequestPlanBlockingRuntime{
		release: release,
		began:   make(chan struct{}, 1),
		handle:  &CodexLeaseRequestHandle{account: "account"},
	}
	factory := codexHTTPRequestPlanTestFactory(runtime)
	key := []byte("01234567890123456789012345678901")
	factory.SessionPolicy = NewSessionPolicyResolver(key, routingPolicyV2ForTest(RoutingPolicyV1{
		SchemaVersion: 1, AuthorityGeneration: 1, RoutingGeneration: 1, EffectiveGeneration: 1,
		Pools:           []AccountPoolV1{{Name: "team", Members: []codex.AccountKey{"account"}}},
		SessionBindings: []SessionBindingV1{{SessionDigest: keyedSessionDigest(key, []byte("session")), Pool: "team"}},
	}))
	permits := &sessionPolicyPermitRecorder{}
	factory.DispatchPermits = permits
	inspectCalls := 0
	freezeCalls := 0
	factory.operations.inspect = func(ctx context.Context, encoded []byte, headers http.Header) (*CodexFrozenRequestInspection, error) {
		inspectCalls++
		return InspectCodexNativeRequest(ctx, encoded, headers)
	}
	factory.operations.freeze = func(ctx context.Context, inspection *CodexFrozenRequestInspection, choice RouteChoice, headroom CodexRequestHeadroom, mode HeadroomMode) (*CodexFrozenRequest, error) {
		freezeCalls++
		return inspection.Freeze(ctx, choice, headroom, mode)
	}

	type buildResult struct {
		prepared CodexPreparedHTTPRequest
		err      error
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	ctx = withRuntimeCallerAuthority(ctx, RuntimeCallerAuthorityV1{
		Domain: NormalCallerCodex, SubjectID: "caller", ConsumptionDigest: strings.Repeat("a", 64),
	})
	ctx = withRuntimeCallerIdentity(ctx, "account\x00candidate\x00revision")
	result := make(chan buildResult, 1)
	go func() {
		prepared, err := factory.Build(ctx, CodexHTTPRequestPlanInput{
			Encoded: frozenRequestBody("gpt-5", CodexRequestTurn, "private-body"),
		})
		result <- buildResult{prepared: prepared, err: err}
	}()

	select {
	case <-runtime.began:
	case <-ctx.Done():
		t.Fatal("successor never began waiting for predecessor")
	}
	<-time.After(300 * time.Millisecond)
	select {
	case got := <-result:
		close(release)
		t.Fatalf("successor returned before predecessor completed: %v", got.err)
	default:
	}
	close(release)

	select {
	case got := <-result:
		if got.err != nil {
			t.Fatalf("build after predecessor completed: %v", got.err)
		}
		if got.prepared.Frozen == nil || got.prepared.Lifecycle == nil {
			t.Fatalf("prepared result = %#v", got.prepared)
		}
		got.prepared.Frozen.Release()
		inventory := factory.Inventory.(*codexHTTPRequestPlanTestInventory)
		snapshotter := factory.Routes.(*codexHTTPRequestPlanTestSnapshotter)
		if inspectCalls != 1 || inventory.calls != 1 || snapshotter.calls != 1 || freezeCalls != 1 || len(permits.requests) != 1 {
			t.Fatalf("one-shot planning calls = inspect %d inventory %d snapshot %d freeze %d permits %d", inspectCalls, inventory.calls, snapshotter.calls, freezeCalls, len(permits.requests))
		}
		if runtime.calls != 1 {
			t.Fatalf("begin calls = %d, want one after predecessor drains", runtime.calls)
		}
	case <-ctx.Done():
		t.Fatal("successor did not begin after predecessor completed")
	}
}

func TestCodexHTTPRequestPlanFactoryPreservesQueuedContinuityAcrossLaterWebSocketMetadata(t *testing.T) {
	t.Parallel()

	coordinator, _, _ := openCodexLeaseRuntimeTestCoordinator(t)
	runtime := newCodexLeaseRuntimeTest(t, coordinator)
	plan := codexLeaseRuntimeTestPlan("turn", []CodexLeaseAttemptSlotPlan{{
		AccountKey: "account", CandidateID: "candidate", Kind: CodexAttemptSlotDirect,
	}})
	plan.Key.Lane.Session = "session"
	plan.Key.Lane.Thread = "thread"
	plan.RequestedModel = "gpt-5"
	plan.EffectiveModel = "gpt-5"

	turn, err := runtime.BeginRequest(plan)
	if err != nil {
		t.Fatal(err)
	}
	turn, err = turn.MarkDispatched()
	if err != nil {
		t.Fatal(err)
	}
	turn, err = turn.AdmitHTTP2xx()
	if err != nil {
		t.Fatal(err)
	}
	turn, err = turn.ProviderCompleted(CodexHTTPCompletionEvidence{EndTurn: false})
	if err != nil {
		t.Fatal(err)
	}
	if turn, err = turn.Drain(); err != nil {
		t.Fatal(err)
	}

	midTurn := plan
	midTurn.RequestKind = CodexRequestCompaction
	midTurn.CompactionPhase = CodexCompactionMidTurn
	predecessor, err := runtime.BeginRequest(midTurn)
	if err != nil {
		t.Fatal(err)
	}
	predecessor, err = predecessor.MarkDispatched()
	if err != nil {
		t.Fatal(err)
	}
	webSocketLifecycle, err := newCodexWSLifecycle(predecessor, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	const queuedTurnState = "private-ws-state-a"
	if err := webSocketLifecycle.ObserveUpstreamUpgrade(context.Background(), 1, queuedTurnState); err != nil {
		t.Fatal(err)
	}

	factory := codexHTTPRequestPlanTestFactory(runtime)
	factory.Routes = coordinator
	factory.Authority = plan.Authority
	inventoryEntered := make(chan struct{})
	inventoryRelease := make(chan struct{})
	factory.Inventory = &codexHTTPRequestPlanBlockingInventory{
		inner:   factory.Inventory,
		entered: inventoryEntered,
		release: inventoryRelease,
	}
	body := bytes.Replace(
		frozenRequestBody("gpt-5", CodexRequestCompaction, "private-body"),
		[]byte(`"compaction":"standalone_turn"`),
		[]byte(`"compaction":"pre_turn"`),
		1,
	)
	type buildResult struct {
		prepared CodexPreparedHTTPRequest
		err      error
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	ctx = withRuntimeCallerAuthority(ctx, RuntimeCallerAuthorityV1{
		Domain: NormalCallerCodex, SubjectID: "caller", ConsumptionDigest: strings.Repeat("a", 64),
	})
	ctx = withRuntimeCallerIdentity(ctx, "account\x00candidate\x00revision")
	result := make(chan buildResult, 1)
	go func() {
		prepared, buildErr := factory.Build(ctx, CodexHTTPRequestPlanInput{
			Encoded: body,
			Headers: http.Header{"X-Codex-Turn-State": {queuedTurnState}},
		})
		result <- buildResult{prepared: prepared, err: buildErr}
	}()

	select {
	case <-inventoryEntered:
	case <-ctx.Done():
		t.Fatal("HTTP successor did not reach credential inventory")
	}
	select {
	case got := <-result:
		t.Fatalf("HTTP successor returned before credential inventory resumed: %v", got.err)
	default:
	}
	if _, err := webSocketLifecycle.ObserveFrame(
		context.Background(),
		1,
		[]byte(`{"type":"response.metadata","headers":{"x-codex-turn-state":"private-ws-state-b"}}`),
	); err != nil {
		t.Fatal(err)
	}
	if _, err := webSocketLifecycle.ObserveFrame(
		context.Background(),
		1,
		[]byte(`{"type":"response.completed","response":{"id":"response-a","end_turn":false}}`),
	); err != nil {
		t.Fatal(err)
	}
	if err := webSocketLifecycle.Drain(); err != nil {
		t.Fatal(err)
	}
	close(inventoryRelease)

	select {
	case got := <-result:
		if got.err != nil {
			var planErr *CodexHTTPRequestPlanError
			if !errors.As(got.err, &planErr) || planErr.Reason != CodexRequestFailureReason(codexContinuityTurnStateMismatch) {
				t.Fatalf("build after durable predecessor drained = %T %v, want success or current turn-state mismatch", got.err, got.err)
			}
			t.Fatalf("queued successor state was invalidated while waiting: %s", planErr.Reason)
		}
		if got.prepared.Frozen == nil || got.prepared.Lifecycle == nil {
			t.Fatalf("prepared result = %#v", got.prepared)
		}
		if got.prepared.leaseHandle == nil || got.prepared.leaseHandle.RequestGeneration() != 3 {
			t.Fatalf("successor generation = %v, want 3", got.prepared.leaseHandle)
		}
		if _, err := got.prepared.Lifecycle.AbandonBeforeDispatchContext(context.Background()); err != nil {
			t.Fatal(err)
		}
		got.prepared.Frozen.Release()
	case <-ctx.Done():
		t.Fatal("HTTP successor did not begin after WebSocket predecessor drained")
	}
}

func TestCodexLeaseRuntimePlanningGateSerialisesExactLaneOnly(t *testing.T) {
	t.Parallel()

	coordinator, _, _ := openCodexLeaseRuntimeTestCoordinator(t)
	runtime := newCodexLeaseRuntimeTest(t, coordinator)
	plan := codexLeaseRuntimeTestPlan("turn-a", []CodexLeaseAttemptSlotPlan{{
		AccountKey: "account", CandidateID: "candidate", Kind: CodexAttemptSlotDirect,
	}})
	first := plan.Key
	first.Lane = LaneKey{Session: "session-a", Thread: "thread-a", Namespace: CodexResponsesNamespace}
	firstDigest := sha256.Sum256([]byte(first.Lane.Session + "\x00" + first.Lane.Thread + "\x00" + first.Lane.Namespace))
	second := first
	second.Turn = "turn-b"
	for index := 0; ; index++ {
		second.Lane = LaneKey{Session: "session-b", Thread: fmt.Sprintf("thread-%d", index), Namespace: CodexResponsesNamespace}
		digest := sha256.Sum256([]byte(second.Lane.Session + "\x00" + second.Lane.Thread + "\x00" + second.Lane.Namespace))
		if digest[0] == firstDigest[0] {
			break
		}
	}

	releaseFirst, err := runtime.AcquireRequestPlanningContext(context.Background(), first, plan.Accounts, plan.Authority)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseFirst()

	secondContext, cancelSecond := context.WithTimeout(context.Background(), time.Second)
	defer cancelSecond()
	releaseSecond, err := runtime.AcquireRequestPlanningContext(secondContext, second, plan.Accounts, plan.Authority)
	if err != nil {
		t.Fatalf("unrelated colliding lane blocked: %v", err)
	}
	releaseSecond()

	sameLane := first
	sameLane.Turn = "turn-c"
	type acquisition struct {
		release func()
		err     error
	}
	acquired := make(chan acquisition, 1)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	go func() {
		release, acquireErr := runtime.AcquireRequestPlanningContext(ctx, sameLane, plan.Accounts, plan.Authority)
		acquired <- acquisition{release: release, err: acquireErr}
	}()

	deadline := time.NewTimer(time.Second)
	defer deadline.Stop()
	for codexHTTPRequestPlanPlanningGateReferences(runtime, first.Lane) != 2 {
		select {
		case <-time.After(time.Millisecond):
		case <-deadline.C:
			t.Fatal("same-lane waiter did not queue")
		}
	}
	select {
	case got := <-acquired:
		if got.release != nil {
			got.release()
		}
		t.Fatalf("same lane acquired concurrently: %v", got.err)
	default:
	}
	releaseFirst()

	select {
	case got := <-acquired:
		if got.err != nil {
			t.Fatal(got.err)
		}
		got.release()
	case <-ctx.Done():
		t.Fatal("same lane did not acquire after release")
	}
	if refs := codexHTTPRequestPlanPlanningGateReferences(runtime, first.Lane); refs != 0 {
		t.Fatalf("released lane retained %d planning references", refs)
	}
}

func TestCodexHTTPRequestPlanFactoryStopsWaitingForCancelledSuccessor(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	runtime := &codexHTTPRequestPlanBlockingRuntime{
		release: release,
		began:   make(chan struct{}, 1),
		handle:  &CodexLeaseRequestHandle{account: "account"},
	}
	factory := codexHTTPRequestPlanTestFactory(runtime)
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		_, err := factory.Build(ctx, CodexHTTPRequestPlanInput{
			Encoded: frozenRequestBody("gpt-5", CodexRequestTurn, "private-body"),
		})
		result <- err
	}()

	select {
	case <-runtime.began:
	case <-time.After(time.Second):
		t.Fatal("successor never began waiting for predecessor")
	}
	cancel()

	select {
	case err := <-result:
		assertCodexHTTPRequestPlanError(t, err, CodexHTTPRequestPlanBegin, "")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context cancellation", err)
		}
		if runtime.calls != 0 {
			t.Fatalf("begin calls = %d, want none after cancelled wait", runtime.calls)
		}
	case <-time.After(time.Second):
		t.Fatal("successor wait ignored context cancellation")
	}
}

func TestCodexHTTPRequestPlanFactoryAbandonsCommittedHandleAfterCancellation(t *testing.T) {
	t.Parallel()

	coordinator, _, _ := openCodexLeaseRuntimeTestCoordinator(t)
	runtimeLease := newCodexLeaseRuntimeTest(t, coordinator)
	preparedPlan := codexLeaseRuntimeTestPlan("factory-cleanup", []CodexLeaseAttemptSlotPlan{{
		AccountKey: "account-a", CandidateID: "candidate-a", Kind: CodexAttemptSlotDirect,
	}})
	prepared, err := runtimeLease.BeginRequest(preparedPlan)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	privateCause := errors.New("private-runtime-cause")
	runtime := &codexHTTPRequestPlanTestRuntime{
		handle:       prepared,
		err:          privateCause,
		beforeReturn: cancel,
	}
	factory := codexHTTPRequestPlanTestFactory(runtime)

	result, err := factory.Build(ctx, CodexHTTPRequestPlanInput{
		Encoded: frozenRequestBody("gpt-5", CodexRequestTurn, "private-body"),
	})
	if result.Frozen != nil || result.Lifecycle != nil {
		t.Fatalf("result retained ownership: %#v", result)
	}
	assertCodexHTTPRequestPlanError(t, err, CodexHTTPRequestPlanBegin, privateCause.Error())
	if !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatalf("build context = %v, want cancellation before cleanup", ctx.Err())
	}

	nextPlan := preparedPlan
	nextPlan.Accounts = []codex.AccountKey{"account-b"}
	nextPlan.Slots = []CodexLeaseAttemptSlotPlan{{AccountKey: "account-b", CandidateID: "candidate-b", Kind: CodexAttemptSlotDirect}}
	next, beginErr := runtimeLease.BeginRequest(nextPlan)
	if beginErr != nil {
		t.Fatalf("BeginRequest after factory cleanup: %v", beginErr)
	}
	if next.RequestGeneration() != 2 || next.AccountKey() != "account-b" {
		t.Fatalf("request after cleanup = account %q generation %d", next.AccountKey(), next.RequestGeneration())
	}
}

func TestCodexHTTPRequestPlanFactoryErrorsAreTypedPrivateAndPreserveCancellation(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	factory := codexHTTPRequestPlanTestFactory(&codexHTTPRequestPlanTestRuntime{})
	_, err := factory.Build(ctx, CodexHTTPRequestPlanInput{Encoded: frozenRequestBody("gpt-5", CodexRequestTurn, "private-body")})
	assertCodexHTTPRequestPlanError(t, err, CodexHTTPRequestPlanInspect, "private-body")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error does not preserve cancellation: %v", err)
	}
}

func TestCodexHTTPRequestPlanFailureProjectsSafeContinuityReason(t *testing.T) {
	t.Parallel()
	private := "private-continuity-cause"
	err := newCodexHTTPRequestPlanError(
		CodexHTTPRequestPlanBegin,
		fmt.Errorf("%w: %s", &codexContinuityError{reason: codexContinuityPreviousResponseMismatch}, private),
	)
	var planErr *CodexHTTPRequestPlanError
	if !errors.As(err, &planErr) {
		t.Fatalf("error = %T, want plan error", err)
	}
	want := CodexRequestFailureReason(codexContinuityPreviousResponseMismatch)
	if planErr.Reason != want {
		t.Fatalf("reason = %q, want %q", planErr.Reason, want)
	}
	if strings.Contains(planErr.Error(), private) {
		t.Fatal("plan error exposed private continuity cause")
	}
}

func TestCodexHTTPRequestPlanFactoryEnrichesOnlyHTTPDiagnosticsWithoutEmitting(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name          string
		transportKind string
		wantLineage   string
		wantModel     string
		wantSession   bool
	}{
		{name: "HTTP", transportKind: "http", wantLineage: "previous_response_id_present", wantModel: "gpt_5_6_sol", wantSession: true},
		{name: "WebSocket", transportKind: "websocket"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			factory := codexHTTPRequestPlanTestFactory(&codexHTTPRequestPlanTestRuntime{})
			factory.TransportKind = test.transportKind
			factory.Routes = &codexHTTPRequestPlanTestSnapshotter{snapshot: CodexLeaseRouteSnapshot{}}
			ctx, diagnostics := withRouteDiagnostics(context.Background())
			ingress := 0
			ctx = withCodexRequestIngressObservationSink(ctx, func(observed *routeDiagnostics) {
				if observed != diagnostics {
					t.Fatal("ingress used different diagnostics")
				}
				ingress++
			})
			body := []byte(strings.TrimSuffix(string(frozenRequestBody("gpt-5.6-sol", CodexRequestTurn, "private-prompt")), "}") + `,"previous_response_id":"private-response","reasoning":{"effort":"high"}}`)

			_, _ = factory.Build(ctx, CodexHTTPRequestPlanInput{Encoded: body})

			event := RouteEvent{}
			event.applyRouteDiagnostics(diagnostics)
			if event.RequestLineage != test.wantLineage || event.RequestedModelClass != test.wantModel {
				t.Fatalf("request shape = %+v, want lineage %q model %q", event, test.wantLineage, test.wantModel)
			}
			if event.RequestedReasoningEffort != map[bool]string{true: "high"}[test.transportKind == "http"] {
				t.Fatalf("reasoning effort = %q", event.RequestedReasoningEffort)
			}
			if test.wantSession {
				if event.SessionKey != hashPrefix("codex-session", "session") || event.SessionSource != "metadata:session_id" || ingress != 1 {
					t.Fatalf("HTTP task ingress = key %q source %q count %d", event.SessionKey, event.SessionSource, ingress)
				}
				if event.ThreadKey != hashPrefix("codex-thread", "thread") {
					t.Fatalf("HTTP thread correlation = %q", event.ThreadKey)
				}
			} else if event.SessionKey != "" || event.SessionSource != "" || event.ThreadKey != "" || ingress != 0 {
				t.Fatalf("WebSocket planner emitted HTTP ingress = key %q source %q count %d", event.SessionKey, event.SessionSource, ingress)
			}
		})
	}
}

func TestCodexHTTPRequestPlanFactoryPreparationRetryOverwritesShapeWithoutEmission(t *testing.T) {
	t.Parallel()

	factory := codexHTTPRequestPlanTestFactory(&codexHTTPRequestPlanTestRuntime{})
	factory.TransportKind = "http"
	factory.Routes = &codexHTTPRequestPlanTestSnapshotter{snapshot: CodexLeaseRouteSnapshot{}}
	inspectCalls := 0
	factory.operations.inspect = func(ctx context.Context, encoded []byte, header http.Header) (*CodexFrozenRequestInspection, error) {
		inspectCalls++
		inspection, err := InspectCodexNativeRequest(ctx, encoded, header)
		if err == nil && inspectCalls == 2 {
			inspection.Release()
		}
		return inspection, err
	}
	ctx, diagnostics := withRouteDiagnostics(context.Background())
	noteCodexObservation(ctx, codexObservationFields{LeasePhase: "prepared"})
	first := []byte(strings.TrimSuffix(string(frozenRequestBody("gpt-5.6-sol", CodexRequestTurn, "private-first")), "}") + `,"reasoning":{"effort":"high"}}`)
	second := []byte(strings.TrimSuffix(string(frozenRequestBody("gpt-5.6-terra", CodexRequestTurn, "private-second")), "}") + `,"previous_response_id":"private-id","reasoning":{"effort":"low"}}`)

	_, _ = factory.buildOnce(ctx, CodexHTTPRequestPlanInput{Encoded: first})
	_, _ = factory.buildOnce(ctx, CodexHTTPRequestPlanInput{Encoded: second})

	event := RouteEvent{}
	event.applyRouteDiagnostics(diagnostics)
	if event.RequestKind != "" || event.RequestLineage != "unknown" || event.RequestedReasoningEffort != "unknown" || event.RequestedModelClass != "unknown" || event.CompactionPhase != "unknown" || event.LeasePhase != "prepared" {
		t.Fatalf("retried request shape = %+v", event)
	}
}

func TestCodexHTTPRequestPlanFactoryAppliesUnknownShapeOnProtocolError(t *testing.T) {
	t.Parallel()
	factory := codexHTTPRequestPlanTestFactory(&codexHTTPRequestPlanTestRuntime{})
	factory.TransportKind = "http"
	factory.operations.inspect = func(ctx context.Context, encoded []byte, header http.Header) (*CodexFrozenRequestInspection, error) {
		inspection, err := InspectCodexNativeRequest(ctx, encoded, header)
		if err == nil {
			inspection.Release()
		}
		return inspection, err
	}
	ctx, diagnostics := withRouteDiagnostics(context.Background())
	_, _ = factory.Build(ctx, CodexHTTPRequestPlanInput{Encoded: frozenRequestBody("gpt-5.6-sol", CodexRequestTurn, "private-body")})
	event := RouteEvent{}
	event.applyRouteDiagnostics(diagnostics)
	if event.RequestLineage != "unknown" || event.RequestedReasoningEffort != "unknown" || event.RequestedModelClass != "unknown" || event.CompactionPhase != "unknown" {
		t.Fatalf("protocol error shape = %+v", event)
	}
}

func TestCodexHTTPRequestPlanFactoryRejectsInvalidRouteSnapshotBeforeFreeze(t *testing.T) {
	t.Parallel()

	routes := &codexHTTPRequestPlanTestSnapshotter{snapshot: CodexLeaseRouteSnapshot{JournalGeneration: 0}}
	runtime := &codexHTTPRequestPlanTestRuntime{}
	factory := codexHTTPRequestPlanTestFactory(runtime)
	factory.Routes = routes
	freezeCalls := 0
	factory.operations.freeze = func(context.Context, *CodexFrozenRequestInspection, RouteChoice, CodexRequestHeadroom, HeadroomMode) (*CodexFrozenRequest, error) {
		freezeCalls++
		return nil, errors.New("unexpected freeze")
	}

	_, err := factory.Build(context.Background(), CodexHTTPRequestPlanInput{Encoded: frozenRequestBody("gpt-5", CodexRequestTurn, "private-body")})
	assertCodexHTTPRequestPlanError(t, err, CodexHTTPRequestPlanRouteSnapshot, "private-body")
	if freezeCalls != 0 || runtime.calls != 0 || routes.calls != 1 {
		t.Fatalf("calls: snapshot=%d freeze=%d begin=%d", routes.calls, freezeCalls, runtime.calls)
	}
}

func TestCodexHTTPRequestPlanFactoryProbeRetainedClaimsOnlyExactAuthoritativeBinding(t *testing.T) {
	t.Parallel()

	factory := codexHTTPRequestPlanTestFactory(&codexHTTPRequestPlanTestRuntime{})
	factory.Authority = CodexLeaseAuthorityPolicy{ModeEpoch: 9, RetainedAuthoritativeEpochs: []uint64{7}}
	identity := CodexJournalRecordIdentity{LaneDigest: "lane", TurnDigest: "turn", ModeEpoch: 7, Authoritative: true}
	routes := &codexHTTPRequestPlanTestSnapshotter{snapshot: CodexLeaseRouteSnapshot{
		Classification:        CodexRestoredLaneCurrent,
		BoundAccountKey:       "account",
		BoundIdentity:         identity,
		BoundRecordGeneration: 12,
		JournalGeneration:     13,
	}}
	factory.Routes = routes
	input := CodexHTTPRequestPlanInput{Encoded: frozenRequestBody("gpt-5", CodexRequestTurn, "private-body")}

	claim, claimed, err := factory.ProbeRetained(context.Background(), input)
	if err != nil || !claimed || claim == nil || claim.ExpectedBound.Identity != identity || claim.ExpectedBound.AccountKey != "account" || claim.ExpectedBound.RecordGeneration != 12 {
		t.Fatalf("retained probe = %#v, claimed=%t, err=%v", claim, claimed, err)
	}
	claim.release()
	if routes.calls != 1 {
		t.Fatalf("route snapshot calls = %d, want 1", routes.calls)
	}

	routes.snapshot.BoundIdentity.Authoritative = false
	if expected, claimed, err := factory.ProbeRetained(context.Background(), input); err != nil || claimed || expected != nil {
		t.Fatalf("shadow probe = %#v, claimed=%t, err=%v", expected, claimed, err)
	}

	routes.snapshot.Classification = CodexRestoredLaneHistorical
	routes.snapshot.BoundIdentity = CodexJournalRecordIdentity{}
	routes.snapshot.HistoricalAuthoritative = true
	if expected, claimed, err := factory.ProbeRetained(context.Background(), input); expected != nil || !claimed || !errors.Is(err, ErrCodexStaleTurn) {
		t.Fatalf("historical probe = %#v, claimed=%t, err=%v", expected, claimed, err)
	}
	routes.snapshot.RestartableFailedHead = true
	if expected, claimed, err := factory.ProbeRetained(context.Background(), input); expected != nil || claimed || err != nil {
		t.Fatalf("restartable historical probe = %#v, claimed=%t, err=%v", expected, claimed, err)
	}
	routes.snapshot.RestartableFailedHead = false
	routes.snapshot.HistoricalAuthoritative = false
	if expected, claimed, err := factory.ProbeRetained(context.Background(), input); expected != nil || claimed || err != nil {
		t.Fatalf("historical shadow probe = %#v, claimed=%t, err=%v", expected, claimed, err)
	}
}

func TestCodexHTTPRequestPlanFactoryRejectsChangedExpectedBoundBeforeDecision(t *testing.T) {
	t.Parallel()

	runtime := &codexHTTPRequestPlanTestRuntime{}
	factory := codexHTTPRequestPlanTestFactory(runtime)
	routes := &codexHTTPRequestPlanTestSnapshotter{snapshot: CodexLeaseRouteSnapshot{
		Classification:        CodexRestoredLaneCurrent,
		BoundAccountKey:       "account",
		BoundIdentity:         CodexJournalRecordIdentity{LaneDigest: "lane", TurnDigest: "turn", ModeEpoch: 7, Authoritative: true},
		BoundRecordGeneration: 13,
		JournalGeneration:     14,
	}}
	factory.Routes = routes
	planCalls := 0
	factory.operations.buildDispatch = func(context.Context, CodexFrozenDispatchInput) (CodexFrozenDispatchPlan, error) {
		planCalls++
		return CodexFrozenDispatchPlan{}, errors.New("unexpected route decision")
	}
	expected := &CodexLeaseBoundExpectation{
		Identity:         routes.snapshot.BoundIdentity,
		AccountKey:       "account",
		RecordGeneration: 12,
	}

	_, err := factory.Build(context.Background(), CodexHTTPRequestPlanInput{
		Encoded:       frozenRequestBody("gpt-5", CodexRequestTurn, "private-body"),
		ExpectedBound: expected,
	})
	assertCodexHTTPRequestPlanError(t, err, CodexHTTPRequestPlanRouteSnapshot, "private-body")
	if planCalls != 0 || runtime.calls != 0 {
		t.Fatalf("route decision/begin calls = %d/%d, want 0/0", planCalls, runtime.calls)
	}
}

func TestCodexHTTPRequestPlanFactoryCarriesMatchingExpectedBound(t *testing.T) {
	t.Parallel()

	runtime := &codexHTTPRequestPlanTestRuntime{handle: &CodexLeaseRequestHandle{account: "account"}}
	factory := codexHTTPRequestPlanTestFactory(runtime)
	identity := CodexJournalRecordIdentity{LaneDigest: "lane", TurnDigest: "turn", ModeEpoch: 7, Authoritative: true}
	expected := &CodexLeaseBoundExpectation{Identity: identity, AccountKey: "account", RecordGeneration: 12}
	factory.Routes = &codexHTTPRequestPlanTestSnapshotter{snapshot: CodexLeaseRouteSnapshot{
		Classification:        CodexRestoredLaneCurrent,
		BoundAccountKey:       "account",
		BoundIdentity:         identity,
		BoundRecordGeneration: 12,
		BoundChoice: RouteChoice{
			AccountKey:      "account",
			EffectiveModel:  "gpt-5",
			RequiredBuckets: []CapacityBucket{CapacityBucketBase},
		},
		JournalGeneration: 13,
	}}

	result, err := factory.Build(context.Background(), CodexHTTPRequestPlanInput{
		Encoded:       frozenRequestBody("gpt-5", CodexRequestTurn, "private-body"),
		ExpectedBound: expected,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer result.Frozen.Release()
	if runtime.plan.ExpectedBound == nil || *runtime.plan.ExpectedBound != *expected || runtime.plan.ExpectedBound == expected {
		t.Fatalf("runtime expected bound = %#v, want detached %#v", runtime.plan.ExpectedBound, expected)
	}
}

func TestCodexHTTPRequestPlanFactoryCarriesExpectedBoundAcrossRequestBuckets(t *testing.T) {
	t.Parallel()

	runtime := &codexHTTPRequestPlanTestRuntime{handle: &CodexLeaseRequestHandle{account: "account"}}
	factory := codexHTTPRequestPlanTestFactory(runtime)
	identity := CodexJournalRecordIdentity{LaneDigest: "lane", TurnDigest: "turn", ModeEpoch: 7, Authoritative: true}
	expected := &CodexLeaseBoundExpectation{Identity: identity, AccountKey: "account", RecordGeneration: 12}
	factory.Routes = &codexHTTPRequestPlanTestSnapshotter{snapshot: CodexLeaseRouteSnapshot{
		Classification:        CodexRestoredLaneCurrent,
		BoundAccountKey:       "account",
		BoundIdentity:         identity,
		BoundRecordGeneration: 12,
		BoundChoice: RouteChoice{
			AccountKey:      "account",
			EffectiveModel:  "gpt-5",
			RequiredBuckets: []CapacityBucket{CapacityBucketBase, CapacityBucketForModel(codexSparkModel)},
		},
		JournalGeneration: 13,
	}}

	result, err := factory.Build(context.Background(), CodexHTTPRequestPlanInput{
		Encoded:       frozenRequestBody("gpt-5", CodexRequestTurn, "private-body"),
		ExpectedBound: expected,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer result.Frozen.Release()
	if runtime.plan.ExpectedBound == nil || *runtime.plan.ExpectedBound != *expected {
		t.Fatalf("runtime expected bound = %#v, want %#v", runtime.plan.ExpectedBound, expected)
	}
}

type codexHTTPRequestPlanTestInventory struct {
	inventory codex.Inventory
	err       error
	calls     int
	events    *[]string
}

type codexHTTPRequestPlanBlockingInventory struct {
	inner   codex.CredentialInventory
	entered chan struct{}
	release <-chan struct{}
}

func (inventory *codexHTTPRequestPlanBlockingInventory) List(ctx context.Context) (codex.Inventory, error) {
	close(inventory.entered)
	select {
	case <-inventory.release:
	case <-ctx.Done():
		return codex.Inventory{}, ctx.Err()
	}
	return inventory.inner.List(ctx)
}

func (inventory *codexHTTPRequestPlanTestInventory) List(context.Context) (codex.Inventory, error) {
	inventory.calls++
	if inventory.events != nil {
		*inventory.events = append(*inventory.events, "inventory")
	}
	return inventory.inventory, inventory.err
}

type codexHTTPRequestPlanTestSnapshotter struct {
	snapshot  CodexLeaseRouteSnapshot
	err       error
	calls     int
	key       LeaseKey
	accounts  []codex.AccountKey
	authority CodexLeaseAuthorityPolicy
	events    *[]string
}

func (snapshotter *codexHTTPRequestPlanTestSnapshotter) LoadRouteSnapshot(_ context.Context, key LeaseKey, accounts []codex.AccountKey, authority CodexLeaseAuthorityPolicy) (CodexLeaseRouteSnapshot, error) {
	snapshotter.calls++
	if snapshotter.events != nil {
		*snapshotter.events = append(*snapshotter.events, "snapshot")
	}
	snapshotter.key = key
	snapshotter.accounts = append([]codex.AccountKey(nil), accounts...)
	snapshotter.authority = cloneCodexLeaseAuthorityPolicy(authority)
	return snapshotter.snapshot, snapshotter.err
}

type codexHTTPRequestPlanTestRuntime struct {
	handle       *CodexLeaseRequestHandle
	err          error
	errs         []error
	calls        int
	plan         CodexLeaseRequestPlan
	events       *[]string
	beforeReturn func()
}

type codexHTTPRequestPlanBlockingRuntime struct {
	release <-chan struct{}
	began   chan struct{}
	handle  *CodexLeaseRequestHandle
	calls   int
}

func (runtime *codexHTTPRequestPlanBlockingRuntime) AcquireRequestPlanningContext(ctx context.Context, _ LeaseKey, _ []codex.AccountKey, _ CodexLeaseAuthorityPolicy) (func(), error) {
	select {
	case runtime.began <- struct{}{}:
	default:
	}
	select {
	case <-runtime.release:
		return func() {}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (runtime *codexHTTPRequestPlanBlockingRuntime) BeginRequestContext(_ context.Context, _ CodexLeaseRequestPlan) (*CodexLeaseRequestHandle, error) {
	runtime.calls++
	return runtime.handle, nil
}

func (runtime *codexHTTPRequestPlanTestRuntime) BeginRequestContext(_ context.Context, plan CodexLeaseRequestPlan) (*CodexLeaseRequestHandle, error) {
	runtime.calls++
	if runtime.events != nil {
		*runtime.events = append(*runtime.events, "begin")
	}
	runtime.plan = plan
	if runtime.beforeReturn != nil {
		runtime.beforeReturn()
	}
	err := runtime.err
	sequenced := len(runtime.errs) > 0
	if len(runtime.errs) > 0 {
		err = runtime.errs[0]
		runtime.errs = runtime.errs[1:]
	}
	if sequenced && err != nil {
		return nil, err
	}
	return runtime.handle, err
}

func TestCodexHTTPRequestPlanFactoryStandardAccessUsesOrdinaryQuota(t *testing.T) {
	t.Parallel()
	for _, prewarm := range []bool{false, true} {
		t.Run(fmt.Sprintf("prewarm=%t", prewarm), func(t *testing.T) {
			now := time.Unix(1_800_000_000, 0)
			policy := RoutingPolicyV2{
				SchemaVersion: 2, AuthorityGeneration: 1, RoutingGeneration: 1, EffectiveGeneration: 1,
				Pools: []AccountPoolV2{{ID: testPoolIDA, Name: "Cyber", Value: 10, Members: []codex.AccountKey{"cyber"}}},
			}
			eligibility := NewCyberEligibilityStore(&RoutingPolicyStore{current: &policy})
			eligibility.ReplaceAccount("ordinary", map[string]map[string]CyberAccessState{"gpt-6-sol": {"daybreak_blue": CyberAccessIneligible}})
			eligibility.ReplaceAccount("cyber", map[string]map[string]CyberAccessState{"gpt-6-sol": {"daybreak_blue": CyberAccessEligible}})
			ledger := NewCodexCapacityLedger(func() time.Time { return now }, time.Hour)
			frozenDispatchObserveCapacity(t, ledger, "ordinary", CapacityBucketBase, 75, now)
			frozenDispatchObserveCapacity(t, ledger, "cyber", CapacityBucketBase, 0, now)
			factory := &CodexHTTPRequestPlanFactory{
				Inventory: &codexHTTPRequestPlanTestInventory{inventory: codex.Inventory{Accounts: []codex.LogicalAccount{
					frozenDispatchTestLogicalAccount("ordinary", frozenDispatchCandidate("ordinary", "candidate-ordinary", "revision", codex.SourceSystem, false, now.Add(time.Hour))),
					frozenDispatchTestLogicalAccount("cyber", frozenDispatchCandidate("cyber", "candidate-cyber", "revision", codex.SourceManaged, false, now.Add(time.Hour))),
				}}},
				Routes:   &codexHTTPRequestPlanTestSnapshotter{snapshot: CodexLeaseRouteSnapshot{Classification: CodexRestoredLaneUnseen, JournalGeneration: 1}},
				Runtime:  &codexHTTPRequestPlanTestRuntime{handle: &CodexLeaseRequestHandle{account: "ordinary"}},
				Capacity: ledger, DefaultAccountKey: "ordinary", SessionPolicy: NewSessionPolicyResolver(make([]byte, 32), policy),
				CyberEligibility: eligibility, Authority: CodexLeaseAuthorityPolicy{ModeEpoch: 1, Authoritative: true},
				Now: func() time.Time { return now },
			}
			body := frozenRequestBody("gpt-6-sol", CodexRequestTurn, "history")
			if prewarm {
				body = []byte(`{"type":"response.create","model":"gpt-6-sol","generate":false,"client_metadata":{"x-codex-turn-metadata":{"session_id":"session","thread_id":"thread","turn_id":"","request_kind":"prewarm"}},"input":[]}`)
			}
			body = []byte(strings.TrimSuffix(string(body), "}") + `,"access_programs":{"cyber":"standard"}}`)
			ctx := withRuntimeCallerAuthority(context.Background(), RuntimeCallerAuthorityV1{Domain: NormalCallerLocal, SubjectID: "local"})
			var dispatch CodexFrozenDispatchPlan
			if prewarm {
				var err error
				dispatch, err = factory.planWebSocketPrewarm(ctx, CodexHTTPRequestPlanInput{Encoded: body})
				if err != nil {
					t.Fatal(err)
				}
			} else {
				prepared, err := factory.Build(ctx, CodexHTTPRequestPlanInput{Encoded: body})
				if err != nil {
					t.Fatal(err)
				}
				defer prepared.Frozen.Release()
				dispatch = prepared.Dispatch
			}
			if accounts := dispatch.Accounts(); len(accounts) == 0 || accounts[0].Choice().AccountKey != "ordinary" {
				t.Fatalf("standard access selected %v, want ordinary account with included quota", accounts)
			}
			protocol, err := ParseCodexProtocolRequest(body, "", nil)
			if err != nil {
				t.Fatal(err)
			}
			inventory, err := factory.Inventory.List(ctx)
			if err != nil {
				t.Fatal(err)
			}
			redistribution := factory.redistributionInventory(ctx, protocol, CodexLeaseRouteSnapshot{}, inventory)
			if got := codexHTTPRequestPlanAccountKeys(redistribution); !slices.Equal(got, []codex.AccountKey{"ordinary"}) {
				t.Fatalf("standard redistribution accounts = %v, want ordinary", got)
			}
		})
	}
}

type testCodexDaybreakState struct {
	enabled    bool
	goalActive bool
}

func (state *testCodexDaybreakState) Current(context.Context, string) (bool, bool, error) {
	return state.enabled, state.goalActive, nil
}

func TestCodexHTTPRequestPlanFactoryRecordsDaybreakSessionBinding(t *testing.T) {
	ctx := context.Background()
	fsys, directory, publisher, key := newRoutingPolicyAuthorityForTest(t)
	routing, err := OpenRoutingPolicyStore(ctx, fsys, directory, publisher, bytes.NewReader(make([]byte, 32)), key)
	if err != nil {
		t.Fatal(err)
	}
	policy := RoutingPolicyV2{
		SchemaVersion: 2, AuthorityGeneration: 1, RoutingGeneration: 1, EffectiveGeneration: 1,
		Pools: []AccountPoolV2{
			{ID: testPoolIDA, Name: "Cyber", Value: 10, Members: []codex.AccountKey{"cyber"}},
			{ID: testPoolIDB, Name: "Ordinary", Members: []codex.AccountKey{"ordinary"}},
		},
	}
	if err := routing.Publish(policy); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_700_000_000, 0).UTC()
	eligibility := NewCyberEligibilityStore(routing)
	eligibility.ReplaceAccount("cyber", map[string]map[string]CyberAccessState{"gpt-6-sol": {"daybreak_blue": CyberAccessEligible}})
	eligibility.ReplaceAccount("ordinary", map[string]map[string]CyberAccessState{"gpt-6-sol": {"daybreak_blue": CyberAccessIneligible}})
	permits := &sessionPolicyPermitRecorder{}
	factory := &CodexHTTPRequestPlanFactory{
		Inventory: &codexHTTPRequestPlanTestInventory{inventory: codex.Inventory{Accounts: []codex.LogicalAccount{
			frozenDispatchTestLogicalAccount("ordinary", frozenDispatchCandidate("ordinary", "candidate-ordinary", "revision", codex.SourceManaged, false, now.Add(time.Hour))),
			frozenDispatchTestLogicalAccount("cyber", frozenDispatchCandidate("cyber", "candidate-cyber", "revision", codex.SourceManaged, false, now.Add(time.Hour))),
		}}},
		Routes:            &codexHTTPRequestPlanTestSnapshotter{snapshot: CodexLeaseRouteSnapshot{Classification: CodexRestoredLaneUnseen, JournalGeneration: 1}},
		Runtime:           &codexHTTPRequestPlanTestRuntime{handle: &CodexLeaseRequestHandle{}},
		DefaultAccountKey: "ordinary", SessionPolicy: routing.Resolver(), CyberEligibility: eligibility,
		DispatchPermits: permits, Authority: CodexLeaseAuthorityPolicy{ModeEpoch: 1, Authoritative: true},
		Now: func() time.Time { return now },
	}
	ctx = withRuntimeCallerAuthority(ctx, RuntimeCallerAuthorityV1{
		Domain: NormalCallerLocal, SubjectID: "local", ConsumptionDigest: strings.Repeat("a", 64),
	})
	route := func(session, turn, programme string, want codex.AccountKey, forwarded ...string) {
		t.Helper()
		body := frozenRequestBody("gpt-6-sol", CodexRequestTurn, "full history")
		body = bytes.Replace(body, []byte(`"session_id":"session"`), []byte(`"session_id":"`+session+`"`), 1)
		body = bytes.Replace(body, []byte(`"turn_id":"turn"`), []byte(`"turn_id":"`+turn+`"`), 1)
		if programme != "" {
			body = []byte(strings.TrimSuffix(string(body), "}") + `,"access_programs":{"cyber":"` + programme + `"}}`)
		}
		prepared, err := factory.Build(ctx, CodexHTTPRequestPlanInput{Encoded: body})
		if err != nil {
			t.Fatal(err)
		}
		defer prepared.Frozen.Release()
		if got := prepared.Dispatch.Accounts()[0].Choice().AccountKey; got != want {
			t.Fatalf("%s/%s programme %q selected account %q, want %q", session, turn, programme, got, want)
		}
		replay, err := prepared.Frozen.Replay()
		if err != nil {
			t.Fatal(err)
		}
		defer replay.Release()
		wantBody := body
		if len(forwarded) != 0 {
			wantBody = []byte(strings.TrimSuffix(string(body), "}") + `,"access_programs":{"cyber":"` + forwarded[0] + `"}}`)
		}
		if sent := readFrozenRequestReplay(t, replay); !bytes.Equal(sent, wantBody) {
			t.Fatalf("replay changed the request body: %s", sent)
		}
	}

	route("session", "initial", "", "ordinary")
	route("session", "standard", "standard", "ordinary")
	if len(routing.Current().SessionBindings) != 0 {
		t.Fatal("standard traffic created a session binding")
	}
	route("session", "enabled", "daybreak_blue", "cyber")
	bound := routing.Current()
	if len(bound.SessionBindings) != 1 || bound.SessionBindings[0].PoolID != testPoolIDA || bound.SessionBindings[0].DaybreakProgramme != "daybreak_blue" {
		t.Fatalf("explicit Daybreak request did not persist a Cyber pool binding: %+v", bound.SessionBindings)
	}
	reopened, err := OpenRoutingPolicyStore(ctx, fsys, directory, publisher, bytes.NewReader(make([]byte, 32)), key)
	if err != nil {
		t.Fatal(err)
	}
	if got := reopened.Current().SessionBindings; !slices.Equal(got, bound.SessionBindings) {
		t.Fatalf("reopened bindings = %+v, want %+v", got, bound.SessionBindings)
	}
	factory.SessionPolicy = reopened.Resolver()
	factory.CyberEligibility.routing = reopened
	route("session", "repeat", "daybreak_blue", "cyber")
	if got := reopened.Current().RoutingGeneration; got != bound.RoutingGeneration {
		t.Fatalf("same binding republished routing policy: generation %d, want %d", got, bound.RoutingGeneration)
	}
	route("session", "later", "", "cyber")
	route("other-session", "later", "", "ordinary")
	factory.Capacity = NewCodexCapacityLedger(func() time.Time { return now }, time.Hour)
	frozenDispatchObserveCapacity(t, factory.Capacity, "ordinary", CapacityBucketBase, 50, now)
	later, err := ParseCodexProtocolRequest(frozenRequestBody("gpt-6-sol", CodexRequestTurn, "later"), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if factory.ShouldResetCyberOff(ctx, later, "cyber") {
		t.Fatal("omitted programme requested a WebSocket reset for the bound session")
	}
	later.CyberAccessProgram = "standard"
	if !factory.ShouldResetCyberOff(ctx, later, "cyber") {
		t.Fatal("explicit standard did not request a WebSocket reset for the cheaper available account")
	}
	prewarm := []byte(`{"type":"response.create","model":"gpt-6-sol","generate":false,"client_metadata":{"x-codex-turn-metadata":{"session_id":"session","thread_id":"thread","turn_id":"","request_kind":"prewarm"}},"input":[]}`)
	dispatch, err := factory.planWebSocketPrewarm(ctx, CodexHTTPRequestPlanInput{Encoded: prewarm})
	if err != nil {
		t.Fatal(err)
	}
	if accounts := dispatch.Accounts(); len(accounts) != 1 || accounts[0].Choice().AccountKey != "cyber" {
		t.Fatalf("prewarm dispatch = %+v, want Cyber pool accounts", accounts)
	}
	if reopened.Current().RoutingGeneration != bound.RoutingGeneration {
		t.Fatal("omitted programme republished the task binding")
	}
	saved := &testCodexDaybreakState{enabled: true, goalActive: true}
	factory.DaybreakState = saved
	route("session", "goal-continuation", "", "cyber", "daybreak_blue")
	route("other-session", "goal-continuation", "", "ordinary")
	saved.goalActive = false
	route("session", "non-goal", "", "cyber")
	saved.goalActive = true
	saved.enabled = false
	if !factory.ShouldResetCyberOff(ctx, later, "cyber") {
		t.Fatal("disabled Daybreak did not allow a WebSocket reset to an ordinary account")
	}
	route("session", "toggle-off", "", "ordinary")
	saved.enabled = true

	manual := reopened.Current()
	manual.SessionBindings = append(manual.SessionBindings, SessionBindingV2{
		SessionDigest: reopened.SessionDigest([]byte("session")), PoolID: testPoolIDB,
	})
	advanceRoutingPolicy(&manual)
	if err := reopened.Publish(manual); err != nil {
		t.Fatal(err)
	}
	if err := reopened.RenamePool("Cyber", "Security Research"); err != nil {
		t.Fatal(err)
	}
	factory.SessionPolicy.Replace(reopened.Current())
	route("session", "after-rename", "daybreak_blue", "cyber")
	if got := permits.requests[len(permits.requests)-1].PoolID; got != testPoolIDA {
		t.Fatalf("Daybreak binding did not preserve pool identity across rename: %q", got)
	}
	route("session", "manual-binding", "", "cyber", "daybreak_blue")
	route("session", "disabled", "standard", "ordinary")
	if got := permits.requests[len(permits.requests)-1].PoolID; got != testPoolIDB {
		t.Fatalf("ordinary request lost manual binding: %q", got)
	}
	if bindings := reopened.Current().SessionBindings; len(bindings) != 1 || bindings[0].PoolID != testPoolIDB {
		t.Fatalf("explicit standard did not clear only the automatic binding: %+v", bindings)
	}
	route("session", "after-disable", "", "ordinary")
}

func TestCodexHTTPRequestPlanFactoryUsesDaybreakEvidenceWithoutRoutingPolicy(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	inventory := codex.Inventory{Accounts: []codex.LogicalAccount{
		frozenDispatchTestLogicalAccount("ordinary", frozenDispatchCandidate("ordinary", "ordinary-candidate", "ordinary-revision", codex.SourceSystem, false, now.Add(time.Hour))),
		frozenDispatchTestLogicalAccount("second", frozenDispatchCandidate("second", "second-candidate", "second-revision", codex.SourceSystem, false, now.Add(time.Hour))),
	}}
	for _, test := range []struct {
		name, model, programme string
		want                   codex.AccountKey
	}{
		{name: "explicit Blue", model: "gpt-6-sol", programme: "daybreak_blue", want: "second"},
		{name: "Blue alias", model: "gpt-daybreak-blue-latest", want: "second"},
		{name: "no positive evidence", model: "gpt-6-sol", programme: "daybreak_blue"},
		{name: "explicit Standard", model: "gpt-6-sol", programme: "standard", want: "ordinary"},
	} {
		t.Run(test.name, func(t *testing.T) {
			eligibility := NewCyberEligibilityStore(nil)
			if test.want != "" {
				eligibility.ReplaceAccount("second", map[string]map[string]CyberAccessState{test.model: {"daybreak_blue": CyberAccessEligible}})
			}
			eligibility.ReplaceAccount("ordinary", map[string]map[string]CyberAccessState{test.model: {"daybreak_blue": CyberAccessIneligible}})
			runtime := &codexHTTPRequestPlanTestRuntime{handle: &CodexLeaseRequestHandle{account: test.want}}
			factory := codexHTTPRequestPlanTestFactory(runtime)
			factory.Inventory = &codexHTTPRequestPlanTestInventory{inventory: inventory}
			factory.DefaultAccountKey = "ordinary"
			factory.CyberEligibility = eligibility
			factory.Now = func() time.Time { return now }

			body := frozenRequestBody(test.model, CodexRequestTurn, "full history")
			if test.programme != "" {
				body = []byte(strings.TrimSuffix(string(body), "}") + `,"access_programs":{"cyber":"` + test.programme + `"}}`)
			}
			prepared, err := factory.Build(t.Context(), CodexHTTPRequestPlanInput{Encoded: body})
			if test.want == "" {
				var planErr *CodexHTTPRequestPlanError
				if !errors.As(err, &planErr) || planErr.Reason != CodexRequestFailureCapabilityRouteUnavailable {
					t.Fatalf("error = %v, want capability route unavailable", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer prepared.Frozen.Release()
			if got := prepared.Dispatch.Accounts()[0].Choice().AccountKey; got != test.want {
				t.Fatalf("selected account = %q, want %q", got, test.want)
			}
		})
	}
}

func TestCodexHTTPRequestPlanFactorySwitchesCyberOnAndOff(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	key := []byte("01234567890123456789012345678901")
	policy := RoutingPolicyV2{
		SchemaVersion: 2, AuthorityGeneration: 1, RoutingGeneration: 7, EffectiveGeneration: 1,
		Pools: []AccountPoolV2{
			{ID: testPoolIDA, Name: "Cyber", Value: 10, Members: []codex.AccountKey{"cyber-a", "cyber-b"}},
			{ID: testPoolIDB, Name: "Ordinary", Members: []codex.AccountKey{"ordinary"}},
		},
		SessionBindings: []SessionBindingV2{{SessionDigest: keyedSessionDigest(key, []byte("session")), PoolID: testPoolIDB}},
	}
	eligibility := NewCyberEligibilityStore(&RoutingPolicyStore{current: &policy})
	eligibility.ReplaceAccount("ordinary", map[string]map[string]CyberAccessState{"gpt-6-sol": {"daybreak_blue": CyberAccessIneligible, "daybreak_red": CyberAccessIneligible}})
	eligibility.ReplaceAccount("cyber-a", map[string]map[string]CyberAccessState{"gpt-6-sol": {"daybreak_blue": CyberAccessEligible, "daybreak_red": CyberAccessEligible}})
	eligibility.ReplaceAccount("cyber-b", map[string]map[string]CyberAccessState{"gpt-6-sol": {"daybreak_blue": CyberAccessIneligible, "daybreak_red": CyberAccessIneligible}})
	inventory := codex.Inventory{Accounts: []codex.LogicalAccount{
		frozenDispatchTestLogicalAccount("ordinary", frozenDispatchCandidate("ordinary", "ordinary-candidate", "ordinary-revision", codex.SourceSystem, false, now.Add(time.Hour))),
		frozenDispatchTestLogicalAccount("cyber-a", frozenDispatchCandidate("cyber-a", "cyber-a-candidate", "cyber-a-revision", codex.SourceSystem, false, now.Add(time.Hour))),
		frozenDispatchTestLogicalAccount("cyber-b", frozenDispatchCandidate("cyber-b", "cyber-b-candidate", "cyber-b-revision", codex.SourceSystem, false, now.Add(time.Hour))),
	}}
	for _, test := range []struct {
		name       string
		previous   codex.AccountKey
		programme  string
		want       codex.AccountKey
		wantPoolID PoolID
	}{
		{name: "enabled after ordinary", previous: "ordinary", programme: "daybreak_blue", want: "cyber-a", wantPoolID: testPoolIDA},
		{name: "red remains Cyber", previous: "ordinary", programme: "daybreak_red", want: "cyber-a", wantPoolID: testPoolIDA},
		{name: "disabled after Cyber", previous: "cyber-a", want: "ordinary", wantPoolID: testPoolIDB},
		{name: "standard disables Cyber", previous: "cyber-a", programme: "standard", want: "ordinary", wantPoolID: testPoolIDB},
	} {
		t.Run(test.name, func(t *testing.T) {
			runtime := &codexHTTPRequestPlanTestRuntime{handle: &CodexLeaseRequestHandle{account: test.want}}
			permits := &sessionPolicyPermitRecorder{}
			factory := &CodexHTTPRequestPlanFactory{
				Inventory: &codexHTTPRequestPlanTestInventory{inventory: inventory},
				Routes: &codexHTTPRequestPlanTestSnapshotter{snapshot: CodexLeaseRouteSnapshot{
					Classification: CodexRestoredLaneUnseen, JournalGeneration: 1,
					AffinityPresent: true, AffinityAccountKey: test.previous, AffinityRequiresAccount: true,
				}},
				Runtime: runtime, DefaultAccountKey: "ordinary",
				SessionPolicy: NewSessionPolicyResolver(key, policy), CyberEligibility: eligibility,
				DispatchPermits: permits, Authority: CodexLeaseAuthorityPolicy{ModeEpoch: 1, Authoritative: true},
				Now: func() time.Time { return now },
			}
			body := frozenRequestBody("gpt-6-sol", CodexRequestTurn, "full history")
			if test.programme != "" {
				body = []byte(strings.TrimSuffix(string(body), "}") + `,"access_programs":{"cyber":"` + test.programme + `"}}`)
			}
			ctx := withRuntimeCallerAuthority(context.Background(), RuntimeCallerAuthorityV1{
				Domain: NormalCallerLocal, SubjectID: "local", ConsumptionDigest: strings.Repeat("a", 64),
			})
			prepared, err := factory.Build(ctx, CodexHTTPRequestPlanInput{Encoded: body})
			if err != nil {
				t.Fatal(err)
			}
			defer prepared.Frozen.Release()
			if got := prepared.Dispatch.Accounts()[0].Choice().AccountKey; got != test.want {
				t.Fatalf("selected account = %q, want %q", got, test.want)
			}
			if runtime.plan.RequiresAccountContinuity {
				t.Fatal("full-history account switch required old account")
			}
			if len(permits.requests) != 1 || permits.requests[0].PoolID != test.wantPoolID {
				t.Fatalf("request permits = %+v, want pool %q", permits.requests, test.wantPoolID)
			}
			if test.programme != "" {
				if got := prepared.Dispatch.AccountUnavailableResetCandidates(); len(got) != 0 {
					t.Fatalf("ineligible accounts included in reset = %v", got)
				}
			}
		})
	}
}

func TestCodexHTTPRequestPlanFactoryResetsCyberOffDeltaOnlyForCheaperAvailableAccount(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	policy := RoutingPolicyV2{
		SchemaVersion: 2, AuthorityGeneration: 1, RoutingGeneration: 1, EffectiveGeneration: 1,
		Pools: []AccountPoolV2{{ID: testPoolIDA, Name: "Cyber", Value: 10, Members: []codex.AccountKey{"cyber"}}},
	}
	eligibility := NewCyberEligibilityStore(&RoutingPolicyStore{current: &policy})
	inventory := codex.Inventory{Accounts: []codex.LogicalAccount{
		frozenDispatchTestLogicalAccount("ordinary", frozenDispatchCandidate("ordinary", "ordinary-candidate", "ordinary-revision", codex.SourceSystem, false, now.Add(time.Hour))),
		frozenDispatchTestLogicalAccount("cyber", frozenDispatchCandidate("cyber", "cyber-candidate", "cyber-revision", codex.SourceSystem, false, now.Add(time.Hour))),
	}}
	factory := &CodexHTTPRequestPlanFactory{
		Inventory:        &codexHTTPRequestPlanTestInventory{inventory: inventory},
		SessionPolicy:    NewSessionPolicyResolver([]byte("01234567890123456789012345678901"), policy),
		Capacity:         NewCodexCapacityLedger(func() time.Time { return now }, time.Hour),
		CyberEligibility: eligibility, Now: func() time.Time { return now },
	}
	frozenDispatchObserveCapacity(t, factory.Capacity, "ordinary", CapacityBucketBase, 50, now)
	ctx := withRuntimeCallerAuthority(context.Background(), RuntimeCallerAuthorityV1{Domain: NormalCallerLocal, SubjectID: "local"})
	protocol := CodexProtocolRequest{Model: "gpt-5", Metadata: CodexTurnMetadataResult{Metadata: CodexTurnMetadata{SessionID: "session"}}}
	if !factory.ShouldResetCyberOff(ctx, protocol, "cyber") {
		t.Fatal("cheaper ordinary account did not trigger full-history retry")
	}
	protocol.CyberAccessProgram = "daybreak_blue"
	if factory.ShouldResetCyberOff(ctx, protocol, "cyber") {
		t.Fatal("active Cyber request triggered Cyber-off retry")
	}
	protocol.CyberAccessProgram = "standard"
	if !factory.ShouldResetCyberOff(ctx, protocol, "cyber") {
		t.Fatal("standard access did not trigger full-history retry towards ordinary quota")
	}
	protocol.CyberAccessProgram = ""
	factory.PinnedAccountKey = "cyber"
	if factory.ShouldResetCyberOff(ctx, protocol, "cyber") {
		t.Fatal("explicit pin triggered Cyber-off retry")
	}
	factory.PinnedAccountKey = ""
	inventory.Accounts[0].Routable = false
	if factory.ShouldResetCyberOff(ctx, protocol, "cyber") {
		t.Fatal("unroutable ordinary account triggered Cyber-off retry")
	}
	inventory.Accounts[0].Routable = true
	factory.Capacity = NewCodexCapacityLedger(func() time.Time { return now }, time.Hour)
	frozenDispatchObserveCapacity(t, factory.Capacity, "ordinary", CapacityBucketBase, 0, now)
	if factory.ShouldResetCyberOff(ctx, protocol, "cyber") {
		t.Fatal("exhausted ordinary account triggered Cyber-off retry")
	}
}

func TestCodexHTTPRequestPlanFactoryKeepsCyberOffContinuationWithoutKnownAlternativeCapacity(t *testing.T) {
	for _, test := range []struct {
		name    string
		observe func(*CodexCapacityLedger, time.Time)
	}{
		{name: "no observation"},
		{name: "exhausted usage is advisory", observe: func(ledger *CodexCapacityLedger, now time.Time) {
			ledger.ObserveQuotaSnapshot("ordinary", QuotaSnapshot{FetchedAt: now, Result: quota.Result{
				Status: quota.StatusExhausted, Windows: map[quota.WindowName]quota.Window{
					quota.Window7Day: {RemainingPct: 0, ResetAtUnix: now.Add(time.Hour).Unix()},
				},
			}})
		}},
		{name: "positive observation expired", observe: func(ledger *CodexCapacityLedger, now time.Time) {
			frozenDispatchObserveCapacity(t, ledger, "ordinary", CapacityBucketBase, 80, now.Add(-2*time.Hour))
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			now := time.Unix(1_700_000_000, 0).UTC()
			policy := RoutingPolicyV2{
				SchemaVersion: 2, AuthorityGeneration: 1, RoutingGeneration: 1, EffectiveGeneration: 1,
				Pools: []AccountPoolV2{{ID: testPoolIDA, Name: "Cyber", Value: 10, Members: []codex.AccountKey{"cyber"}}},
			}
			inventory := codex.Inventory{Accounts: []codex.LogicalAccount{
				frozenDispatchTestLogicalAccount("ordinary", frozenDispatchCandidate("ordinary", "ordinary-candidate", "ordinary-revision", codex.SourceManaged, false, now.Add(time.Hour))),
				frozenDispatchTestLogicalAccount("cyber", frozenDispatchCandidate("cyber", "cyber-candidate", "cyber-revision", codex.SourceManaged, false, now.Add(time.Hour))),
			}}
			ledger := NewCodexCapacityLedger(func() time.Time { return now }, time.Hour)
			frozenDispatchObserveCapacity(t, ledger, "cyber", CapacityBucketBase, 60, now)
			if test.observe != nil {
				test.observe(ledger, now)
			}
			factory := &CodexHTTPRequestPlanFactory{
				Inventory: &codexHTTPRequestPlanTestInventory{inventory: inventory}, Capacity: ledger,
				SessionPolicy:    NewSessionPolicyResolver([]byte("01234567890123456789012345678901"), policy),
				CyberEligibility: NewCyberEligibilityStore(&RoutingPolicyStore{current: &policy}), Now: func() time.Time { return now },
			}
			ctx := withRuntimeCallerAuthority(context.Background(), RuntimeCallerAuthorityV1{Domain: NormalCallerLocal, SubjectID: "local"})
			protocol := CodexProtocolRequest{Model: "gpt-6.1-sol", Metadata: CodexTurnMetadataResult{Metadata: CodexTurnMetadata{SessionID: "unbound"}}}
			if view := ledger.Capacity("ordinary", CapacityBucketBase); view.State != CapacityUnknown {
				t.Fatalf("alternative capacity = %+v, want unknown", view)
			}
			// Pool membership alone is not a reason to interrupt an ordinary continuation.
			if factory.ShouldResetCyberOff(ctx, protocol, "cyber") {
				t.Fatal("unknown alternative capacity interrupted usable unbound continuation")
			}
		})
	}
}

func TestCodexHTTPRequestPlanFactoryCyberOffResetPreservesSystemAccount(t *testing.T) {
	for _, test := range []struct {
		name          string
		systemAccount codex.AccountKey
		ordinaryValue PoolValue
		activeExpiry  bool
		wantReset     bool
	}{
		{name: "ordinary Cyber stays ahead of system", systemAccount: "ordinary"},
		{name: "system Cyber yields to maximum pool value", systemAccount: "cyber", ordinaryValue: ^PoolValue(0), wantReset: true},
		{name: "earlier weekly reset keeps active socket", systemAccount: "cyber", activeExpiry: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			now := time.Unix(1_700_000_000, 0).UTC()
			policy := RoutingPolicyV2{
				SchemaVersion: 2, AuthorityGeneration: 1, RoutingGeneration: 1, EffectiveGeneration: 1,
				Pools: []AccountPoolV2{
					{ID: testPoolIDA, Name: "Cyber", Value: 10, Members: []codex.AccountKey{"cyber"}},
					{ID: testPoolIDB, Name: "Ordinary", Value: test.ordinaryValue, Members: []codex.AccountKey{"ordinary"}},
				},
			}
			var inventory codex.Inventory
			for _, key := range []codex.AccountKey{"ordinary", "cyber"} {
				account := frozenDispatchTestLogicalAccount(key,
					frozenDispatchCandidate(key, "candidate", "revision", codex.SourceExternal, false, now.Add(time.Hour)))
				account.Active = key == test.systemAccount
				inventory.Accounts = append(inventory.Accounts, account)
			}
			factory := &CodexHTTPRequestPlanFactory{
				Inventory:        &codexHTTPRequestPlanTestInventory{inventory: inventory},
				SessionPolicy:    NewSessionPolicyResolver([]byte("01234567890123456789012345678901"), policy),
				Capacity:         NewCodexCapacityLedger(func() time.Time { return now }, time.Hour),
				CyberEligibility: NewCyberEligibilityStore(&RoutingPolicyStore{current: &policy}),
				Now:              func() time.Time { return now },
			}
			frozenDispatchObserveCapacity(t, factory.Capacity, "ordinary", CapacityBucketBase, 50, now)
			if test.activeExpiry {
				factory.Capacity.ObserveQuotaSnapshot("cyber", QuotaSnapshot{
					FetchedAt: now,
					Result: quota.Result{Windows: map[quota.WindowName]quota.Window{
						quota.Window7Day: {RemainingPct: 28, ResetAtUnix: now.Add(time.Hour).Unix()},
					}},
				})
			}
			ctx := withRuntimeCallerAuthority(context.Background(), RuntimeCallerAuthorityV1{Domain: NormalCallerLocal, SubjectID: "local"})
			protocol := CodexProtocolRequest{Model: "gpt-5", Metadata: CodexTurnMetadataResult{Metadata: CodexTurnMetadata{SessionID: "session"}}}
			if got := factory.ShouldResetCyberOff(ctx, protocol, "cyber"); got != test.wantReset {
				t.Fatalf("Cyber-off reset = %t, want %t", got, test.wantReset)
			}
		})
	}
}

func codexHTTPRequestPlanTestFactory(runtime CodexHTTPRequestPlanRuntime) *CodexHTTPRequestPlanFactory {
	now := time.Unix(1_700_000_000, 0).UTC()
	account := frozenDispatchTestLogicalAccount("account",
		frozenDispatchCandidate("account", "candidate", "revision", codex.SourceSystem, false, now.Add(time.Hour)),
	)
	return &CodexHTTPRequestPlanFactory{
		Inventory: &codexHTTPRequestPlanTestInventory{inventory: codex.Inventory{Accounts: []codex.LogicalAccount{account}}},
		Routes: &codexHTTPRequestPlanTestSnapshotter{snapshot: CodexLeaseRouteSnapshot{
			JournalGeneration: 1,
		}},
		Runtime:           runtime,
		DefaultAccountKey: "account",
		Authority:         CodexLeaseAuthorityPolicy{ModeEpoch: 1, Authoritative: true},
		Now:               func() time.Time { return now },
	}
}

func codexHTTPRequestPlanPlanningGateHeld(runtime *CodexLeaseRuntime, lane LaneKey) bool {
	if runtime == nil || runtime.planningGates == nil {
		return false
	}
	runtime.planningGates.mu.Lock()
	defer runtime.planningGates.mu.Unlock()
	entry := runtime.planningGates.entries[lane]
	return entry != nil && len(entry.token) == 0
}

func codexHTTPRequestPlanPlanningGateReferences(runtime *CodexLeaseRuntime, lane LaneKey) int {
	if runtime == nil || runtime.planningGates == nil {
		return 0
	}
	runtime.planningGates.mu.Lock()
	defer runtime.planningGates.mu.Unlock()
	entry := runtime.planningGates.entries[lane]
	if entry == nil {
		return 0
	}
	return entry.refs
}

func assertCodexHTTPRequestPlanError(t *testing.T, err error, code CodexHTTPRequestPlanErrorCode, private string) {
	t.Helper()
	var planErr *CodexHTTPRequestPlanError
	if !errors.As(err, &planErr) || planErr.Code != code {
		t.Fatalf("error = %#v, want code %q", err, code)
	}
	if private != "" {
		for _, formatted := range []string{err.Error(), fmt.Sprintf("%v", err), fmt.Sprintf("%+v", err)} {
			if strings.Contains(formatted, private) {
				t.Fatalf("error exposed private material: %s", formatted)
			}
		}
	}
}

func TestCodexHTTPRequestPlanFactoryProbesQuotaExhaustedBoundAccount(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	for _, test := range []struct {
		name          string
		previous      bool
		turnState     bool
		expected      bool
		restartable   bool
		allExhausted  bool
		authenticated bool
		zeroAlternate bool
	}{
		{name: "previous response", previous: true},
		{name: "zero capacity alternate", previous: true, zeroAlternate: true},
		{name: "authenticated continuation", previous: true, authenticated: true},
		{name: "turn state", turnState: true},
		{name: "expected binding", expected: true},
		{name: "restartable portable", restartable: true},
		{name: "all exhausted continuation", previous: true, allExhausted: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			inventory := codex.Inventory{Accounts: []codex.LogicalAccount{
				frozenDispatchTestLogicalAccount("account-a", frozenDispatchCandidate("account-a", "candidate-a", "revision-a", codex.SourceSystem, false, now.Add(time.Hour))),
				frozenDispatchTestLogicalAccount("account-b", frozenDispatchCandidate("account-b", "candidate-b", "revision-b", codex.SourceExternal, false, now.Add(time.Hour))),
			}}
			identity := CodexJournalRecordIdentity{LaneDigest: "lane", TurnDigest: "turn", ModeEpoch: 1, Authoritative: true}
			snapshot := CodexLeaseRouteSnapshot{
				Classification: CodexRestoredLaneCurrent, JournalGeneration: 2,
				BoundAccountKey: "account-a", BoundIdentity: identity, BoundRecordGeneration: 1,
				BoundChoice:               RouteChoice{AccountKey: "account-a", EffectiveModel: "gpt-5", RequiredBuckets: []CapacityBucket{CapacityBucketBase}},
				RestartableFailedHead:     test.restartable,
				UnavailableAccountKeys:    []codex.AccountKey{"account-a"},
				QuotaExhaustedAccountKeys: []codex.AccountKey{"account-a"},
			}
			if test.allExhausted {
				snapshot.UnavailableAccountKeys = append(snapshot.UnavailableAccountKeys, "account-b")
				snapshot.QuotaExhaustedAccountKeys = append(snapshot.QuotaExhaustedAccountKeys, "account-b")
			}
			runtime := &codexHTTPRequestPlanTestRuntime{handle: &CodexLeaseRequestHandle{account: "account-a"}}
			factory := &CodexHTTPRequestPlanFactory{
				Inventory: &codexHTTPRequestPlanTestInventory{inventory: inventory},
				Routes:    &codexHTTPRequestPlanTestSnapshotter{snapshot: snapshot}, Runtime: runtime,
				DefaultAccountKey: "account-a", Authority: CodexLeaseAuthorityPolicy{ModeEpoch: 1, Authoritative: true},
				Now: func() time.Time { return now },
			}
			if test.zeroAlternate {
				capacity := NewCodexCapacityLedger(func() time.Time { return now }, time.Hour)
				frozenDispatchObserveCapacity(t, capacity, "account-b", CapacityBucketBase, 0, now)
				factory.Capacity = capacity
			}
			key := []byte("01234567890123456789012345678901")
			factory.SessionPolicy = NewSessionPolicyResolver(key, routingPolicyV2ForTest(RoutingPolicyV1{
				SchemaVersion: 1, AuthorityGeneration: 1, RoutingGeneration: 1, EffectiveGeneration: 1,
				Pools:           []AccountPoolV1{{Name: "team", Members: []codex.AccountKey{"account-a", "account-b"}}},
				SessionBindings: []SessionBindingV1{{SessionDigest: keyedSessionDigest(key, []byte("session")), Pool: "team"}},
			}))
			permits := &sessionPolicyPermitRecorder{}
			factory.DispatchPermits = permits
			ctx := withRuntimeCallerAuthority(context.Background(), RuntimeCallerAuthorityV1{Domain: NormalCallerLocal, SubjectID: "local-caller", ConsumptionDigest: strings.Repeat("a", 64)})
			if test.authenticated {
				ctx = withRuntimeCallerAuthority(ctx, RuntimeCallerAuthorityV1{Domain: NormalCallerCodex, SubjectID: "account-a", IndexEpoch: 1, ConsumptionDigest: strings.Repeat("a", 64)})
				ctx = withRuntimeCallerIdentity(ctx, "account-a\x00candidate-a\x00revision-a")
			}
			input := CodexHTTPRequestPlanInput{Encoded: frozenRequestBody("gpt-5", CodexRequestTurn, "private-body")}
			if test.previous {
				input.Encoded = []byte(strings.TrimSuffix(string(input.Encoded), "}") + `,"previous_response_id":"response-a"}`)
			}
			if test.turnState {
				input.Headers = http.Header{"X-Codex-Turn-State": {"private-turn-state"}}
			}
			if test.expected {
				input.ExpectedBound = &CodexLeaseBoundExpectation{Identity: identity, AccountKey: "account-a", RecordGeneration: 1}
			}
			prepared, err := factory.Build(ctx, input)
			if err != nil {
				t.Fatal(err)
			}
			defer prepared.Frozen.Release()
			if prepared.portableQuotaRetry != !test.previous {
				t.Fatalf("portable quota retry = %t", prepared.portableQuotaRetry)
			}
			if len(permits.requests) != 1 || !slices.Equal(permits.requests[0].AllowedAccounts, []codex.AccountKey{"account-a"}) {
				t.Fatalf("bound probe permit scope = %#v, want only account-a", permits.requests)
			}
			accounts := prepared.Dispatch.Accounts()
			if len(accounts) != 1 || accounts[0].Choice().AccountKey != "account-a" {
				t.Fatalf("bound probe accounts = %#v, want only account-a", accounts)
			}
			if !runtime.plan.QuotaExhaustionProbe {
				t.Fatal("bound account was not a quota probe")
			}
			for _, slot := range runtime.plan.Slots {
				if slot.AccountKey != "account-a" {
					t.Fatalf("quota probe contains alternate slot: %#v", slot)
				}
			}
			wantReset := []codex.AccountKey{"account-b"}
			if test.allExhausted || test.zeroAlternate {
				wantReset = nil
			}
			if got := prepared.Dispatch.AccountUnavailableResetCandidates(); !slices.Equal(got, wantReset) {
				t.Fatalf("reset candidates = %v, want %v", got, wantReset)
			}
		})
	}
}
