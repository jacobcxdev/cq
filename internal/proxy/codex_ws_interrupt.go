package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	"github.com/gorilla/websocket"
)

const codexWSInterruptEvent = "response.interrupt"

type codexWSDownstreamReaderKey struct{}

// codexWSInterruptResponseID recognises Codex's steering frame without
// allowing it to carry routing authority or opening a new inference attempt.
func codexWSInterruptResponseID(messageType int, payload []byte) string {
	if messageType != websocket.TextMessage || len(payload) > 1024 {
		return ""
	}
	var fields map[string]string
	if json.Unmarshal(payload, &fields) != nil || len(fields) != 3 ||
		fields["type"] != codexWSInterruptEvent || fields["mode"] != "discard_partial_items" {
		return ""
	}
	if validateCodexJSONAuthority(payload, "Codex interruption", func(_ []string, _ string) bool { return true }) != nil {
		return ""
	}
	return fields["response_id"]
}

// readCodexWSInterruptibleMessage keeps create frames in FIFO order. Once a
// subsequent turn is queued, only the outer broker loop may consume it.
func readCodexWSInterruptibleMessage(ctx context.Context, active *codexWSActiveUpstream, reader *codexWSDownstreamReader, responseID string, interruptSent *bool) codexWSUpstreamRead {
	for reader != nil && reader.deferred == nil && responseID != "" {
		select {
		case <-ctx.Done():
			return codexWSUpstreamRead{err: ctx.Err()}
		case upstream, ok := <-active.readFrames:
			if !ok {
				return codexWSUpstreamRead{err: errors.New("Codex upstream WebSocket read failed")}
			}
			return upstream
		case downstream, ok := <-reader.frames:
			if !ok {
				return readCodexWSActiveMessage(ctx, active)
			}
			target := codexWSInterruptResponseID(downstream.messageType, downstream.payload)
			if target == "" {
				reader.deferred = &downstream
				break
			}
			outcome := "ignored"
			var err error
			if target == responseID && !*interruptSent {
				err = writeCodexWSMessage(ctx, active.conn, downstream.messageType, downstream.payload)
				*interruptSent = err == nil
				if err == nil {
					active.interruptResponseID = responseID
				}
				outcome = "forwarded"
				if err != nil {
					outcome = "error"
				}
			}
			clearBytes(downstream.payload)
			emitCodexTrace(ctx, CodexTraceEvent{Phase: "downstream_frame", EventName: codexWSInterruptEvent, Outcome: outcome})
			if err != nil {
				return codexWSUpstreamRead{err: err}
			}
		}
	}
	return readCodexWSActiveMessage(ctx, active)
}

// A delayed acknowledgement for a previously forwarded interruption is a
// maintenance event after that response completes.
func codexWSInterruptAcknowledgementID(frame codexWSUpstreamRead) string {
	if frame.messageType != websocket.TextMessage || len(frame.payload) > 1024 ||
		!bytes.Contains(frame.payload, []byte("response.interrupt.")) {
		return ""
	}
	var event struct {
		Type       string `json:"type"`
		ResponseID string `json:"response_id"`
	}
	if json.Unmarshal(frame.payload, &event) != nil ||
		(event.Type != "response.interrupt.accepted" && event.Type != "response.interrupt.failed") ||
		validateCodexJSONAuthority(frame.payload, "Codex interrupt acknowledgement", func(_ []string, _ string) bool { return true }) != nil {
		return ""
	}
	return event.ResponseID
}
