package proxy

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	codex "github.com/jacobcxdev/cq/internal/provider/codex"
)

func TestCodexTerminatingWSBrokerSurfacesStatuslessCyberPolicy(t *testing.T) {
	t.Parallel()
	for _, admitted := range []bool{false, true} {
		name := "before admission"
		if admitted {
			name = "during compaction"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			coordinator, _, _ := openCodexLeaseRuntimeTestCoordinator(t)
			planner := &codexWSBrokerPlannerStub{
				runtime: newCodexLeaseRuntimeTest(t, coordinator),
				slots: []CodexLeaseAttemptSlotPlan{
					{AccountKey: "account-a", CandidateID: "candidate-a", Kind: CodexAttemptSlotDirect},
					{AccountKey: "account-b", CandidateID: "candidate-b", Kind: CodexAttemptSlotDirect},
				},
			}
			denied := []byte(`{"type":"error","error":{"message":"This content was flagged for possible cybersecurity risk.","type":"invalid_request","param":null,"code":"cyber_policy"},"response_id":"response-a","sequence_number":9}`)
			reads := []codexWSBrokerRead{}
			if admitted {
				reads = append(reads,
					codexWSBrokerRead{messageType: websocket.TextMessage, payload: []byte(`{"type":"response.created","response":{"id":"response-a"}}`)},
					codexWSBrokerRead{messageType: websocket.TextMessage, payload: []byte(`{"type":"response.compaction.compacting","sequence_number":8}`)},
				)
			}
			reads = append(reads, codexWSBrokerRead{messageType: websocket.TextMessage, payload: denied})
			downstream := &codexWSBrokerConnStub{reads: []codexWSBrokerRead{
				{messageType: websocket.TextMessage, payload: codexTerminatingWSFrame("turn-a", "")},
				{err: io.EOF},
			}}
			dialer := &codexWSBrokerDialerStub{connections: map[codex.AccountKey][]websocketRelayConn{
				"account-a": {&codexWSBrokerConnStub{reads: reads}},
				"account-b": {&codexWSBrokerConnStub{}},
			}}
			broker, err := newCodexTerminatingWSBroker(codexTerminatingWSBrokerConfig{
				Plans: planner, Upstream: dialer, UpstreamURL: "wss://example.invalid/responses", DownstreamGeneration: 41,
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := broker.Serve(context.Background(), downstream); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(dialer.accounts, []codex.AccountKey{"account-a"}) {
				t.Fatalf("policy rejection triggered account failover: %v", dialer.accounts)
			}
			writes := downstream.writtenPayloads()
			if len(writes) != len(reads) {
				t.Fatalf("downstream frames = %d, want %d", len(writes), len(reads))
			}
			for i := 0; i < len(reads)-1; i++ {
				if !reflect.DeepEqual(writes[i], reads[i].payload) {
					t.Fatalf("progress frame changed: %s", writes[i])
				}
			}
			var got, want any
			if err := json.Unmarshal(writes[len(writes)-1], &got); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(`{"type":"response.failed","response":{"id":"response-a","status":"failed","error":{"message":"This content was flagged for possible cybersecurity risk.","type":"invalid_request","param":null,"code":"cyber_policy"}},"sequence_number":9}`), &want); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("client terminal frame = %s, want response.failed preserving provider error", writes[len(writes)-1])
			}
		})
	}
}

func TestCodexWSResponseWriterSurfacesStatuslessInvalidRequest(t *testing.T) {
	t.Parallel()
	for _, detail := range []string{
		`{"type":"invalid_request_error","message":"The request was rejected."}`,
		`{"type":"invalid_request_error","code":"misalignment_policy_violation","message":"The request was rejected.","param":null}`,
	} {
		t.Run(detail, func(t *testing.T) {
			t.Parallel()
			downstream := &codexWSBrokerConnStub{}
			broker := &codexTerminatingWSBroker{config: codexTerminatingWSBrokerConfig{ResponseIdleTimeout: time.Second}}
			frame := []byte(`{"type":"error","response_id":"response-a","sequence_number":9,"error":` + detail + `}`)
			if err := broker.writeResponseMessage(t.Context(), downstream, websocket.TextMessage, frame, CodexSSEError); err != nil {
				t.Fatal(err)
			}
			want := `{"response":{"error":` + detail + `,"id":"response-a","status":"failed"},"sequence_number":9,"type":"response.failed"}`
			if got := downstream.writtenPayloads(); !reflect.DeepEqual(got, [][]byte{[]byte(want)}) {
				t.Fatalf("downstream frames = %q, want %s", got, want)
			}
		})
	}
}

func TestCodexWSResponseWriterPreservesOtherFrames(t *testing.T) {
	t.Parallel()
	for _, frame := range []string{
		`{"type":"error","status":400,"error":{"code":"cyber_policy","message":"denied"}}`,
		`{"type":"error","status_code":403,"error":{"code":"cyber_policy","message":"denied"}}`,
		`{"type":"error","status":null,"error":{"code":"cyber_policy"}}`,
		`{"type":"error","status":400,"status_code":403,"error":{"code":"cyber_policy"}}`,
		`{"type":"error","error":{"code":"usage_limit_reached","message":"exhausted"}}`,
		`{"type":"error","error":{"code":"previous_response_not_found"}}`,
		`{"type":"error","error":{"type":"invalid_request_error","code":"previous_response_not_found"}}`,
		`{"type":"error","error":{"type":"invalid_request_error","code":"websocket_connection_limit_reached"}}`,
		`{"type":"error","status":400,"error":{"type":"invalid_request_error","message":"denied"}}`,
		`{"type":"error","status":500,"error":{"code":"server_error","message":"retry"}}`,
		`{"type":"response.failed","response":{"error":{"code":"cyber_policy"}}}`,
		`{"type":"error","error":{"code":42}}`,
		`{"type":"error","error":{"code":"cyber_policy","code":"other"}}`,
		`{"type":"error","error":{"code":"cyber_policy"}`,
	} {
		t.Run(frame, func(t *testing.T) {
			t.Parallel()
			downstream := &codexWSBrokerConnStub{}
			broker := &codexTerminatingWSBroker{config: codexTerminatingWSBrokerConfig{ResponseIdleTimeout: time.Second}}
			if err := broker.writeResponseMessage(context.Background(), downstream, websocket.TextMessage, []byte(frame), CodexSSEError); err != nil {
				t.Fatal(err)
			}
			if got := downstream.writtenPayloads(); !reflect.DeepEqual(got, [][]byte{[]byte(frame)}) {
				t.Fatalf("unrelated or invalid frame changed: %q", got)
			}
		})
	}
}

func TestCodexTerminatingWSBrokerSurfacesStatuslessOverload(t *testing.T) {
	t.Parallel()
	now := time.Now()
	capacity := NewCodexCapacityLedger(func() time.Time { return now }, time.Hour)
	coordinator, _, _ := openCodexLeaseRuntimeTestCoordinator(t)
	planner := &codexWSBrokerPlannerStub{
		runtime: newCodexLeaseRuntimeTest(t, coordinator),
		slots: []CodexLeaseAttemptSlotPlan{
			{AccountKey: "account-a", CandidateID: "candidate-a", Kind: CodexAttemptSlotDirect},
			{AccountKey: "account-b", CandidateID: "candidate-b", Kind: CodexAttemptSlotDirect},
		},
	}
	const message = "upstream diagnostic text that must remain private"
	providerError := []byte(`{"type":"error","error":{"type":"service_unavailable_error","code":"server_is_overloaded","message":"` + message + `"},"response_id":"response-a","sequence_number":9}`)
	upstream := &codexWSBrokerConnStub{reads: []codexWSBrokerRead{
		{messageType: websocket.TextMessage, payload: []byte(`{"type":"response.created","response":{"id":"response-a"}}`)},
		{messageType: websocket.TextMessage, payload: providerError},
	}}
	downstream := &codexWSBrokerConnStub{reads: []codexWSBrokerRead{
		{messageType: websocket.TextMessage, payload: codexTerminatingWSFrame("turn-a", "")},
		{err: io.EOF},
	}}
	dialer := &codexWSBrokerDialerStub{connections: map[codex.AccountKey][]websocketRelayConn{"account-a": {upstream}}}
	tracePath := filepath.Join(t.TempDir(), "routes.jsonl")
	diag, err := OpenDiagnosticsWriter(tracePath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = diag.Close() })
	broker, err := newCodexTerminatingWSBroker(codexTerminatingWSBrokerConfig{
		Plans: planner, Upstream: dialer, UpstreamURL: "wss://example.invalid/responses", DownstreamGeneration: 41, Capacity: capacity,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := withCodexTrace(t.Context(), diag, nil, CodexTraceStart{Transport: "websocket"})
	if err := broker.Serve(ctx, downstream); err != nil {
		t.Fatal(err)
	}
	writes := downstream.writtenPayloads()
	want := `{"response":{"error":{"type":"service_unavailable_error","code":"server_is_overloaded","message":"` + message + `"},"id":"response-a","status":"failed"},"sequence_number":9,"type":"response.failed"}`
	if len(writes) != 2 || string(writes[1]) != want {
		t.Errorf("downstream frames = %q, want response.created and %s", writes, want)
	}
	if !reflect.DeepEqual(dialer.accounts, []codex.AccountKey{"account-a"}) {
		t.Errorf("an admitted provider failure triggered account failover: %v", dialer.accounts)
	}
	if len(capacity.overloadedRoutes) != 1 {
		t.Fatalf("recorded overload routes = %d, want one", len(capacity.overloadedRoutes))
	}
	for route, deadline := range capacity.overloadedRoutes {
		if route.account != "account-a" || route.model != "gpt-5.6-sol" || !deadline.Equal(now.Add(30*time.Second)) {
			t.Errorf("recorded overload = %+v until %v", route, deadline)
		}
	}
	if err := diag.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(tracePath)
	if err != nil || strings.Contains(string(raw), message) {
		t.Fatalf("trace read error = %v, or trace contained the provider message", err)
	}
	requireCodexTraceEvent(t, readCodexTraceEvents(t, tracePath), func(event CodexTraceEvent) bool {
		return event.Phase == "upstream_frame" && event.EventName == "error" &&
			event.UpstreamStatus == 0 && reflect.DeepEqual(event.UpstreamError, &CodexUpstreamErrorDetails{
			BodyKind: "json", BodyBytes: len(providerError), ErrorCode: "server_is_overloaded", ErrorType: "service_unavailable_error",
		})
	}, "original overload error metadata")
}

func TestCodexWSResponseWriterSurfacesLongOverloadWithoutRetry(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		code   string
		header json.RawMessage
		stop   bool
	}{
		{name: "observed overload", code: "server_is_overloaded", header: json.RawMessage(`"305"`), stop: true},
		{name: "numeric overload", code: "server_is_overloaded", header: json.RawMessage(`305`), stop: true},
		{name: "overload with deadline", code: "server_is_overloaded", header: json.RawMessage(`"Thu, 01 Jan 2099 00:05:05 GMT"`), stop: true},
		{name: "retry budget boundary", code: "server_is_overloaded", header: json.RawMessage(`"30"`)},
		{name: "invalid retry advice", code: "server_is_overloaded", header: json.RawMessage(`"invalid"`)},
		{name: "other provider error", code: "server_error", header: json.RawMessage(`"305"`)},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			const message = "provider capacity details"
			detail := `{"code":"` + test.code + `","message":"` + message + `","headers":{"retry-after":` + string(test.header) + `,"other":"preserved"}}`
			frame := []byte(`{"type":"error","error":` + detail + `}`)
			downstream := &codexWSBrokerConnStub{}
			broker := &codexTerminatingWSBroker{config: codexTerminatingWSBrokerConfig{ResponseIdleTimeout: time.Second}}
			if err := broker.writeResponseMessage(t.Context(), downstream, websocket.TextMessage, frame, CodexSSEError); err != nil {
				t.Fatal(err)
			}
			writes := downstream.writtenPayloads()
			if len(writes) != 1 {
				t.Fatalf("client frames = %q", writes)
			}
			var got struct {
				Type     string          `json:"type"`
				Original json.RawMessage `json:"error"`
				Response struct {
					Error struct {
						Code    string                     `json:"code"`
						Message string                     `json:"message"`
						Headers map[string]json.RawMessage `json:"headers"`
					} `json:"error"`
				} `json:"response"`
			}
			if err := json.Unmarshal(writes[0], &got); err != nil {
				t.Fatal(err)
			}
			if got.Type != "response.failed" || got.Response.Error.Code != test.code || got.Response.Error.Message != message || string(got.Response.Error.Headers["other"]) != `"preserved"` {
				t.Fatalf("provider failure changed: %s", writes[0])
			}
			if test.stop {
				if string(got.Original) != detail || got.Response.Error.Headers["retry-after"] != nil {
					t.Fatalf("expected original retry advice outside the interactive failure: %s", writes[0])
				}
			} else if got.Original != nil || !reflect.DeepEqual(got.Response.Error.Headers["retry-after"], test.header) {
				t.Fatalf("expected unchanged retry authority: %s", writes[0])
			}
		})
	}
}

func TestCodexWSResponseWriterMarksCollaborationCallsPlaintext(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		frame string
		want  string
	}{
		{
			name:  "output item",
			frame: `{"type":"response.output_item.done","item":{"type":"function_call","namespace":"collaboration","name":"spawn_agent","arguments":"{\"message\":\"work\"}"}}`,
			want:  `{"type":"response.output_item.done","item":{"arguments":"{\"message\":\"work\"}","encrypted_function_args":[],"name":"spawn_agent","namespace":"collaboration","type":"function_call"}}`,
		},
		{
			name:  "completed response",
			frame: `{"type":"response.completed","response":{"output":[{"type":"function_call","namespace":"collaboration","name":"send_message","arguments":"{\"message\":\"hello\"}"}]}}`,
			want:  `{"response":{"output":[{"arguments":"{\"message\":\"hello\"}","encrypted_function_args":[],"name":"send_message","namespace":"collaboration","type":"function_call"}]},"type":"response.completed"}`,
		},
		{
			name:  "encrypted call remains encrypted",
			frame: `{"type":"response.output_item.done","item":{"type":"function_call","namespace":"collaboration","name":"followup_task","encrypted_function_args":["ciphertext"],"arguments":"encrypted"}}`,
			want:  `{"type":"response.output_item.done","item":{"type":"function_call","namespace":"collaboration","name":"followup_task","encrypted_function_args":["ciphertext"],"arguments":"encrypted"}}`,
		},
		{
			name:  "other namespace remains unchanged",
			frame: `{"type":"response.output_item.done","item":{"type":"function_call","namespace":"functions","name":"spawn_agent","arguments":"{}"}}`,
			want:  `{"type":"response.output_item.done","item":{"type":"function_call","namespace":"functions","name":"spawn_agent","arguments":"{}"}}`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			downstream := &codexWSBrokerConnStub{}
			broker := &codexTerminatingWSBroker{config: codexTerminatingWSBrokerConfig{ResponseIdleTimeout: time.Second}}
			kind := CodexSSEIgnored
			if test.name == "completed response" {
				kind = CodexSSECompleted
			}
			if err := broker.writeResponseMessage(context.Background(), downstream, websocket.TextMessage, []byte(test.frame), kind); err != nil {
				t.Fatal(err)
			}
			writes := downstream.writtenPayloads()
			if len(writes) != 1 {
				t.Fatalf("downstream frame = %q, want %q", writes, test.want)
			}
			var got, want any
			if err := json.Unmarshal(writes[0], &got); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(test.want), &want); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("downstream frame = %s, want %s", writes[0], test.want)
			}
		})
	}
}
