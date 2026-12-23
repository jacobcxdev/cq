package codexdesktop

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestCloudGatewayChunkedGeminiResume(t *testing.T) {
	const model = geminiPrefix + "gemini-pro-orchestrator-neon"
	const id = "saved"
	const mobile = "phone"
	source := cloudHarnessGatewaySource(mobile, "stream")
	history := cloudHarnessRaw(map[string]any{"id": 7, "result": map[string]any{
		"thread":        map[string]any{"id": id, "turns": []string{strings.Repeat("x", cloudGatewayMaxEnvelopeBytes)}},
		"modelProvider": "openai", "model": model, "initialTurnsPage": map[string]any{"data": []string{"history"}},
	}})
	for _, test := range []string{"success", "native parent", "other stream", "untracked", "out of order", "wrong id", "wrong thread", "oversize", "stale", "invalid base64", "duplicate key"} {
		t.Run(test, func(t *testing.T) {
			f := newCloudGatewayFixture(t)
			g, h := f.gateway, f.harness
			desktop := testGemini(t)
			h.b.harness, h.b.deps.gemini = h, desktop
			s := &cloudHarnessGatewaySession{}
			g.bind(s, mobile, "stream", true)
			key := cloudHarnessRequestKey(source, json.RawMessage("7"))
			desktop.track("7", geminiRPC{method: "thread/list"})
			reply := history
			request := cloudHarnessRequest{method: "thread/resume", params: cloudMessage{"threadId": cloudHarnessRaw(id)}}
			if test == "native parent" {
				reply = bytes.Replace(history, []byte(model), []byte("glm-5.4"), 1)
				desktop.nativeChildren = map[string]bool{"glm-5.4": true}
				request.nativeParent = &geminiRPC{method: "thread/resume", thread: id, model: "glm-5.4", nativeParent: true}
			} else if test != "untracked" {
				desktop.track(key, geminiRPC{method: "thread/resume", thread: id, model: model, provider: "openai"})
			}
			if test == "duplicate key" {
				reply = bytes.Replace(history, []byte(`"id":7`), []byte(`"id":7,"id":7`), 1)
			}
			h.requests[key] = request
			g.streams[source].prepared[1] = cloudHarnessGatewayPrepared{id: "7"}
			g.preparedCount = 1
			frame := func(client string, index int, part []byte) []byte {
				return cloudHarnessRaw(map[string]any{
					"type": "server_message_chunk", "client_id": client, "stream_id": "stream", "seq_id": 3,
					"segment_id": index, "segment_count": 2, "message_size_bytes": len(reply), "message_chunk_base64": part,
				})
			}
			first, last := frame(mobile, 0, reply[:len(reply)/2]), frame(mobile, 1, reply[len(reply)/2:])
			switch test {
			case "other stream":
				last = frame("other", 1, reply[len(reply)/2:])
			case "out of order":
				first, last = last, first
			case "wrong id":
				bad := bytes.Replace(reply, []byte(`"id":7`), []byte(`"id":8`), 1)
				first = frame(mobile, 0, bad[:len(bad)/2])
			case "wrong thread":
				bad := bytes.Replace(reply, []byte(`"saved"`), []byte(`"other"`), 1)
				first = frame(mobile, 0, bad[:len(bad)/2])
			case "oversize":
				envelope := cloudHarnessObject(first)
				envelope["message_size_bytes"] = cloudHarnessRaw(100<<20 + 1)
				first = cloudHarnessRaw(envelope)
			case "stale":
				g.outputs[source] = 3
			case "invalid base64":
				envelope := cloudHarnessObject(last)
				envelope["message_chunk_base64"] = cloudHarnessRaw("!")
				last = cloudHarnessRaw(envelope)
			}
			frames := [][]byte{first, last}
			if test == "success" {
				frames = append(frames, first, last)
			}
			for _, raw := range frames {
				got, err := g.message(s, false, raw)
				if err != nil || !bytes.Equal(got, raw) {
					t.Fatal("changed visible history segment")
				}
			}
			if desktop.pending["7"].method != "thread/list" {
				t.Fatal("remote reply consumed local request")
			}
			if test == "success" || test == "native parent" {
				if test == "success" && desktop.threads[id].model != model ||
					test == "native parent" && desktop.nativeParents[id].model != "glm-5.4" {
					t.Fatal("lost the selected model")
				}
				if g.preparedCount != 0 || len(h.requests) != 0 || h.threads[id] == nil ||
					!h.threads[id].subscriptions[source] || g.outputs[source] != 3 || s.chunks.size != 0 {
					t.Fatal("lost confirmed subscription or retained request")
				}
			} else if len(h.threads) != 0 || len(desktop.threads) != 0 || g.preparedCount != 1 {
				t.Fatal("uncorrelated segments established a subscription")
			}
		})
	}
}

func TestCloudGatewayChunkedGeminiCompletion(t *testing.T) {
	f := newCloudGatewayFixture(t)
	g, h := f.gateway, f.harness
	desktop := testGemini(t)
	h.b.harness, h.b.deps.gemini = h, desktop
	s := &cloudHarnessGatewaySession{}
	source := g.bind(s, "mobile", "stream", true)
	const id = "saved"
	h.threads[id] = &cloudHarnessThread{id: id, owned: true, subscriptions: map[string]bool{source: true}, active: true, activeTurnID: "current"}
	desktop.display = &geminiDisplay{}
	desktop.threads = map[string]geminiThread{id: {model: geminiPrefix + "gemini-4-neon", provider: "openai", turn: "current", ticket: "pending"}}
	for seq, turn := range []string{"stale", "current"} {
		message := cloudHarnessRaw(map[string]any{"method": "turn/completed", "params": map[string]any{
			"threadId": id, "turn": map[string]any{"id": turn, "status": "completed", "items": []any{strings.Repeat("x", cloudGatewayMaxEnvelopeBytes)}},
		}})
		for i, data := range [][]byte{message[:len(message)/2], message[len(message)/2:]} {
			raw := cloudHarnessRaw(map[string]any{
				"type": "server_message_chunk", "client_id": "mobile", "stream_id": "stream", "seq_id": seq + 1,
				"segment_id": i, "segment_count": 2, "message_size_bytes": len(message), "message_chunk_base64": data,
			})
			if got, err := g.message(s, false, raw); err != nil || !bytes.Equal(got, raw) {
				t.Fatal("changed visible completion")
			}
		}
		if turn == "stale" && (!h.threads[id].active || desktop.threads[id].ticket == "") {
			t.Fatal("closed a different turn")
		}
	}
	if h.threads[id].active || desktop.threads[id].lastTurn != "current" || desktop.threads[id].ticket != "" {
		t.Fatal("large response left a stale turn or ACP ticket")
	}
}
