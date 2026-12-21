package proxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/jacobcxdev/cq/internal/provider/grok"
)

const desktopDelegation = `<codex_delegation>
  <source_thread_id>11111111-2222-7333-8444-555555555555</source_thread_id>
  <input>Confirm café &amp; receipt 47.</input>
</codex_delegation>`

func desktopDelivery(namespace, name string) string {
	return fmt.Sprintf(`{"type":"function_call_output","namespace":%q,"name":%q,"output":%q}`, namespace, name, desktopDelegation)
}

func checkDesktopDelivery(t *testing.T, body []byte, index int, id string) {
	t.Helper()
	var req struct{ Input []json.RawMessage }
	if err := json.Unmarshal(body, &req); err != nil || len(req.Input) <= index || bytes.Count(body, []byte("receipt 47")) != 1 {
		t.Errorf("missing or repeated delegation at %d in %s", index, body)
		return
	}
	var item struct {
		Type, Role, ID string
		Content        []openaiInputContentPart
	}
	d := json.NewDecoder(bytes.NewReader(req.Input[index]))
	d.DisallowUnknownFields()
	if d.Decode(&item) != nil || item.Type != "message" || item.Role != "user" || item.ID != id || len(item.Content) != 1 ||
		item.Content[0].Type != "input_text" || item.Content[0].Text != desktopDelegation {
		t.Errorf("unexpected delegated input %s", req.Input[index])
	}
}

func TestDesktopDelegationInput(t *testing.T) {
	const prefix = `{ "model":"gpt-5.6-luna", "input":[{ "type":"reasoning","encrypted_content":"opaque" },`
	const suffix = `,{"type":"message","role":"assistant","content":"ack"}], "flag":9007199254740993 }`
	for _, tool := range []string{"codex_app.send_message_to_thread", "codex_app.create_thread", "codex_app.handoff_thread", "cloud_threads.send_message"} {
		t.Run(tool, func(t *testing.T) {
			ns, name, _ := strings.Cut(tool, ".")
			item := strings.Replace(desktopDelivery(ns, name), `"output"`, `"id":"retained","internal_chat_message_metadata_passthrough":{"turn_id":"11111111-2222-7333-8444-666666666666","create_time":1234.56},"output"`, 1)
			body := []byte(prefix + item + suffix)
			got, changed, err := normaliseCQCompactionInput(nil, body, "")
			if err != nil || !changed || !bytes.HasPrefix(got, []byte(prefix)) || !bytes.HasSuffix(got, []byte(suffix)) {
				t.Fatal("failed to convert retained delegation in place")
			}
			checkDesktopDelivery(t, got, 1, "retained")
			again, changed, err := normaliseCQCompactionInput(nil, got, "")
			if err != nil || changed || !bytes.Equal(again, got) {
				t.Fatal("rewrote a replayed delegation")
			}
		})
	}
}

func TestDesktopDelegationPreservesOtherInput(t *testing.T) {
	item := desktopDelivery("codex_app", "send_message_to_thread")
	for name, raw := range map[string]string{
		"paired":          strings.Replace(item, `"output"`, `"call_id":"call-1","output"`, 1),
		"private":         strings.Replace(item, `"output"`, `"encrypted_content":"opaque","output"`, 1),
		"metadata":        strings.Replace(item, `"output"`, `"internal_chat_message_metadata_passthrough":{"private":"opaque"},"output"`, 1),
		"unknown":         strings.Replace(item, `"output"`, `"custom":true,"output"`, 1),
		"wrong_owner":     desktopDelivery("other", "send_message_to_thread"),
		"tool_result":     desktopDelivery("codex_app", "read_thread"),
		"nested":          `{"type":"function_call_output","call_id":"call-2","output":[` + item + `]}`,
		"quoted":          fmt.Sprintf(`{"type":"message","role":"user","content":%q}`, desktopDelegation),
		"malformed":       strings.Replace(item, "</input>", "", 1),
		"duplicate":       strings.Replace(item, `"namespace"`, `"namespace":"other","namespace"`, 1),
		"duplicate_input": item + `], "input":[` + item,
	} {
		t.Run(name, func(t *testing.T) {
			body := []byte(`{"model":"gpt-6.3-astra","input":[` + raw + `]}`)
			got, changed, err := normaliseCQCompactionInput(nil, body, "")
			if err != nil || changed || !bytes.Equal(body, got) {
				t.Fatal("altered non-delegation")
			}
		})
	}
}

func TestDesktopDelegationNativeHTTP(t *testing.T) {
	for _, compact := range []bool{false, true} {
		t.Run(fmt.Sprintf("compact_%t", compact), func(t *testing.T) {
			capture := &cqCompactionCapturingHTTP{}
			s := &Server{Config: &Config{LocalToken: zaiCodecTestToken}, CodexNativeHTTP: capture}
			body := []byte(`{"model":"gpt-6.3-astra","input":[` + string(zaiCodecItem(t, "prior checkpoint")) + "," + desktopDelivery("codex_app", "send_message_to_thread") + `]}`)
			path, handler := "/responses", s.handleLegacyCodexResponsesRoute
			if compact {
				path += "/compact"
				handler = s.handleLegacyCodexCompactResponsesRoute
			}
			req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(encodeCodexZstd(t, body)))
			req.Header.Set("Content-Encoding", "zstd")
			w := httptest.NewRecorder()
			handler(w, req)
			if w.Code != http.StatusNoContent || capture.encoding != "" || !strings.Contains(capture.body, "prior checkpoint") {
				t.Fatal("failed to restore previous checkpoint")
			}
			checkDesktopDelivery(t, []byte(capture.body), 1, "")
		})
	}
}

func TestDesktopDelegationSubscriptionReplay(t *testing.T) {
	for _, model := range []string{"glm-5.3", "kimi-k3", "grok-test"} {
		t.Run(model, func(t *testing.T) {
			reply := func(w http.ResponseWriter, _ *http.Request, body []byte) {
				checkDesktopDelivery(t, body, 1, "")
				if bytes.Contains(body, []byte(zaiCompactionPrompt)) {
					writeZAICompactionTestSSE(w, "summary", []json.RawMessage{json.RawMessage(zaiTestSummaryMessage)})
				} else {
					writeZAITestSSE(w, "answer", nil)
				}
			}
			transport := func(r *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				var body json.RawMessage
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				reply(w, r, body)
				return w.Result(), nil
			}
			s := &Server{
				Config: &Config{LocalToken: zaiCodecTestToken}, Catalog: openCodeGoTestCatalog(),
				ZAIAccounts: zaiTestAccounts, ZAITransport: roundTripFunc(transport),
				SharedBudgetRoutes: openCodeGoTestRoutes(transport),
			}
			if model == "grok-test" {
				s = grokTestServer(&grokTestAuthority{accounts: []grok.Account{{ID: "a", UserID: "user-a"}}, respond: reply})
			}
			c := openZAITestWebSocket(t, s, nil)
			previous := ""
			for i, user := range []string{`{"role":"user","content":"prior"}`, desktopDelivery("codex_app", "send_message_to_thread"), `{"type":"compaction_trigger"}`} {
				frame := fmt.Sprintf(`{"type":"response.create","model":%q,"generate":%t,"previous_response_id":%q,"input":[%s]}`, model, i != 0, previous, user)
				if err := c.WriteMessage(websocket.TextMessage, []byte(frame)); err != nil {
					t.Fatal(err)
				}
				previous = readZAITestCompletion(t, c).Response.ID
			}
			if !strings.HasPrefix(previous, "cq_zai_compaction_") {
				t.Fatal("failed to compact")
			}
		})
	}
}

// A fresh native child can inherit standalone mailbox deliveries even when
// Codex omits the parent's user messages. A warm fork keeps its history.
func TestDesktopDelegationChildHistory(t *testing.T) {
	const launch = `{"history_initialization":"new","subagent_kind":"thread_spawn","thread_id":"child","parent_thread_id":"parent","turn_id":"child-turn","parent_turn_id":"parent-turn"}`
	const task = `{"type":"agent_message","author":"/root","recipient":"/root/helper","content":[{"type":"input_text","text":"Message Type: NEW_TASK\nTask name: /root/helper\nSender: /root\nPayload:\nparcel-13"}]}`
	const rules = `{"type":"message","role":"developer","content":"local-rule"}`
	delivered := desktopDelivery("codex_app", "create_thread")
	paired := strings.Replace(desktopDelivery("codex_app", "send_message_to_thread"), `"output"`, `"call_id":"paired","output"`, 1)
	warm := strings.Replace(launch, `"new"`, `"warm_fork"`, 1)
	for _, tc := range []struct {
		name, header, frame, assignment string
		kept                            int
	}{
		{"http", launch, "", task, 0},
		{"ws", "", launch, task, 0},
		{"warm", warm, "", task, 2},
		{"frame-current", launch, warm, task, 2},
		{"regular", "", "", task, 2},
		{"different-parent", strings.Replace(launch, `"parent"`, `"other"`, 1), "", task, 2},
		{"followup-only", launch, "", strings.Replace(task, "NEW_TASK", "MESSAGE", 1), 2},
		{"opaque-current", launch, "", strings.Replace(task, `parcel-13"}`, `"},{"type":"encrypted_content","encrypted_content":"opaque-fixture"}`, 1), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(`{"model":"glm-5.4","input":[` + strings.Join([]string{rules, delivered, paired, delivered, tc.assignment, delivered}, ",") + "]}")
			if tc.frame != "" {
				body = []byte(fmt.Sprintf(`{"client_metadata":{"x-codex-turn-metadata":%q},`, tc.frame) + string(body[1:]))
			}
			req := httptest.NewRequest("POST", "/responses", nil)
			req.Header.Set("Thread-Id", "child")
			req.Header.Set("X-Codex-Parent-Thread-Id", "parent")
			if tc.header != "" {
				req.Header.Set(codexTurnMetadataKey, tc.header)
			}
			got, err := restoreCQCompactionHTTPBody(req, body, "")
			if err != nil || !bytes.Contains(got, []byte(tc.assignment)) || !bytes.Contains(got, []byte(rules)) || !bytes.Contains(got, []byte(paired)) ||
				bytes.Count(got, []byte("receipt 47")) != tc.kept+2 || bytes.Count(got, []byte(`"role":"user"`)) != tc.kept+1 {
				t.Fatalf("unexpected delivery count %d, error %v", bytes.Count(got, []byte("receipt 47")), err)
			}
		})
	}
}
