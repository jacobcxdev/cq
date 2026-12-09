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

const (
	codexWSInterruptAccepted     = "response.interrupt.accepted"
	codexWSInterruptFailed       = "response.interrupt.failed"
	codexWSOutputItemInterrupted = "response.output_item.interrupted"
)

func codexWSInterruptProviderEvent(frame codexWSUpstreamRead) (kind, responseID string) {
	if frame.messageType != websocket.TextMessage || len(frame.payload) > 1024 ||
		!bytes.Contains(frame.payload, []byte("interrupt")) {
		return "", ""
	}
	var event struct {
		Type           string  `json:"type"`
		ResponseID     string  `json:"response_id"`
		SequenceNumber *uint64 `json:"sequence_number"`
		ItemID         string  `json:"item_id"`
		OutputIndex    *uint64 `json:"output_index"`
	}
	if json.Unmarshal(frame.payload, &event) != nil || event.ResponseID == "" ||
		validateCodexJSONAuthority(frame.payload, "Codex interrupt event", func(_ []string, _ string) bool { return true }) != nil {
		return "", ""
	}
	switch event.Type {
	case codexWSInterruptAccepted, codexWSInterruptFailed:
		return event.Type, event.ResponseID
	case codexWSOutputItemInterrupted:
		if event.ItemID != "" && event.OutputIndex != nil && event.SequenceNumber != nil {
			return event.Type, event.ResponseID
		}
	}
	return "", ""
}

func codexWSInterruptAcknowledgementID(frame codexWSUpstreamRead) string {
	kind, id := codexWSInterruptProviderEvent(frame)
	if kind == codexWSInterruptAccepted || kind == codexWSInterruptFailed {
		return id
	}
	return ""
}

func codexWSInterruptedResponseMatches(payload []byte, responseID string) bool {
	if responseID == "" {
		return false
	}
	var response struct {
		ID                string `json:"id"`
		Status            string `json:"status"`
		IncompleteDetails struct {
			Reason string `json:"reason"`
		} `json:"incomplete_details"`
	}
	return json.Unmarshal(payload, &response) == nil && response.ID == responseID &&
		response.Status == "incomplete" && response.IncompleteDetails.Reason == "interrupted" &&
		validateCodexJSONAuthority(payload, "Codex interrupted response", func(path []string, key string) bool {
			return len(path) == 0 && (codexJSONNameEqual(key, "id") || codexJSONNameEqual(key, "status") || codexJSONNameEqual(key, "incomplete_details")) ||
				len(path) == 1 && codexJSONNameEqual(path[0], "incomplete_details") && codexJSONNameEqual(key, "reason")
		}) == nil
}
