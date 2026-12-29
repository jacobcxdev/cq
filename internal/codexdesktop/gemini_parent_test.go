package codexdesktop

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestNativeParentResumePath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	info := map[string]string{"id": "chat", "path": path, "modelProvider": "openai", "model": geminiAstra}
	h := &cloudHarness{b: &cloudBridge{ctx: t.Context()}, calls: make(map[string]chan cloudMessage), prefix: "cq-harness/parent/"}
	h.b.local = &cloudLocal{input: cloudTestWriter{write: func(raw []byte) (int, error) {
		request := cloudHarnessObject(raw)
		if request.method() != "thread/read" || cloudThreadID(request["params"]) != "chat" {
			t.Fatal("unexpected lookup")
		}
		h.observe(cloudHarnessRaw(map[string]any{"id": request["id"], "result": map[string]any{"thread": info}}))
		return len(raw), nil
	}}}
	for _, method := range []string{"thread/resume", "thread/fork"} {
		params := cloudMessage{"path": cloudHarnessRaw(path), "history": cloudHarnessRaw(nil)}
		if got := h.nativeOpeningModel(method, "chat", params); got != geminiAstra {
			t.Errorf("%s lost the saved model", method)
		}
		for _, override := range []cloudMessage{
			{"path": cloudHarnessRaw(path + ".other")},
			{"path": cloudHarnessRaw("")},
			{"path": cloudHarnessRaw(false)},
			{"path": params["path"], "history": json.RawMessage("[]")},
		} {
			if h.nativeOpeningModel(method, "chat", override) != "" {
				t.Errorf("%s borrowed the model from another rollout", method)
			}
		}
	}
}

func TestNativeChildAssignment(t *testing.T) {
	task := func(from, to, kind, body string) json.RawMessage {
		return cloudHarnessRaw(map[string]any{"type": "agent_message", "author": from, "recipient": to, "content": []any{
			map[string]string{"type": "input_text", "text": fmt.Sprintf("Message Type: %s\nTask name: %s\nSender: %s\nPayload:\n%s", kind, to, from, body)}}})
	}
	prior := task("/root", "/root/child", "NEW_TASK", "old")
	for _, tc := range []struct {
		last json.RawMessage
		want string
	}{
		{task("/root", "/root/child", "MESSAGE", "next"), "next"},
		{task("/root", "/root/other", "MESSAGE", "not for us"), ""},
		{task("/root/other", "/root/child", "MESSAGE", "not parent"), ""},
		{task("/root", "/root/child", "FINAL_ANSWER", "wrong kind"), ""},
		{json.RawMessage(`{"type":"agent_message","author":"/root","recipient":"/root/child","content":[{"type":"input_text","text":"Message Type: NEW_TASK\nTask name: /root/child\nSender: /root\nPayload:\n"},{"type":"encrypted_content","encrypted_content":"gAAAAAopaque"}]}`), ""},
		{json.RawMessage(`{"type":"message","role":"user","content":"not an assignment"}`), ""},
	} {
		task := geminiDisplayTask{nativeAssignment: true, path: "/root/child"}
		body := cloudHarnessRaw(map[string]any{"input": []json.RawMessage{prior, tc.last}})
		native, err := task.nativeTools(strings.NewReader(string(body)))
		if err != nil || native.assignment != tc.want {
			t.Fatal("incorrect assignment")
		}
	}
}

func TestNativeParentRejectsUnboundChild(t *testing.T) {
	d := &geminiDisplay{host: "127.0.0.1:1234", path: "/test"}
	for _, tc := range []struct {
		method, path, parent, model, encoding string
		status                                int
	}{
		{"GET", "responses", "parent", "cq-agy-gemini-helium", "", 426},
		{"POST", "responses", "parent", "cq-agy-gemini-helium", "", 404},
		{"POST", "responses", "other", "cq-agy-gemini-helium", "", 404},
		{"POST", "responses", "parent", "other", "", 400},
		{"POST", "responses", "parent", "cq-agy-gemini-helium", "zstd", 400},
		{"POST", "responses/compact", "parent", "cq-agy-gemini-helium", "", 404},
		{"POST", "models", "parent", "cq-agy-gemini-helium", "", 404},
	} {
		r := httptest.NewRequest(tc.method, d.path+"/native/"+tc.path, strings.NewReader(fmt.Sprintf(`{"model":%q}`, tc.model)))
		r.Host = d.host
		r.Header.Set("Thread-Id", "child")
		r.Header.Set("X-Codex-Parent-Thread-Id", tc.parent)
		r.Header.Set("X-Codex-Turn-Metadata", `{"model":"cq-agy-gemini-helium","thread_id":"child","turn_id":"T","subagent_kind":"thread_spawn","parent_thread_id":"parent"}`)
		if tc.encoding != "" {
			r.Header.Set("Content-Encoding", tc.encoding)
		}
		if tc.method == http.MethodGet {
			r.Header.Set("Upgrade", "websocket")
		}
		w := httptest.NewRecorder()
		d.serve(w, r)
		if w.Code != tc.status {
			t.Fatalf("%+v status %d", tc, w.Code)
		}
	}
}
