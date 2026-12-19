package dots

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jacobcxdev/cq/internal/antigravity"
)

func historyHarness(t *testing.T, page func(cloudMessage) json.RawMessage) *cloudHarness {
	t.Helper()
	h := &cloudHarness{b: &cloudBridge{ctx: t.Context()}, calls: make(map[string]chan cloudMessage), prefix: "cq-harness/history/"}
	h.b.local = &cloudLocal{input: cloudTestWriter{write: func(raw []byte) (int, error) {
		request := cloudHarnessObject(raw)
		params := cloudHarnessObject(request["params"])
		if request.method() != "thread/turns/list" || cloudHarnessString(params, "itemsView") != "summary" || cloudHarnessString(params, "sortDirection") != "desc" || !cloudHarnessBool(params, "deferImages", false) {
			t.Fatal("expected a descending native history request without images")
		}
		h.observe(cloudHarnessRaw(map[string]any{"id": request["id"], "result": page(params)}))
		return len(raw), nil
	}}}
	return h
}

func TestGeminiHistoryKeepsOnlyNewVisibleText(t *testing.T) {
	calls := 0
	h := historyHarness(t, func(params cloudMessage) json.RawMessage {
		calls++
		if cloudHarnessString(params, "threadId") != "chat" {
			t.Fatal("wrong thread")
		}
		switch cloudHarnessString(params, "cursor") {
		case "":
			return json.RawMessage(`{"data":[{"id":"pending","status":"inProgress","items":[{"type":"agentMessage","text":"excluded"}]},
            {"id":"latest","status":"completed","items":[
                {"type":"userMessage","content":[{"type":"text","text":"newer"},{"type":"image","url":"excluded"},{"type":"text","text":"Current user request"}]},
                {"type":"agentMessage","phase":"final_answer","moderation":{"moderated":false,"display":{"mode":"show"}},"text":"last","encrypted_content":"excluded"}
            ]}],"nextCursor":"older"}`)
		case "older":
			return json.RawMessage(`{"data":[{"id":"old","status":"interrupted","items":[
                {"type":"userMessage","content":[{"type":"text","text":"first"}]},
                {"type":"hookPrompt","text":"excluded"},
                {"type":"reasoning","text":"excluded"},
                {"type":"developerMessage","text":"excluded"},
                {"type":"systemMessage","text":"excluded"},
                {"type":"mcpToolCall","text":"excluded","result":{"text":"excluded"}},
                {"type":"agentMessage","text":"excluded","moderation":{"moderated":false,"display":{"mode":"hide"}}},
                {"type":"agentMessage","text":"excluded","moderation":{"moderated":true}},
                {"type":"agentMessage","text":"excluded","hidden":true},
                {"type":"agentMessage","text":"excluded","phase":"analysis"},
                {"type":"agentMessage","text":"api_key=excluded"},
                {"type":"userMessage","content":[{"type":"text","text":"` + strings.Repeat("ab34", 50) + `"}]},
                {"type":"agentMessage","phase":"commentary","text":"second"}]},
                {"id":"known","items":[{"type":"agentMessage","text":"excluded"}]}],"nextCursor":"stop"}`)
		}
		t.Fatal("read beyond previous Gemini turn")
		return nil
	})
	got, err := geminiHistory(t.Context(), h, "chat", "known")
	want := `{"user":"first"}
{"assistant":"second"}
{"user":"newer\nCurrent user request"}
{"assistant":"last"}

Current user request
`
	if err != nil || calls != 2 || !strings.HasSuffix(got, want) || strings.Count(got, "\n") != 7 {
		t.Fatalf("unexpected history, %d pages, %d bytes, %v", calls, len(got), err)
	}
}

func TestGeminiHistoryBoundsNewestText(t *testing.T) {
	h := historyHarness(t, func(cloudMessage) json.RawMessage {
		return json.RawMessage(`{"data":[{"id":"new","items":[{"type":"agentMessage","text":"discarded ` + strings.Repeat(`🏁\n`, geminiHistoryLimit/4) + ` newest"}]}],"nextCursor":null}`)
	})
	text, err := geminiHistory(t.Context(), h, "chat", "")
	if err != nil || !utf8.ValidString(text) || len(text) > geminiHistoryLimit || strings.Contains(text, "discarded") || !strings.Contains(text, "newest") || !strings.Contains(text, "truncated") {
		t.Fatalf("bad truncation, %d bytes, %v", len(text), err)
	}
	var quote map[string]string
	if json.Unmarshal([]byte(strings.Split(text, "\n")[2]), &quote) != nil || strings.Contains(quote["assistant"], "�") {
		t.Fatal("invalid JSON or UTF-8")
	}
}

func TestGeminiHistoryEmptyAndMalformed(t *testing.T) {
	for _, tc := range []struct {
		data string
		fail bool
	}{
		{`{"data":[]}`, false},
		{`{"data":[{"id":"known","items":[{"type":"agentMessage","text":"already known"}]}]}`, false},
		{`{"data":null}`, true},
		{`{"data":[],"nextCursor":45}`, true},
		{`{"data":[],"nextCursor":"same"}`, true},
	} {
		h := historyHarness(t, func(cloudMessage) json.RawMessage { return json.RawMessage(tc.data) })
		if text, err := geminiHistory(t.Context(), h, "chat", "known"); (err != nil) != tc.fail || text != "" {
			t.Fatalf("unexpected result, %d bytes, %v", len(text), err)
		}
	}
}

// The bundled app server owns the transcript. No real agent, login or chat.
func TestGeminiHistoryInstalledCodex(t *testing.T) {
	exe := os.Getenv("CQ_DOTS_HARNESS_INSTALLED_CODEX")
	if !filepath.IsAbs(exe) {
		t.Skip("set CQ_DOTS_HARNESS_INSTALLED_CODEX")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	g := testGemini(t)
	g.run = func(_ context.Context, _ string, _ antigravity.Request, emit func(string) error) (string, error) {
		return "example", emit("Synthetic reply")
	}
	home := t.TempDir()
	rpc, finish := geminiInstalledBridgeWithAgent(t, ctx, home, exe, "http://127.0.0.1:1", g)
	defer finish()
	model := geminiPrefix + "gemini-4-neon"
	rpc.call("model/list", map[string]any{})
	id := cloudThreadID(rpc.call("thread/start", map[string]any{"model": model, "cwd": home, "sandbox": "read-only", "developerInstructions": "excluded"}))
	var first string
	for _, question := range []string{"Previous", "Current"} {
		result := cloudHarnessObject(rpc.call("turn/start", map[string]any{"threadId": id, "model": model, "effort": "low", "input": []map[string]string{{"type": "text", "text": question}}}))
		if first == "" {
			first = cloudHarnessString(cloudHarnessObject(result["turn"]), "id")
		}
		for rpc.next().Method != "turn/completed" {
		}
	}
	h := historyHarness(t, func(params cloudMessage) json.RawMessage {
		params["limit"] = cloudHarnessRaw(1)
		return rpc.call("thread/turns/list", params)
	})
	all, err := geminiHistory(ctx, h, id, "")
	if err != nil || !strings.Contains(all, `{"user":"Previous"}`) || strings.Contains(all, "excluded") || strings.Count(all, "Synthetic reply") != 2 {
		t.Fatalf("unexpected native history, %d bytes, %v", len(all), err)
	}
	tail, err := geminiHistory(ctx, h, id, first)
	if err != nil || strings.Contains(tail, "Previous") || !strings.Contains(tail, `{"user":"Current"}`) || strings.Count(tail, "Synthetic reply") != 1 {
		t.Fatalf("unexpected native continuation, %d bytes, %v", len(tail), err)
	}
}
