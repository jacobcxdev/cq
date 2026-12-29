package proxy

import (
	"bytes"
	"net/http"
	"testing"

	"github.com/gorilla/websocket"
)

func TestNormalProxyTransportFirstSeenMidTurnCompaction(t *testing.T) {
	for _, transport := range []string{"http", "websocket_frame"} {
		t.Run(transport, func(t *testing.T) {
			h := newNormalTransportGateCodexCallerHarness(t, normalTransportGateHTTPSuccess)
			// Rescue carried the turn so the normal worker has no lease for it.
			meta := CodexTurnMetadata{SessionID: "session", ThreadID: "thread", TurnID: "turn", RequestKind: CodexRequestCompaction, CompactionPhase: CodexCompactionMidTurn}
			body := normalTransportGateHTTPBody(t, meta)
			body = bytes.Replace(body, []byte(`"compaction":"mid_turn"`), []byte(`"compaction":{"phase":"mid_turn","trigger":"auto","reason":"context_limit","implementation":"responses_compaction_v2","strategy":"memento"}`), 1)
			if transport == "http" {
				status, response := normalTransportGateHTTPCall(t, h, body)
				if status != http.StatusOK || !bytes.Contains(response, []byte("response.completed")) {
					t.Fatalf("first compaction = %d %s", status, response)
				}
			} else {
				conn := normalTransportGateWebSocket(t, h)
				defer conn.Close()
				body = bytes.Replace(body, []byte(`"stream":true`), []byte(`"type":"response.create"`), 1)
				if err := conn.WriteMessage(websocket.TextMessage, body); err != nil {
					t.Fatal(err)
				}
				normalTransportGateReadWSCompletion(t, conn)
			}
			receipts := normalTransportGateReceipts(h.backend.snapshot(), transport)
			if len(receipts) != 1 || receipts[0].payload != string(body) {
				t.Fatalf("expected one unchanged provider request, got %d", len(receipts))
			}
			meta.RequestKind, meta.CompactionPhase = CodexRequestTurn, ""
			status, response := normalTransportGateHTTPCall(t, h, normalTransportGateHTTPBody(t, meta))
			if status != http.StatusOK || !bytes.Contains(response, []byte("response.completed")) {
				t.Fatalf("turn after compaction = %d %s", status, response)
			}
			follow := normalTransportGateReceipts(h.backend.snapshot(), "http")
			if len(follow) == 0 || follow[len(follow)-1].accountID != receipts[0].accountID {
				t.Fatal("follow-up lost the compaction account")
			}
			h.backend.assertNoFailure(t)
		})
	}
}

func TestFirstSeenMidTurnCompactionPreservesContinuityRequirements(t *testing.T) {
	for _, tc := range []string{"previous_response", "turn_state"} {
		t.Run(tc, func(t *testing.T) {
			h := newNormalTransportGateCodexCallerHarness(t, normalTransportGateHTTPSuccess)
			meta := CodexTurnMetadata{SessionID: "session", ThreadID: "thread", TurnID: "turn", RequestKind: CodexRequestCompaction, CompactionPhase: CodexCompactionMidTurn}
			body := normalTransportGateHTTPBody(t, meta)
			hdr := http.Header{}
			if tc == "previous_response" {
				body = normalTransportGateHTTPContinuationBody(t, meta, "unverified-previous")
			} else {
				hdr.Set("X-Codex-Turn-State", "unverified-state")
			}
			status, _ := normalTransportGateHTTPCall(t, h, body, hdr)
			if status < 400 || len(h.backend.snapshot()) != 0 {
				t.Fatalf("unverified continuity dispatched or accepted: %d", status)
			}
			h.backend.assertNoFailure(t)
		})
	}
}
