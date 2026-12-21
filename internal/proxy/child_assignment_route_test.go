package proxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/gorilla/websocket"
)

// A new child can receive old parent deliveries before its assignment and
// current permission metadata after it. Neither is a substitute for the task.
func TestZAIChildAssignmentRoute(t *testing.T) {
	const launch = `{"history_initialization":"new","subagent_kind":"thread_spawn","thread_id":"child","parent_thread_id":"parent"}`
	const permissions = `{"type":"message","role":"developer","content":"current permissions"}`
	const opaque = `{"type":"encrypted_content","encrypted_content":"gAAAAAfixtureonly"}`
	assignment := func(kind, payload string) string {
		return fmt.Sprintf(`{"type":"agent_message","author":"/root","recipient":"/root/river","content":[{"type":"input_text","text":"Message Type: %s\nTask name: /root/river\nSender: /root\nPayload:\n"},%s]}`, kind, payload)
	}
	first := assignment("NEW_TASK", `{"type":"input_text","text":"parcel-13"}`)
	next := assignment("MESSAGE", `{"type":"input_text","text":"parcel-27"}`)
	prior := first + `,{"type":"message","role":"assistant","content":"first reply"},`
	for _, tc := range []struct {
		name, task, want string
	}{
		{"spawn", first, "parcel-13"},
		{"follow-up", prior + next, "parcel-27"},
		{"opaque-spawn", assignment("NEW_TASK", opaque), ""},
		{"opaque-follow-up", prior + assignment("MESSAGE", opaque), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				var req struct{ Input []json.RawMessage }
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Input) < 2 {
					t.Errorf("missing assignment: %v", err)
				} else {
					body, _ := json.Marshal(req.Input)
					task := req.Input[len(req.Input)-2]
					if bytes.Contains(body, []byte("receipt 47")) || bytes.Contains(body, []byte("gAAAAAfixtureonly")) ||
						bytes.Count(body, []byte(tc.want)) != 1 || !bytes.Contains(task, []byte(tc.want)) || !bytes.Contains(task, []byte(`"role":"user"`)) {
						t.Errorf("unexpected child input: %s", body)
					}
				}
				writeZAITestSSE(w, "reply", nil)
			}))
			defer upstream.Close()
			s := &Server{Config: &Config{ClaudeUpstream: upstream.URL}, Catalog: zaiTestCatalog(), ZAIAPIKey: func() (string, error) { return "test-key", nil }, ZAIUpstream: upstream.URL}
			c := openZAITestWebSocket(t, s, nil)
			frame := fmt.Sprintf(`{"type":"response.create","model":"glm-5.3-flash","client_metadata":{"x-codex-turn-metadata":%q},"input":[%s,%s,%s]}`, launch, desktopDelivery("codex_app", "send_message_to_thread"), tc.task, permissions)
			if err := c.WriteMessage(websocket.TextMessage, []byte(frame)); err != nil {
				t.Fatal(err)
			}
			if tc.want != "" {
				if got := readZAITestCompletion(t, c); got.Response.ID != "reply" || calls.Load() != 1 {
					t.Fatalf("unexpected response %q, calls %d", got.Response.ID, calls.Load())
				}
				return
			}
			_, data, err := c.ReadMessage()
			if err != nil || calls.Load() != 0 || !bytes.Contains(data, []byte("encrypted_agent_message_unsupported")) || bytes.Contains(data, []byte("gAAAAAfixtureonly")) {
				t.Fatalf("expected local rejection, got %s, calls %d, error %v", data, calls.Load(), err)
			}
		})
	}
}
