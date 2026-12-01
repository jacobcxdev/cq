package proxy

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	codex "github.com/jacobcxdev/cq/internal/provider/codex"
)

// A silent provider must not retain a streaming attempt indefinitely, even
// while the client keeps its socket open or another turn waits behind it.
func TestCodexWSResponseIdleTimeoutReleasesAttempt(t *testing.T) {
	for _, test := range []struct {
		name         string
		reused       bool
		blockedWrite bool
	}{{name: "fresh"}, {name: "reused", reused: true}, {name: "downstream write", blockedWrite: true}} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			coordinator, _, _ := openCodexLeaseRuntimeTestCoordinator(t)
			runtimeLease := newCodexLeaseRuntimeTest(t, coordinator)
			plan := codexLeaseRuntimeTestPlan("turn-a", []CodexLeaseAttemptSlotPlan{{
				AccountKey: "account-a", CandidateID: "candidate-a", Kind: CodexAttemptSlotDirect,
			}})
			handle, err := runtimeLease.BeginRequest(plan)
			if err != nil {
				t.Fatal(err)
			}
			handle, err = handle.MarkDispatched()
			if err != nil {
				t.Fatal(err)
			}
			lifecycle, err := newCodexWSLifecycle(handle, 1, 1)
			if err != nil {
				t.Fatal(err)
			}
			upstream := &codexWSBrokerConnStub{
				roleKnown:     true,
				reads:         []codexWSBrokerRead{{messageType: websocket.TextMessage, payload: []byte(`{"type":"response.created","response":{"id":"resp_fixture_a"}}`)}},
				readGateAfter: 1, readGate: make(chan struct{}),
			}
			active := codexWSActiveUpstream{conn: upstream, account: "account-a", generation: 1}
			if test.reused {
				startCodexWSUpstreamReader(context.Background(), &active)
			}
			var downstream websocketRelayConn = &codexWSBrokerConnStub{}
			if test.blockedWrite {
				blocked := newCodexWSJoinedCancellationConn()
				close(blocked.releaseCancellation)
				downstream = blocked
			}
			broker, err := newCodexTerminatingWSBroker(codexTerminatingWSBrokerConfig{
				Plans: &codexWSBrokerPlannerStub{}, Upstream: &codexWSBrokerDialerStub{},
				UpstreamURL: "wss://example.invalid/responses", DownstreamGeneration: 1,
				ResponseIdleTimeout: 20 * time.Millisecond,
			})
			if err != nil {
				t.Fatal(err)
			}
			pending, err := newCodexWSPendingFrameOwned(websocket.TextMessage, codexTerminatingWSFrame("turn-a", ""))
			if err != nil {
				t.Fatal(err)
			}
			defer pending.Release()
			tracePath := filepath.Join(t.TempDir(), "trace.jsonl")
			diagnostics, err := OpenDiagnosticsWriter(tracePath)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = diagnostics.Close() })
			traceCtx := withCodexTrace(context.Background(), diagnostics, nil, CodexTraceStart{Transport: "websocket"})
			ctx, cancel := context.WithCancel(traceCtx)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				index := 0
				_, serveErr := broker.serveDispatchedFrame(ctx, downstream, pending, lifecycle, nil, &index, false, false, &active, codexWSDialResult{})
				done <- serveErr
			}()
			select {
			case err = <-done:
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("silent response = %v, want inactivity deadline", err)
				}
			case <-time.After(time.Second):
				cancel()
				<-done
				t.Fatal("stalled response retained attempt after inactivity deadline")
			}
			events := readCodexTraceEvents(t, tracePath)
			requireCodexTraceEvent(t, events, func(event CodexTraceEvent) bool {
				return event.Phase == "upstream_frame" && event.FrameReadAt != nil &&
					!event.FrameReadAt.After(event.Time) && event.UpstreamResponseID == "resp_fixture_a"
			}, "socket read completion and provider response ID")
			failedPhase := "upstream_read"
			if test.blockedWrite {
				failedPhase = "downstream_write"
			}
			requireCodexTraceEvent(t, events, func(event CodexTraceEvent) bool {
				return event.Phase == failedPhase && event.Outcome == "error" && event.Stream != nil &&
					event.Stream.LastFrame == CodexSSECreated && event.Stream.ResponseID == "resp_fixture_a"
			}, "correct failure boundary and last completed frame")

			record := lifecycle.handle.record
			if record.State != LeaseOrphaned || codexLeaseCurrentAttemptState(record) != CodexAttemptIndeterminate ||
				record.RoutingRefs != 0 || record.AttemptRefs != 0 || record.ResponseObserverRefs != 0 || !record.SocketLineageExtinct {
				t.Fatalf("idle attempt not released: state=%s attempt=%s refs=%d/%d/%d extinct=%t", record.State,
					codexLeaseCurrentAttemptState(record), record.RoutingRefs, record.AttemptRefs, record.ResponseObserverRefs, record.SocketLineageExtinct)
			}
			upstream.mu.Lock()
			closed := upstream.closed
			upstream.mu.Unlock()
			if !closed {
				t.Fatal("released attempt still has live upstream transport")
			}
			// Exercise persisted state rather than only the lifecycle's local copy.
			ready, reason, err := runtimeLease.requestPlanningAvailable(plan.Key, []codex.AccountKey{"account-a"}, plan.Authority)
			if err != nil || !ready {
				t.Fatalf("successor planning after idle timeout = %t, %q, %v", ready, reason, err)
			}
			successor, err := runtimeLease.BeginRequest(plan)
			if err != nil {
				t.Fatalf("successor blocked by idle attempt: %v", err)
			}
			successor, err = successor.MarkDispatched()
			if err == nil {
				successor, err = successor.AdmitHTTP2xx()
			}
			if err == nil {
				successor, err = successor.ProviderCompleted(CodexHTTPCompletionEvidence{EndTurn: true})
			}
			if err == nil {
				_, err = successor.Drain()
			}
			if err != nil {
				t.Fatalf("successor did not complete: %v", err)
			}
		})
	}
}

func TestCodexWSResponseIdleTimeoutRenewsForProgress(t *testing.T) {
	t.Parallel()
	coordinator, _, _ := openCodexLeaseRuntimeTestCoordinator(t)
	planner := &codexWSBrokerPlannerStub{
		runtime: newCodexLeaseRuntimeTest(t, coordinator),
		slots:   []CodexLeaseAttemptSlotPlan{{AccountKey: "account-a", CandidateID: "candidate-a", Kind: CodexAttemptSlotDirect}},
	}
	downstream := &codexWSBrokerConnStub{reads: []codexWSBrokerRead{{messageType: websocket.TextMessage, payload: codexTerminatingWSFrame("turn-a", "")}}}
	upstream := &codexWSIdleProgressConn{
		codexWSBrokerConnStub: &codexWSBrokerConnStub{reads: []codexWSBrokerRead{
			{messageType: websocket.TextMessage, payload: []byte(`{"type":"response.created","response":{"id":"response-a"}}`)},
			{messageType: websocket.TextMessage, payload: []byte(`{"type":"response.output_text.delta","delta":"one"}`)},
			{messageType: websocket.TextMessage, payload: []byte(`{"type":"response.output_text.delta","delta":"two"}`)},
			{messageType: websocket.TextMessage, payload: []byte(`{"type":"response.output_text.delta","delta":"three"}`)},
			{messageType: websocket.TextMessage, payload: []byte(`{"type":"response.output_text.delta","delta":"four"}`)},
			{messageType: websocket.TextMessage, payload: []byte(`{"type":"response.completed","response":{"id":"response-a","end_turn":true}}`)},
		}},
		interval: 60 * time.Millisecond,
	}
	broker, err := newCodexTerminatingWSBroker(codexTerminatingWSBrokerConfig{
		Plans: planner, Upstream: &codexWSBrokerDialerStub{connections: map[codex.AccountKey][]websocketRelayConn{"account-a": {upstream}}},
		UpstreamURL: "wss://example.invalid/responses", DownstreamGeneration: 1,
		ResponseIdleTimeout: 200 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := broker.Serve(ctx, downstream); err != nil {
		t.Fatalf("progressing response exceeded total idle interval: %v", err)
	}
	if got := len(downstream.writtenPayloads()); got != 6 {
		t.Fatalf("relayed response frames = %d, want 6 including completion", got)
	}
}

type codexWSIdleProgressConn struct {
	*codexWSBrokerConnStub
	interval time.Duration
}

func (conn *codexWSIdleProgressConn) ReadMessage() (int, []byte, error) {
	time.Sleep(conn.interval)
	return conn.codexWSBrokerConnStub.ReadMessage()
}

func TestCodexWSActiveStallProbeLeavesApplicationDeadlineAuthoritative(t *testing.T) {
	for _, test := range []struct {
		outcome     string
		idleTimeout time.Duration
	}{
		{outcome: "passive", idleTimeout: 300 * time.Millisecond},
		{outcome: "pong", idleTimeout: 300 * time.Millisecond},
		{outcome: "no_pong", idleTimeout: 3 * time.Second},
	} {
		t.Run(test.outcome, func(t *testing.T) {
			t.Parallel()
			testCodexWSActiveStallProbe(t, test.outcome, test.idleTimeout)
		})
	}
}

func testCodexWSActiveStallProbe(t *testing.T, outcome string, idleTimeout time.Duration) {
	t.Helper()
	upgrader := websocket.Upgrader{}
	serverDone := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			serverDone <- err
			return
		}
		defer conn.Close()
		if outcome == "no_pong" {
			conn.SetPingHandler(func(token string) error {
				return conn.WriteControl(websocket.PongMessage, []byte("unmatched"), time.Now().Add(time.Second))
			})
		}
		if _, _, err = conn.ReadMessage(); err == nil {
			err = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"resp_fixture_silent"}}`))
		}
		serverDone <- err
		if err == nil {
			// Gorilla responds to control frames while ReadMessage waits.
			_, _, _ = conn.ReadMessage()
		}
	}))
	defer server.Close()
	origin := "ws" + strings.TrimPrefix(server.URL, "http")
	upstream, _, err := websocket.DefaultDialer.Dial(origin, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer upstream.Close()
	coordinator, _, _ := openCodexLeaseRuntimeTestCoordinator(t)
	planner := &codexWSBrokerPlannerStub{
		runtime: newCodexLeaseRuntimeTest(t, coordinator),
		slots:   []CodexLeaseAttemptSlotPlan{{AccountKey: "account-a", CandidateID: "candidate-a", Kind: CodexAttemptSlotDirect}},
	}
	downstream := &codexWSBrokerConnStub{reads: []codexWSBrokerRead{
		{messageType: websocket.TextMessage, payload: codexTerminatingWSFrame("turn-a", "")},
	}}
	broker, err := newCodexTerminatingWSBroker(codexTerminatingWSBrokerConfig{
		Plans: planner, Upstream: &codexWSBrokerDialerStub{connections: map[codex.AccountKey][]websocketRelayConn{"account-a": {upstream}}},
		UpstreamURL: origin, DownstreamGeneration: 1, ResponseIdleTimeout: idleTimeout, traceStallAfter: 30 * time.Millisecond, stallProbe: outcome != "passive",
	})
	if err != nil {
		t.Fatal(err)
	}
	tracePath := filepath.Join(t.TempDir(), "trace.jsonl")
	writer, err := OpenDiagnosticsWriter(tracePath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), idleTimeout+3*time.Second)
	defer cancel()
	ctx = withCodexTrace(ctx, writer, nil, CodexTraceStart{Transport: "websocket"})
	if err := broker.Serve(ctx, downstream); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("silent upstream returned %v, want idle timeout", err)
	}
	if err := <-serverDone; err != nil {
		t.Fatal(err)
	}
	events := readCodexTraceEvents(t, tracePath)
	requireCodexTraceEvent(t, events, func(event CodexTraceEvent) bool {
		return event.Phase == "upstream_stall" && event.UpstreamConnectionID != ""
	}, "stalled upstream read")
	if outcome == "passive" {
		for _, event := range events {
			if event.Phase == "upstream_liveness" {
				t.Fatal("passive trace sent an active probe")
			}
		}
	} else {
		requireCodexTraceEvent(t, events, func(event CodexTraceEvent) bool {
			return event.Phase == "upstream_liveness" && event.Outcome == outcome && event.UpstreamConnectionID != ""
		}, "upstream liveness outcome")
	}
	requireCodexTraceEvent(t, events, func(event CodexTraceEvent) bool {
		return event.Phase == "upstream_read" && event.Reason == "deadline_exceeded"
	}, "application read deadline")
}
