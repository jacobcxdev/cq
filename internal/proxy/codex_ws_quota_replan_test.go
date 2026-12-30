package proxy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	codex "github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/quota"
)

func restoreTestCodexQuota(capacity *CodexCapacityLedger, account codex.AccountKey, now time.Time) {
	usage := resetTestSnapshot(now, quota.Window7Day, 100)
	exact := 100.0
	usage.Result.Windows[quota.Window5Hour] = quota.Window{RemainingPct: 100, RemainingPctExact: &exact, ResetAtUnix: now.Add(4 * time.Hour).Unix()}
	capacity.ObserveLivePositiveQuotaSnapshot(capacity.NewObservationStream(), account, usage)
}

func TestCodexTerminatingWSBrokerRecoversWithScheduledCredit(t *testing.T) {
	for _, test := range []struct {
		name      string
		handshake bool
		anchor    string
	}{
		{name: "application"},
		{name: "handshake", handshake: true},
		{name: "anchored continuation", anchor: "response-a-seed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			coordinator, _, factory, ctx := codexWSQuotaReplanFixtureWithAnchor(t, test.anchor)
			inventory := factory.Inventory.(*codexHTTPRequestPlanTestInventory)
			inventory.inventory.Accounts = inventory.inventory.Accounts[:1]
			factory.Capacity = NewCodexCapacityLedger(factory.Now, time.Hour)
			factory.RecoverScheduledQuota = func(ctx context.Context, accounts []codex.AccountKey) bool {
				if !reflect.DeepEqual(accounts, []codex.AccountKey{"account-a"}) {
					t.Errorf("recovery candidates = %v, want account A", accounts)
					return false
				}
				restoreTestCodexQuota(factory.Capacity, "account-a", factory.Now())
				if _, err := coordinator.RedistributeTaskAffinitiesForReset(ctx, "account-a", "refill-a"); err != nil {
					t.Errorf("notify routing of reset: %v", err)
					return false
				}
				return true
			}
			extra := ""
			if test.anchor != "" {
				extra = `,"previous_response_id":"` + test.anchor + `"`
			}
			frame := codexTerminatingWSFrame("turn-a", extra)
			created := []byte(`{"type":"response.created","response":{"id":"refilled-response"}}`)
			completed := []byte(`{"type":"response.completed","response":{"id":"refilled-response","end_turn":true}}`)
			rejected := &codexWSBrokerConnStub{reads: []codexWSBrokerRead{{messageType: websocket.TextMessage, payload: codexWSBrokerHard429()}}}
			refilled := &codexWSBrokerConnStub{reads: []codexWSBrokerRead{{messageType: websocket.TextMessage, payload: created}, {messageType: websocket.TextMessage, payload: completed}}}
			dialer := &codexWSBrokerDialerStub{connections: map[codex.AccountKey][]websocketRelayConn{"account-a": {rejected, refilled}}}
			if test.handshake {
				dialer.connections["account-a"] = []websocketRelayConn{refilled}
				dialer.outcomes = map[codex.AccountKey][]codexWSBrokerDialOutcome{"account-a": {
					{response: &http.Response{StatusCode: http.StatusTooManyRequests, Header: make(http.Header)}, body: codexWSBrokerHard429(), err: errors.New("quota rejected")},
				}}
			}
			var downstream *codexWSBrokerConnStub
			wantDials, wantWrites := []codex.AccountKey{"account-a", "account-a"}, [][]byte{frame}
			if test.anchor != "" {
				candidate := inventory.inventory.Accounts[0].Candidates[0]
				rejected.reads = append(rejected.reads, refilled.reads...)
				refilled = rejected
				active := codexWSActiveUpstream{conn: refilled, account: "account-a", generation: 1,
					attempt: CandidateAttempt{Candidate: candidate.Ref, Source: candidate.Source}}
				defer closeCodexWSActiveUpstream(&active)
				pending, err := newCodexWSPendingFrame(websocket.TextMessage, frame)
				if err != nil {
					t.Fatal(err)
				}
				defer pending.Release()
				broker, err := newCodexTerminatingWSBroker(codexTerminatingWSBrokerConfig{
					Plans: factory, Upstream: dialer, UpstreamURL: "wss://example.invalid/responses", DownstreamGeneration: 1,
				})
				if err != nil {
					t.Fatal(err)
				}
				downstream = &codexWSBrokerConnStub{controlWrites: make(chan codexWSBrokerWrite, 16)}
				if err := broker.serveFrame(ctx, downstream, pending, &active); err != nil {
					t.Fatal(err)
				}
				wantDials, wantWrites = nil, [][]byte{frame, frame}
			} else {
				downstream = codexWSQuotaReplanServe(t, ctx, factory, dialer, frame)
			}
			if got := downstream.writtenPayloads(); !reflect.DeepEqual(got, [][]byte{created, completed}) || len(downstream.controlWrites) != 0 {
				t.Fatalf("downstream writes = %q, dials=%v, closes=%d, want uninterrupted refilled response", got, dialer.accounts, len(downstream.controlWrites))
			}
			if got := dialer.accounts; !reflect.DeepEqual(got, wantDials) {
				t.Fatalf("dial accounts = %v, want %v", got, wantDials)
			}
			if got := refilled.writtenPayloads(); !reflect.DeepEqual(got, wantWrites) {
				t.Fatalf("replay frame = %q, want original frame", got)
			}
		})
	}
}

func TestCodexTerminatingWSBrokerReplansAuthenticatedPortableQuotaRejection(t *testing.T) {
	for _, handshake := range []bool{false, true} {
		name := "application"
		if handshake {
			name = "handshake"
		}
		t.Run(name, func(t *testing.T) {
			coordinator, seed, factory, ctx := codexWSQuotaReplanFixture(t)
			frame := codexTerminatingWSFrame("turn-a", "")
			created := []byte(`{"type":"response.created","response":{"id":"response-b"}}`)
			completed := []byte(`{"type":"response.completed","response":{"id":"response-b","end_turn":true}}`)
			upstreamA := &codexWSBrokerConnStub{reads: []codexWSBrokerRead{{messageType: websocket.TextMessage, payload: codexWSBrokerHard429()}}}
			upstreamB := &codexWSBrokerConnStub{reads: []codexWSBrokerRead{{messageType: websocket.TextMessage, payload: created}, {messageType: websocket.TextMessage, payload: completed}}}
			dialer := &codexWSBrokerDialerStub{connections: map[codex.AccountKey][]websocketRelayConn{"account-a": {upstreamA}, "account-b": {upstreamB}}}
			if handshake {
				dialer.outcomes = map[codex.AccountKey][]codexWSBrokerDialOutcome{"account-a": {{response: &http.Response{StatusCode: http.StatusTooManyRequests, Header: make(http.Header)}, body: codexWSBrokerHard429(), err: errors.New("quota rejected")}}}
			}
			downstream := codexWSQuotaReplanServe(t, ctx, factory, dialer, frame)
			if got := dialer.accounts; !reflect.DeepEqual(got, []codex.AccountKey{"account-a", "account-b"}) {
				t.Fatalf("dial accounts = %v, want bound account then replacement", got)
			}
			if got := downstream.writtenPayloads(); !reflect.DeepEqual(got, [][]byte{created, completed}) {
				t.Fatalf("downstream writes = %q, want only replacement response", got)
			}
			downstream.mu.Lock()
			controls := downstream.controlWrites
			downstream.mu.Unlock()
			if len(controls) != 0 {
				t.Fatal("transparent quota failover sent downstream control frame")
			}
			if got := upstreamB.writtenPayloads(); !reflect.DeepEqual(got, [][]byte{frame}) {
				t.Fatalf("replacement request = %q, want exact original frame", got)
			}
			if !handshake {
				if got := upstreamA.writtenPayloads(); !reflect.DeepEqual(got, [][]byte{frame}) {
					t.Fatalf("bound request = %q", got)
				}
			}
			snapshot, err := coordinator.LoadRouteSnapshot(ctx, seed.Key, []codex.AccountKey{"account-a", "account-b"}, seed.Authority)
			if err != nil {
				t.Fatal(err)
			}
			if snapshot.BoundAccountKey != "account-b" || !snapshot.BoundRequestCompleted {
				t.Fatalf("replacement durable binding = %#v", snapshot)
			}
		})
	}
}

func TestCodexTerminatingWSBrokerReplansToRecoveredQuotaAccount(t *testing.T) {
	coordinator, seed, factory, ctx := codexWSQuotaReplanFixture(t, "account-b")
	factory.Capacity = NewCodexCapacityLedger(factory.Now, time.Hour)
	frozenDispatchObserveCapacity(t, factory.Capacity, "account-b", CapacityBucketBase, 97, factory.Now())
	frame := codexTerminatingWSFrame("turn-a", "")
	created := []byte(`{"type":"response.created","response":{"id":"response-b"}}`)
	completed := []byte(`{"type":"response.completed","response":{"id":"response-b","end_turn":true}}`)
	dialer := &codexWSBrokerDialerStub{connections: map[codex.AccountKey][]websocketRelayConn{
		"account-a": {&codexWSBrokerConnStub{reads: []codexWSBrokerRead{
			{messageType: websocket.TextMessage, payload: codexWSBrokerHard429()},
		}}},
		"account-b": {&codexWSBrokerConnStub{reads: []codexWSBrokerRead{
			{messageType: websocket.TextMessage, payload: created},
			{messageType: websocket.TextMessage, payload: completed},
		}}},
	}}
	downstream := codexWSQuotaReplanServe(t, ctx, factory, dialer, frame)
	if got := dialer.accounts; !reflect.DeepEqual(got, []codex.AccountKey{"account-a", "account-b"}) {
		t.Fatalf("dial accounts = %v, want bound account then recovered account", got)
	}
	if got := downstream.writtenPayloads(); !reflect.DeepEqual(got, [][]byte{created, completed}) {
		t.Fatalf("downstream writes = %q, want only recovered account response", got)
	}
	if len(downstream.controlWrites) != 0 {
		t.Fatal("transparent recovery sent downstream control frame")
	}
	snapshot, err := coordinator.LoadRouteSnapshot(ctx, seed.Key, []codex.AccountKey{"account-a", "account-b"}, seed.Authority)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.BoundAccountKey != "account-b" || !snapshot.BoundRequestCompleted ||
		!reflect.DeepEqual(snapshot.QuotaExhaustedAccountKeys, []codex.AccountKey{"account-a"}) {
		t.Fatalf("snapshot after recovered account completed = %#v", snapshot)
	}
}

func TestCodexTerminatingWSBrokerBoundsAuthenticatedPortableQuotaReplans(t *testing.T) {
	_, _, factory, ctx := codexWSQuotaReplanFixture(t)
	inventory := factory.Inventory.(*codexHTTPRequestPlanTestInventory)
	inventory.inventory.Accounts = append(inventory.inventory.Accounts, frozenDispatchTestLogicalAccount("account-c", frozenDispatchCandidate("account-c", "candidate-c", "revision-c", codex.SourceExternal, false, factory.Now().Add(time.Hour))))
	frame := codexTerminatingWSFrame("turn-a", "")
	rejected := func() *codexWSBrokerConnStub {
		return &codexWSBrokerConnStub{reads: []codexWSBrokerRead{{messageType: websocket.TextMessage, payload: codexWSBrokerHard429()}}}
	}
	dialer := &codexWSBrokerDialerStub{connections: map[codex.AccountKey][]websocketRelayConn{"account-a": {rejected()}, "account-b": {rejected()}, "account-c": {rejected()}}}
	downstream := codexWSQuotaReplanServe(t, ctx, factory, dialer, frame)
	if got := dialer.accounts; !reflect.DeepEqual(got, []codex.AccountKey{"account-a", "account-b", "account-c"}) {
		t.Fatalf("exhausted pool attempts = %v, want each account once", got)
	}
	if got := downstream.writtenPayloads(); len(got) != 1 || !bytes.Contains(got[0], []byte("usage_limit_reached")) {
		t.Fatalf("exhausted pool replies = %q, want one final quota error", got)
	}
}

func TestCodexTerminatingWSBrokerDoesNotReplanAuthenticatedQuotaAfterAdmission(t *testing.T) {
	_, _, factory, ctx := codexWSQuotaReplanFixture(t)
	factory.RecoverScheduledQuota = func(context.Context, []codex.AccountKey) bool {
		t.Error("admitted response must not trigger a scheduled reset retry")
		return false
	}
	frame := codexTerminatingWSFrame("turn-a", "")
	created := []byte(`{"type":"response.created","response":{"id":"response-a-current"}}`)
	upstream := &codexWSBrokerConnStub{reads: []codexWSBrokerRead{{messageType: websocket.TextMessage, payload: created}, {messageType: websocket.TextMessage, payload: codexWSBrokerHard429()}}}
	dialer := &codexWSBrokerDialerStub{connections: map[codex.AccountKey][]websocketRelayConn{"account-a": {upstream}}}
	downstream := codexWSQuotaReplanServe(t, ctx, factory, dialer, frame)
	if got := dialer.accounts; !reflect.DeepEqual(got, []codex.AccountKey{"account-a"}) {
		t.Fatalf("admitted request replayed: %v", got)
	}
	if got := downstream.writtenPayloads(); !reflect.DeepEqual(got, [][]byte{created, codexWSBrokerHard429()}) {
		t.Fatalf("admitted response writes = %q", got)
	}
}

func TestCodexTerminatingWSBrokerReplaysPreAdmissionOverload(t *testing.T) {
	for _, test := range []struct {
		name    string
		funded  bool
		cooling bool
	}{
		{name: "confirmed alternative", funded: true},
		{name: "unconfirmed alternative"},
		{name: "alternative still cooling", funded: true, cooling: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, _, factory, ctx := codexWSQuotaReplanFixture(t)
			factory.Capacity = NewCodexCapacityLedger(factory.Now, time.Hour)
			restoreTestCodexQuota(factory.Capacity, "account-a", factory.Now())
			if test.funded {
				restoreTestCodexQuota(factory.Capacity, "account-b", factory.Now())
			}
			if test.cooling {
				factory.Capacity.observeRouteOverload(RouteChoice{AccountKey: "account-b", EffectiveModel: "gpt-5.6-sol"}, time.Time{})
			}
			rejection := []byte(`{"type":"error","error":{"type":"service_unavailable_error","code":"server_is_overloaded","message":"Selected model is at capacity"}}`)
			created := []byte(`{"type":"response.created","response":{"id":"replacement"}}`)
			completed := []byte(`{"type":"response.completed","response":{"id":"replacement","end_turn":true}}`)
			original := &codexWSBrokerConnStub{reads: []codexWSBrokerRead{{messageType: websocket.TextMessage, payload: rejection}}}
			replacement := &codexWSBrokerConnStub{reads: []codexWSBrokerRead{
				{messageType: websocket.TextMessage, payload: created},
				{messageType: websocket.TextMessage, payload: completed},
			}}
			dialer := &codexWSBrokerDialerStub{connections: map[codex.AccountKey][]websocketRelayConn{
				"account-a": {original}, "account-b": {replacement},
			}}
			request := codexTerminatingWSFrame("turn-b", "")
			downstream := codexWSQuotaReplanServe(t, ctx, factory, dialer, request)
			if len(downstream.controlWrites) != 0 {
				t.Fatal("pre-admission overload closed the client socket")
			}
			writes := downstream.writtenPayloads()
			if !test.funded || test.cooling {
				if !reflect.DeepEqual(dialer.accounts, []codex.AccountKey{"account-a"}) || len(writes) != 1 || !bytes.Contains(writes[0], []byte("server_is_overloaded")) {
					t.Fatalf("terminal overload accounts = %v, downstream frames = %q", dialer.accounts, writes)
				}
				return
			}
			if !reflect.DeepEqual(dialer.accounts, []codex.AccountKey{"account-a", "account-b"}) ||
				!reflect.DeepEqual(writes, [][]byte{created, completed}) ||
				!reflect.DeepEqual(replacement.writtenPayloads(), [][]byte{request}) {
				t.Fatalf("transparent replay accounts = %v, downstream frames = %q, replacement writes = %q", dialer.accounts, writes, replacement.writtenPayloads())
			}
		})
	}
}

func TestCodexTerminatingWSBrokerResynchronisesAdmittedOverload(t *testing.T) {
	for _, test := range []struct {
		name    string
		anchor  string
		output  bool
		quota   bool
		pinned  bool
		busy    bool
		rotated bool
	}{
		{name: "first create", quota: true},
		{name: "tool continuation", anchor: "response-a-seed", quota: true},
		{name: "tool already emitted", anchor: "response-a-seed", output: true, quota: true},
		{name: "no confirmed alternative", anchor: "response-a-seed"},
		{name: "account pinned", quota: true, pinned: true},
		{name: "alternative overloaded", quota: true, busy: true},
		{name: "already rotated before admission", quota: true, rotated: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, _, factory, ctx := codexWSQuotaReplanFixtureWithAnchor(t, test.anchor)
			factory.Capacity = NewCodexCapacityLedger(factory.Now, time.Hour)
			restoreTestCodexQuota(factory.Capacity, "account-a", factory.Now())
			if test.quota {
				restoreTestCodexQuota(factory.Capacity, "account-b", factory.Now())
			}
			if test.pinned {
				factory.PinnedAccountKey = "account-a"
			}
			if test.busy {
				factory.Capacity.observeRouteOverload(RouteChoice{AccountKey: "account-b", EffectiveModel: "gpt-5.6-sol"}, factory.Now().Add(time.Minute))
			}
			created := []byte(`{"type":"response.created","response":{"id":"overloaded"}}`)
			reads := []codexWSBrokerRead{
				{messageType: websocket.TextMessage, payload: []byte(`{"type":"codex.rate_limits"}`)},
				{messageType: websocket.TextMessage, payload: []byte(`{"type":"response.metadata","headers":{"x-codex-turn-state":"state-a"}}`)},
				{messageType: websocket.TextMessage, payload: created},
				{messageType: websocket.TextMessage, payload: []byte(`{"type":"response.in_progress"}`)},
			}
			if test.output {
				reads = append(reads, codexWSBrokerRead{messageType: websocket.TextMessage, payload: []byte(`{"type":"response.output_item.added","item":{"type":"function_call","call_id":"call-new"}}`)})
			}
			reads = append(reads, codexWSBrokerRead{messageType: websocket.TextMessage, payload: []byte(`{"type":"error","error":{"type":"service_unavailable_error","code":"server_is_overloaded","message":"Selected model is at capacity"}}`)})
			upstream := &codexWSBrokerConnStub{reads: reads}
			dialer := &codexWSBrokerDialerStub{connections: map[codex.AccountKey][]websocketRelayConn{"account-a": {upstream}}}
			if test.rotated {
				dialer.connections["account-a"] = []websocketRelayConn{&codexWSBrokerConnStub{reads: []codexWSBrokerRead{{messageType: websocket.TextMessage, payload: codexWSBrokerHard429()}}}}
				dialer.connections["account-b"] = []websocketRelayConn{upstream}
			}
			turn := "turn-a"
			frame := codexTerminatingWSFrame(turn, "")
			closeFrames := make(chan codexWSBrokerWrite, 16)
			var downstream *codexWSBrokerConnStub
			if test.anchor == "" {
				turn = "turn-b"
				frame = codexTerminatingWSFrame(turn, "")
				downstream = codexWSQuotaReplanServeFrames(t, ctx, factory, dialer, closeFrames, frame)
			} else {
				frame = codexTerminatingWSFrame("turn-a", `,"previous_response_id":"`+test.anchor+`"`)
				candidate := factory.Inventory.(*codexHTTPRequestPlanTestInventory).inventory.Accounts[0].Candidates[0]
				active := codexWSActiveUpstream{conn: upstream, account: "account-a", generation: 1,
					attempt: CandidateAttempt{Candidate: candidate.Ref, Source: candidate.Source}}
				defer closeCodexWSActiveUpstream(&active)
				pending, err := newCodexWSPendingFrame(websocket.TextMessage, frame)
				if err != nil {
					t.Fatal(err)
				}
				defer pending.Release()
				broker, err := newCodexTerminatingWSBroker(codexTerminatingWSBrokerConfig{
					Plans: factory, Capacity: factory.Capacity, Upstream: dialer, UpstreamURL: "wss://example.invalid/responses", DownstreamGeneration: 1,
				})
				if err != nil {
					t.Fatal(err)
				}
				downstream = &codexWSBrokerConnStub{controlWrites: closeFrames}
				if err := broker.serveFrame(ctx, downstream, pending, &active); err != nil {
					t.Fatal(err)
				}
			}
			writes := downstream.writtenPayloads()
			if test.rotated && !reflect.DeepEqual(dialer.accounts, []codex.AccountKey{"account-a", "account-b"}) {
				t.Fatalf("admission attempts = %v, want quota-rejected A then overloaded B", dialer.accounts)
			}
			if test.output || !test.quota || test.pinned || test.busy || test.rotated {
				if len(downstream.controlWrites) != 0 || len(writes) == 0 || !bytes.Contains(writes[len(writes)-1], []byte(`"response.failed"`)) {
					t.Fatalf("want terminal overload, got %q and %d close frames", writes, len(downstream.controlWrites))
				}
				return
			}
			if len(downstream.controlWrites) != 1 || len(writes) != 4 {
				t.Fatalf("want resynchronisation close and only bootstrap events, got %q and %d close frames", writes, len(downstream.controlWrites))
			}
			closeFrame := <-closeFrames
			if closeFrame.messageType != websocket.CloseMessage || !bytes.Equal(closeFrame.payload, websocket.FormatCloseMessage(websocket.CloseServiceRestart, "account unavailable")) {
				t.Fatalf("unexpected resynchronisation close: %#v", closeFrame)
			}
			completed := []byte(`{"type":"response.completed","response":{"id":"recovered-final","end_turn":true}}`)
			recovered := &codexWSBrokerConnStub{readGateAfter: 3, readGateReleaseAtWrite: 2, readGate: make(chan struct{}), reads: []codexWSBrokerRead{
				{messageType: websocket.TextMessage, payload: []byte(`{"type":"response.metadata","headers":{"x-codex-turn-state":"state-b"}}`)},
				{messageType: websocket.TextMessage, payload: []byte(`{"type":"response.created","response":{"id":"recovered-tool"}}`)},
				{messageType: websocket.TextMessage, payload: []byte(`{"type":"response.completed","response":{"id":"recovered-tool","end_turn":false}}`)},
				{messageType: websocket.TextMessage, payload: []byte(`{"type":"response.created","response":{"id":"recovered-final"}}`)},
				{messageType: websocket.TextMessage, payload: completed},
			}}
			dialer.connections["account-b"] = []websocketRelayConn{recovered}
			full := bytes.Replace(codexTerminatingWSFrame(turn, ""), []byte(`"input":[]`), []byte(`"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"test prompt"}]},{"type":"custom_tool_call","call_id":"call-done","name":"functions.exec","input":"test script"},{"type":"custom_tool_call_output","call_id":"call-done","output":"already completed"}]`), 1)
			full = bytes.Replace(full, []byte(`"client_metadata":{`), []byte(`"client_metadata":{"x-codex-turn-state":"state-a",`), 1)
			delta := codexTerminatingWSFrame(turn, `,"previous_response_id":"recovered-tool"`)
			delta = bytes.Replace(delta, []byte(`"client_metadata":{`), []byte(`"client_metadata":{"X-Codex-Turn-State":"state-a",`), 1)
			reconnected := codexWSQuotaReplanServeFrames(t, ctx, factory, dialer, make(chan codexWSBrokerWrite, 16), full, delta)
			if got := reconnected.writtenPayloads(); len(got) != 5 || !bytes.Equal(got[4], completed) {
				t.Fatalf("reconnected response = %q", got)
			}
			if got := recovered.writtenPayloads(); len(got) != 2 || bytes.Contains(got[0], []byte("state-a")) || !bytes.Contains(got[0], []byte(`"output":"already completed"`)) ||
				bytes.Contains(got[1], []byte("state-a")) || !bytes.Contains(got[1], []byte(`"previous_response_id":"recovered-tool"`)) {
				t.Fatalf("replacement did not receive full history without displaced state: %q", got)
			}
		})
	}
}

func codexWSQuotaReplanFixture(t *testing.T, previouslyExhausted ...codex.AccountKey) (*CodexContinuityCoordinator, CodexLeaseRequestPlan, *CodexHTTPRequestPlanFactory, context.Context) {
	t.Helper()
	return codexWSQuotaReplanFixtureWithAnchor(t, "", previouslyExhausted...)
}

func codexWSQuotaReplanFixtureWithAnchor(t *testing.T, responseAnchor string, previouslyExhausted ...codex.AccountKey) (*CodexContinuityCoordinator, CodexLeaseRequestPlan, *CodexHTTPRequestPlanFactory, context.Context) {
	t.Helper()
	coordinator, _, now := openCodexLeaseRuntimeTestCoordinator(t)
	runtimeLease := newCodexLeaseRuntimeTest(t, coordinator)
	seed := codexLeaseRuntimeTestPlan("turn-a", []CodexLeaseAttemptSlotPlan{{AccountKey: "account-a", CandidateID: "candidate-a", Kind: CodexAttemptSlotDirect}})
	seed.Key.Lane.Session = "session-a"
	seed.Key.Lane.Thread = "thread-a"
	seed.RequestedModel = "gpt-5.6-sol"
	seed.EffectiveModel = "gpt-5.6-sol"
	for _, account := range previouslyExhausted {
		exhausted := codexLeaseRuntimeTestPlan("previous-"+string(account), []CodexLeaseAttemptSlotPlan{
			{AccountKey: account, CandidateID: "candidate-b", Kind: CodexAttemptSlotDirect},
		})
		exhausted.Key.Lane = seed.Key.Lane
		exhausted.RequestedModel = seed.RequestedModel
		exhausted.EffectiveModel = seed.EffectiveModel
		handle, err := runtimeLease.BeginRequest(exhausted)
		if err != nil {
			t.Fatal(err)
		}
		handle, err = handle.MarkDispatched()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := handle.RecordQuotaExhausted(0); err != nil {
			t.Fatal(err)
		}
	}
	handle, err := runtimeLease.BeginRequest(seed)
	if err != nil {
		t.Fatal(err)
	}
	handle, err = handle.MarkDispatched()
	if err != nil {
		t.Fatal(err)
	}
	handle, err = handle.AdmitWebSocketContext(context.Background(), CodexWebSocketAdmissionEvidence{DownstreamGeneration: 1, UpstreamGeneration: 1, HasTurnState: true, TurnState: "state-a"})
	if err != nil {
		t.Fatal(err)
	}
	handle, err = handle.ProviderCompleted(CodexHTTPCompletionEvidence{
		CodexHTTPResponseEvidence: CodexHTTPResponseEvidence{ResponseAnchor: responseAnchor, HasResponseAnchor: responseAnchor != ""},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := handle.Drain(); err != nil {
		t.Fatal(err)
	}
	inventory := codex.Inventory{Accounts: []codex.LogicalAccount{
		frozenDispatchTestLogicalAccount("account-a", frozenDispatchCandidate("account-a", "candidate-a", "revision-a", codex.SourceSystem, false, now.Add(time.Hour))),
		frozenDispatchTestLogicalAccount("account-b", frozenDispatchCandidate("account-b", "candidate-b", "revision-b", codex.SourceExternal, false, now.Add(time.Hour))),
	}}
	factory := &CodexHTTPRequestPlanFactory{Inventory: &codexHTTPRequestPlanTestInventory{inventory: inventory}, Routes: coordinator, Runtime: runtimeLease, DefaultAccountKey: "account-a", Authority: seed.Authority, Now: func() time.Time { return *now }, TransportKind: "websocket"}
	ctx := withRuntimeCallerAuthority(context.Background(), RuntimeCallerAuthorityV1{Domain: NormalCallerCodex})
	ctx = withRuntimeCallerIdentity(ctx, "account-a\x00candidate-a\x00revision-a")
	return coordinator, seed, factory, ctx
}

func codexWSQuotaReplanServe(t *testing.T, ctx context.Context, factory *CodexHTTPRequestPlanFactory, dialer *codexWSBrokerDialerStub, frame []byte) *codexWSBrokerConnStub {
	t.Helper()
	return codexWSQuotaReplanServeFrames(t, ctx, factory, dialer, make(chan codexWSBrokerWrite, 16), frame)
}

func codexWSQuotaReplanServeFrames(t *testing.T, ctx context.Context, factory *CodexHTTPRequestPlanFactory, dialer codexWSUpstreamDialer, closes chan codexWSBrokerWrite, frames ...[]byte) *codexWSBrokerConnStub {
	t.Helper()
	reads := make([]codexWSBrokerRead, 0, len(frames)+1)
	for _, frame := range frames {
		reads = append(reads, codexWSBrokerRead{messageType: websocket.TextMessage, payload: frame})
	}
	reads = append(reads, codexWSBrokerRead{err: io.EOF})
	downstream := &codexWSBrokerConnStub{reads: reads, controlWrites: closes}
	broker, err := newCodexTerminatingWSBroker(codexTerminatingWSBrokerConfig{Plans: factory, Capacity: factory.Capacity, Upstream: dialer, UpstreamURL: "wss://example.invalid/responses", DownstreamGeneration: 41})
	if err != nil {
		t.Fatal(err)
	}
	if err := broker.Serve(ctx, downstream); err != nil {
		t.Fatal(err)
	}
	return downstream
}

func TestCodexTerminatingWSBrokerResynchronisesLocalLimit(t *testing.T) {
	for _, tc := range []struct {
		name, turn, phase string
	}{
		{"continuation", "turn-a", ""},
		{"next turn", "turn-b", ""},
		{"mid-turn compaction", "turn-a", "mid_turn"},
		{"pre-turn compaction", "turn-b", "pre_turn"},
		{"manual compaction", "turn-b", "standalone_turn"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, factory, ctx := codexWSQuotaReplanFixtureWithAnchor(t, "response-a-seed")
			frame := func(extra string) []byte {
				body := codexTerminatingWSFrame(tc.turn, extra)
				if tc.phase != "" {
					body = bytes.Replace(body, []byte(`"request_kind":"turn"`), []byte(`"request_kind":"compaction","compaction":"`+tc.phase+`"`), 1)
				}
				return body
			}
			delta := frame(`,"previous_response_id":"response-a-seed"`)
			full := bytes.Replace(frame(""), []byte(`"input":[]`), []byte(`"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"prior question"}]}]`), 1)
			created := []byte(`{"type":"response.created","response":{"id":"replacement"}}`)
			completed := []byte(`{"type":"response.completed","response":{"id":"replacement","end_turn":true}}`)
			replacement := &codexWSBrokerConnStub{reads: []codexWSBrokerRead{
				{messageType: websocket.TextMessage, payload: created},
				{messageType: websocket.TextMessage, payload: completed},
			}}
			dialer := &codexWSExtraCreditsDialerStub{
				codexWSBrokerDialerStub: &codexWSBrokerDialerStub{connections: map[codex.AccountKey][]websocketRelayConn{"account-b": {replacement}}},
				guard: &CodexExtraCreditsGuard{Policy: extraCreditPolicyFunc(func(key codex.AccountKey) (bool, error) {
					return key == "account-b", nil
				})},
			}
			closes := make(chan codexWSBrokerWrite, 2)
			first := codexWSQuotaReplanServeFrames(t, ctx, factory, dialer, closes, delta)
			if got := first.writtenPayloads(); len(got) != 0 || len(dialer.accounts) != 0 || len(closes) != 1 {
				t.Fatalf("blocked delta: downstream=%q dials=%v closes=%d", got, dialer.accounts, len(closes))
			}
			if closeFrame := <-closes; closeFrame.messageType != websocket.CloseMessage || !bytes.Equal(closeFrame.payload, websocket.FormatCloseMessage(websocket.CloseServiceRestart, "account unavailable")) {
				t.Fatalf("unexpected resynchronisation close: %#v", closeFrame)
			}
			retry := bytes.Replace(full, []byte(`"client_metadata":{`), []byte(`"client_metadata":{"x-codex-turn-state":"state-a",`), 1)
			second := codexWSQuotaReplanServeFrames(t, ctx, factory, dialer, closes, retry)
			if got := second.writtenPayloads(); !reflect.DeepEqual(got, [][]byte{created, completed}) || len(closes) != 0 {
				t.Fatalf("full retry: downstream=%q closes=%d", got, len(closes))
			}
			if got := replacement.writtenPayloads(); !reflect.DeepEqual(got, [][]byte{full}) || !reflect.DeepEqual(dialer.accounts, []codex.AccountKey{"account-b"}) {
				t.Fatalf("replacement writes=%q dials=%v", got, dialer.accounts)
			}
		})
	}
}

func TestCodexTerminatingWSBrokerLocalLimitHonoursAccountPin(t *testing.T) {
	_, _, factory, ctx := codexWSQuotaReplanFixtureWithAnchor(t, "response-a-seed")
	factory.PinnedAccountKey = "account-a"
	dialer := &codexWSReserveDialerStub{codexWSBrokerDialerStub: &codexWSBrokerDialerStub{}, blocked: "account-a"}
	closes := make(chan codexWSBrokerWrite, 2)
	delta := codexTerminatingWSFrame("turn-a", `,"previous_response_id":"response-a-seed"`)
	downstream := codexWSQuotaReplanServeFrames(t, ctx, factory, dialer, closes, delta)
	if got := downstream.writtenPayloads(); len(got) != 1 || !bytes.Contains(got[0], []byte("usage_limit_reached")) || len(closes) != 0 || len(dialer.accounts) != 0 {
		t.Fatalf("pinned limit: downstream=%q closes=%d dials=%v", got, len(closes), dialer.accounts)
	}
}

func TestCodexTerminatingWSBrokerLocalLimitAfterPrewarm(t *testing.T) {
	for _, kind := range []string{"turn", "compaction"} {
		t.Run(kind, func(t *testing.T) {
			factory, coordinator, ctx := codexPrewarmCompactionFactory(t)
			factory.SessionPolicy, factory.CyberEligibility = nil, nil
			factory.TransportKind = "websocket"
			metadata := CodexTurnMetadata{SessionID: "session-a", ThreadID: "thread-a", RequestKind: CodexRequestPrewarm}
			reservation, err := coordinator.prewarms.Create(metadata, "prewarm-correlation")
			if err != nil {
				t.Fatal(err)
			}
			reservation, err = coordinator.prewarms.BindSockets(reservation.Lane, "ordinary", 41, 43)
			if err != nil {
				t.Fatal(err)
			}
			reservation, err = coordinator.prewarms.Ready(reservation.Lane, "prewarm-response", "prewarm-state")
			if err != nil {
				t.Fatal(err)
			}
			phase := ""
			if kind == "compaction" {
				phase = "pre_turn"
			}
			pending, err := newCodexWSPendingFrameOwned(websocket.TextMessage, codexPrewarmCompactionBody(kind, phase, "prewarm-response", false))
			if err != nil {
				t.Fatal(err)
			}
			defer pending.Release()
			controls := make(chan codexWSBrokerWrite, 2)
			downstream := &codexWSBrokerConnStub{controlWrites: controls}
			upstream := &codexWSBrokerConnStub{}
			active := &codexWSActiveUpstream{conn: upstream, account: "ordinary", generation: 43, prewarm: reservation}
			defer closeCodexWSActiveUpstream(active)
			dialer := &codexWSReserveDialerStub{codexWSBrokerDialerStub: &codexWSBrokerDialerStub{}, blocked: "ordinary"}
			broker := &codexTerminatingWSBroker{config: codexTerminatingWSBrokerConfig{Plans: factory, Upstream: dialer, DownstreamGeneration: 41}}
			if err := broker.serveFrame(ctx, downstream, pending, active); err != nil {
				t.Fatal(err)
			}
			if len(controls) != 1 || len(upstream.writtenPayloads()) != 0 || !upstream.isClosed() {
				t.Fatal("blocked prewarm was not resynchronised")
			}
			full := codexPrewarmCompactionBody(kind, phase, "", false)
			prepared, err := factory.Build(ctx, CodexHTTPRequestPlanInput{Encoded: full})
			if err != nil {
				t.Fatal(err)
			}
			defer prepared.Frozen.Release()
			if prepared.leaseHandle.AccountKey() != "cyber" {
				t.Fatal("did not release blocked prewarm")
			}
		})
	}
}

func TestCodexTerminatingWSBrokerLocalLimitDuringPrewarm(t *testing.T) {
	for _, reuse := range []bool{false, true} {
		coordinator, _, _ := openCodexLeaseRuntimeTestCoordinator(t)
		planner := &codexWSBrokerPlannerStub{runtime: newCodexLeaseRuntimeTest(t, coordinator), slots: []CodexLeaseAttemptSlotPlan{
			{AccountKey: "account-a", CandidateID: "candidate-a", Kind: CodexAttemptSlotDirect},
			{AccountKey: "account-b", CandidateID: "candidate-b", Kind: CodexAttemptSlotDirect},
		}}
		active := &codexWSActiveUpstream{}
		a := &codexWSBrokerConnStub{}
		if reuse {
			active.conn = a
			active.account = "account-a"
			active.generation = 1
		}
		b := &codexWSBrokerConnStub{reads: []codexWSBrokerRead{
			{messageType: websocket.TextMessage, payload: []byte(`{"type":"response.created","response":{"id":"prewarm-b"}}`)},
			{messageType: websocket.TextMessage, payload: []byte(`{"type":"response.completed","response":{"id":"prewarm-b"}}`)},
		}}
		dialer := &codexWSExtraCreditsDialerStub{codexWSBrokerDialerStub: &codexWSBrokerDialerStub{connections: map[codex.AccountKey][]websocketRelayConn{"account-b": {b}}}, guard: &CodexExtraCreditsGuard{Policy: extraCreditPolicyFunc(func(k codex.AccountKey) (bool, error) { return k == "account-b", nil })}}
		broker, err := newCodexTerminatingWSBroker(codexTerminatingWSBrokerConfig{Plans: planner, Upstream: dialer, UpstreamURL: "wss://example.invalid/responses", DownstreamGeneration: 41})
		if err != nil {
			t.Fatal(err)
		}
		prewarm := codexPrewarmCompactionBody("prewarm", "", "", false)
		pending, err := newCodexWSPendingFrame(websocket.TextMessage, prewarm)
		if err != nil {
			t.Fatal(err)
		}
		defer pending.Release()
		defer closeCodexWSActiveUpstream(active)
		defer broker.cancelActivePrewarm(active)
		downstream := &codexWSBrokerConnStub{}
		err = broker.serveFrame(context.Background(), downstream, pending, active)
		if err != nil || active.account != "account-b" || len(a.writtenPayloads()) != 0 || !reflect.DeepEqual(b.writtenPayloads(), [][]byte{prewarm}) || len(downstream.writtenPayloads()) != 2 {
			t.Errorf("reused=%t err=%v account=%s dials=%v", reuse, err, active.account, dialer.accounts)
		}
	}
}

func TestCodexTerminatingWSBrokerQuotaRechecksTemporarilyUnavailableAccount(t *testing.T) {
	for _, phase := range []string{"turn", "mid_turn"} {
		t.Run(phase, func(t *testing.T) {
			_, _, factory, ctx := codexWSQuotaReplanFixtureWithAnchor(t, "response-a-seed")
			frame := func(extra string) []byte {
				body := codexTerminatingWSFrame("turn-a", extra)
				if phase != "turn" {
					body = bytes.Replace(body, []byte(`"request_kind":"turn"`), []byte(`"request_kind":"compaction","compaction":"mid_turn"`), 1)
				}
				return body
			}
			delta := frame(`,"previous_response_id":"response-a-seed"`)
			full := frame("")
			created := []byte(`{"type":"response.created","response":{"id":"recovered"}}`)
			completed := []byte(`{"type":"response.completed","response":{"id":"recovered","end_turn":true}}`)
			recovered := &codexWSBrokerConnStub{reads: []codexWSBrokerRead{
				{messageType: websocket.TextMessage, payload: created},
				{messageType: websocket.TextMessage, payload: completed},
			}}
			rejected := &codexWSBrokerConnStub{reads: []codexWSBrokerRead{{messageType: websocket.TextMessage, payload: codexWSBrokerHard429()}}}
			blocked := true
			dialer := &codexWSExtraCreditsDialerStub{
				codexWSBrokerDialerStub: &codexWSBrokerDialerStub{connections: map[codex.AccountKey][]websocketRelayConn{"account-a": {recovered}, "account-b": {rejected}}},
				guard: &CodexExtraCreditsGuard{Policy: extraCreditPolicyFunc(func(key codex.AccountKey) (bool, error) {
					return key == "account-b" || !blocked, nil
				})},
			}
			closes := make(chan codexWSBrokerWrite, 2)
			first := codexWSQuotaReplanServeFrames(t, ctx, factory, dialer, closes, delta)
			if got := first.writtenPayloads(); len(got) != 0 || len(dialer.accounts) != 0 || len(closes) != 1 {
				t.Fatalf("blocked delta: downstream=%q dials=%v closes=%d", got, dialer.accounts, len(closes))
			}
			<-closes
			blocked = false
			second := codexWSQuotaReplanServeFrames(t, ctx, factory, dialer, closes, full)
			if got := second.writtenPayloads(); !reflect.DeepEqual(got, [][]byte{created, completed}) || len(closes) != 0 || !reflect.DeepEqual(dialer.accounts, []codex.AccountKey{"account-b", "account-a"}) {
				t.Fatalf("full retry: downstream=%q closes=%d dials=%v", got, len(closes), dialer.accounts)
			}
			if got := recovered.writtenPayloads(); !reflect.DeepEqual(got, [][]byte{full}) {
				t.Fatalf("recovered account got %q, want original portable frame", got)
			}
		})
	}
}
