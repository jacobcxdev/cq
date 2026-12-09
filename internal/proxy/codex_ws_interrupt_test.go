package proxy

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestCodexWSInterruptForwardsOnlyMatchingResponse(t *testing.T) {
	const matching = `{"type":"response.interrupt","response_id":"active","mode":"discard_partial_items"}`
	const stale = `{"type":"response.interrupt","response_id":"stale","mode":"discard_partial_items"}`
	const nextTurn = `{"type":"response.create","previous_response_id":"active"}`
	queued := make(chan codexWSUpstreamRead, 4)
	for _, payload := range []string{stale, matching, matching, nextTurn} {
		queued <- codexWSUpstreamRead{messageType: websocket.TextMessage, payload: []byte(payload)}
	}
	reader := &codexWSDownstreamReader{frames: queued}
	conn := &codexWSBrokerConnStub{}
	active := &codexWSActiveUpstream{conn: conn, readFrames: make(chan codexWSUpstreamRead)}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	var sent bool
	readCodexWSInterruptibleMessage(ctx, active, reader, "active", &sent)
	if got := conn.writtenPayloads(); !sent || len(got) != 1 || !bytes.Equal(got[0], []byte(matching)) {
		t.Fatalf("control writes = %q, want only the matching interrupt once", got)
	}
	if reader.deferred == nil || string(reader.deferred.payload) != nextTurn {
		t.Fatal("next create was not retained for normal admission")
	}
}

func TestCodexWSInterruptRejectsOtherShapes(t *testing.T) {
	for _, payload := range []string{
		`{"type":"response.interrupt","response_id":"active","mode":"other"}`,
		`{"type":"response.interrupt","response_id":"","mode":"discard_partial_items"}`,
		`{"type":"response.interrupt","response_id":"active","mode":"discard_partial_items","model":"other"}`,
		`{"type":"response.interrupt","response_id":"active","response_id":"other","mode":"discard_partial_items"}`,
	} {
		if id := codexWSInterruptResponseID(websocket.TextMessage, []byte(payload)); id != "" {
			t.Fatalf("unsupported control accepted: %q", payload)
		}
	}
}

func TestCodexWSIdleIgnoresDelayedInterruptAcknowledgement(t *testing.T) {
	frames := make(chan codexWSUpstreamRead, 1)
	frames <- codexWSUpstreamRead{
		messageType: websocket.TextMessage,
		payload:     []byte(`{"type":"response.interrupt.accepted","response_id":"previous"}`),
	}
	active := &codexWSActiveUpstream{readFrames: frames, interruptResponseID: "previous"}
	if err := codexWSIdleUpstreamError(active); err != nil || active.interruptResponseID != "" {
		t.Fatalf("idle socket rejected delayed acknowledgement: %v", err)
	}
}

func TestCodexWSInterruptTerminalRequiresMatchingSteeringEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, steeringID, reason string
		want                     CodexSSEEventKind
	}{
		{"matching interruption", "active", "interrupted", CodexSSECompleted},
		{"no steering", "", "interrupted", CodexSSEError},
		{"different response", "other", "interrupted", CodexSSEError},
		{"different reason", "active", "max_output_tokens", CodexSSEError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frame := []byte(`{"type":"response.incomplete","response":{"id":"active","status":"incomplete","end_turn":true,"incomplete_details":{"reason":"` + tc.reason + `"}}}`)
			got := classifyCodexSSEDataWithInterruptedResponse(frame, tc.steeringID)
			if got.Kind != tc.want || (tc.want == CodexSSECompleted && (got.ResponseID != "active" || got.EndTurn == nil || *got.EndTurn)) {
				t.Fatalf("interruption classification = %s, anchor = %q, end turn = %v", got.Kind, got.ResponseID, got.EndTurn)
			}
		})
	}
}
