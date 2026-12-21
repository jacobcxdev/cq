package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/jacobcxdev/cq/internal/modelregistry"
	"github.com/jacobcxdev/cq/internal/provider/grok"
)

func TestStripForeignEncryptedHistory(t *testing.T) {
	t.Run("strips foreign compaction and encrypted reasoning while preserving readable history", func(t *testing.T) {
		body := []byte(`{
			"model":"deepseek-v4.1-flash",
			"precise":9007199254740993,
			"input":[
				{"type":"compaction","id":"cmp_1","encrypted_content":"gAAAAABrGsbwFirst"},
				{"type":"compaction","id":"cmp_2","encrypted_content":"gAAAAABrGsbwSecond"},
				{"type":"reasoning","id":"rs_empty","status":"completed","summary":[],"encrypted_content":"gAAAAABrEmpty"},
				{"type":"reasoning","id":"rs_keep","status":"completed","summary":[{"type":"summary_text","text":"Kept thought."}],"encrypted_content":"gAAAAABrKeep","internal_chat_message_metadata_passthrough":{"a":1}},
				{"type":"message","role":"user","content":[{"type":"input_text","text":"Continue work."}]}
			]
		}`)
		updated, changed, err := stripForeignEncryptedHistory(body, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !changed {
			t.Fatal("expected foreign encrypted history to be stripped")
		}
		if bytes.Contains(updated, []byte("gAAAAABr")) || bytes.Contains(updated, []byte("encrypted_content")) || bytes.Contains(updated, []byte("internal_chat_message_metadata_passthrough")) {
			t.Fatalf("ciphertext or private metadata leaked: %s", updated)
		}
		if !bytes.Contains(updated, []byte("9007199254740993")) {
			t.Fatalf("envelope integer precision lost: %s", updated)
		}
		if strings.Count(string(updated), foreignCompactionNotice) != 1 {
			t.Fatalf("expected exactly one compaction notice, got: %s", updated)
		}
		if !bytes.Contains(updated, []byte("Kept thought.")) || !bytes.Contains(updated, []byte("Continue work.")) {
			t.Fatalf("readable items lost: %s", updated)
		}
	})

	t.Run("preserves provider-owned opaque items and CQ compaction items", func(t *testing.T) {
		body := []byte(`{"model":"grok-4.7","input":[{"type":"reasoning","id":"rs_grok","encrypted_content":"grok-owned","summary":[]},{"type":"compaction","encrypted_content":"cq_compaction_v1:invalid"},{"type":"message","role":"user","content":"Hello"}]}`)
		updated, changed, err := stripForeignEncryptedHistory(body, func(enc string) bool { return enc == "grok-owned" })
		if err != nil {
			t.Fatal(err)
		}
		if changed || !bytes.Equal(updated, body) {
			t.Fatalf("expected owned and CQ items to remain untouched: %s", updated)
		}
	})

	t.Run("leaves opaque-only input unchanged for downstream rejection", func(t *testing.T) {
		body := []byte(`{"model":"deepseek-v4.1-flash","input":[{"type":"compaction","encrypted_content":"gAAAAABrOnly"},{"type":"reasoning","summary":[],"encrypted_content":"gAAAAABrEmpty"}]}`)
		updated, changed, err := stripForeignEncryptedHistory(body, nil)
		if err != nil {
			t.Fatal(err)
		}
		if changed || !bytes.Equal(updated, body) {
			t.Fatalf("expected opaque-only input to remain unchanged: %s", updated)
		}
	})
}

func TestStripForeignEncryptedHistoryAnnotations(t *testing.T) {
	for kind, payload := range map[string]string{
		"message":                 `"role":"user","content":"READABLE"`,
		"agent_message":           `"content":[{"type":"input_text","text":"READABLE"}]`,
		"function_call":           `"name":"read","call_id":"a","arguments":"READABLE"`,
		"custom_tool_call":        `"name":"edit","call_id":"b","input":"READABLE"`,
		"function_call_output":    `"call_id":"a","output":"READABLE"`,
		"custom_tool_call_output": `"call_id":"b","output":[{"type":"input_image","image_url":"READABLE"}]`,
	} {
		t.Run(kind, func(t *testing.T) {
			body := []byte(`{"input":[{"type":"` + kind + `","id":"PRIVATE_ID","encrypted_content":"OPAQUE","internal_chat_message_metadata_passthrough":"PRIVATE_META",` + payload + `}]}`)
			owned, changed, err := stripForeignEncryptedHistory(body, func(value string) bool { return value == "OPAQUE" })
			if err != nil || changed || !bytes.Equal(owned, body) {
				t.Fatal("provider-owned state changed")
			}
			got, changed, err := stripForeignEncryptedHistory(body, nil)
			if err != nil || !changed || bytes.Contains(got, []byte("PRIVATE")) || bytes.Contains(got, []byte("OPAQUE")) || bytes.Count(got, []byte("READABLE")) != 1 {
				t.Fatal("failed to preserve only the readable payload")
			}
		})
	}
	for _, incomplete := range []string{
		`"type":"message","content":[]`,
		`"type":"agent_message","content":[{"type":"input_text","text":"header"},{"type":"encrypted_content","encrypted_content":"OPAQUE"}]`,
		`"type":"function_call","call_id":"a","name":"read"`,
		`"type":"function_call","call_id":"a","name":"read","arguments":"{}","encrypted_function_args":["OPAQUE"]`,
		`"type":"custom_tool_call","call_id":"b","name":"edit","input":" "`,
		`"type":"function_call_output","call_id":"a","output":[{"type":"encrypted_content","encrypted_content":"OPAQUE"}]`,
	} {
		body := []byte(`{"input":[{"encrypted_content":"OPAQUE",` + incomplete + `}]}`)
		if got, _, err := stripForeignEncryptedHistory(body, nil); err == nil || got != nil || strings.Contains(err.Error(), "OPAQUE") {
			t.Error("accepted or exposed an incomplete encrypted item")
		}
	}
}

func TestOpenCodeGoWebSocketAndCompactContinueAfterForeignCompaction(t *testing.T) {
	var seenBodies []string
	s := &Server{
		Config:  &Config{LocalToken: "test-token"},
		Catalog: openCodeGoTestCatalog(),
		SharedBudgetRoutes: openCodeGoTestRoutes(func(r *http.Request) (*http.Response, error) {
			data, _ := io.ReadAll(r.Body)
			seenBodies = append(seenBodies, string(data))
			if bytes.Contains(data, []byte("gAAAAABr")) || bytes.Contains(data, []byte("encrypted_content")) {
				t.Errorf("upstream received foreign encrypted content: %s", data)
			}
			w := httptest.NewRecorder()
			if bytes.Contains(data, []byte(zaiCompactionPrompt)) {
				writeZAICompactionTestSSE(w, "go-compact-ok", []json.RawMessage{json.RawMessage(zaiTestSummaryMessage)})
			} else {
				writeZAITestSSE(w, "go-reply-ok", nil)
			}
			return w.Result(), nil
		}),
	}

	// WebSocket switch from ChatGPT-compacted thread.
	c := openZAITestWebSocket(t, s, nil)
	wsFrame := `{"type":"response.create","model":"kimi-k3","input":[{"type":"compaction","encrypted_content":"gAAAAABrOpenAI"},{"type":"reasoning","summary":[],"encrypted_content":"gAAAAABrReason"},{"type":"message","role":"user","content":"Rescue me"}]}`
	if err := c.WriteMessage(websocket.TextMessage, []byte(wsFrame)); err != nil {
		t.Fatal(err)
	}
	if got := readZAITestCompletion(t, c).Response.ID; got != "go-reply-ok" {
		t.Fatalf("websocket reply ID = %q, want go-reply-ok", got)
	}

	// HTTP remote compact with foreign OpenAI compaction item.
	compactBody := `{"model":"kimi-k3","stream":true,"input":[{"type":"compaction","encrypted_content":"gAAAAABrOpenAI"},{"type":"message","role":"user","content":"Keep this fact."},{"type":"compaction_trigger"}]}`
	w := httptest.NewRecorder()
	s.handleLegacyCodexResponsesRoute(w, httptest.NewRequest(http.MethodPost, "/responses", strings.NewReader(compactBody)))
	if w.Code != http.StatusOK {
		t.Fatalf("remote compact status = %d %s, want 200", w.Code, w.Body.String())
	}
	if len(seenBodies) != 2 || !strings.Contains(seenBodies[0], foreignCompactionNotice) || !strings.Contains(seenBodies[1], "Keep this fact.") {
		t.Fatalf("unexpected upstream bodies: %#v", seenBodies)
	}
}

type grokForeignTestAuthority struct {
	handler func(*http.Request) (*http.Response, error)
}

func (a grokForeignTestAuthority) Accounts(context.Context) ([]grok.Account, error) {
	return []grok.Account{{ID: "grok-1"}}, nil
}

func (a grokForeignTestAuthority) Do(_ context.Context, _ grok.AccountID, req *http.Request) (*http.Response, error) {
	if strings.HasSuffix(req.URL.Path, "/models") {
		w := httptest.NewRecorder()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"id":"grok-4.7","apiBackend":"responses","contextWindow":500000}]}`)
		return w.Result(), nil
	}
	if strings.Contains(req.URL.Path, "rate-limits") || strings.Contains(req.URL.Path, "usage") {
		w := httptest.NewRecorder()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"windows":[{"name":"5h","remaining":100,"limit":100}]}`)
		return w.Result(), nil
	}
	return a.handler(req)
}

func TestGrokStripsForeignOpenAICompactionAndReasoning(t *testing.T) {
	cat := modelregistry.NewCatalog(modelregistry.Snapshot{
		Entries: []modelregistry.Entry{{Provider: modelregistry.ProviderGrok, ID: "grok-4.7", ContextWindow: 500000}},
	})
	s := &Server{
		Config:  &Config{LocalToken: "test-token"},
		Catalog: cat,
		GrokAuthority: grokForeignTestAuthority{handler: func(r *http.Request) (*http.Response, error) {
			w := httptest.NewRecorder()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"grok-ok","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"saved"}]}]}`)
			return w.Result(), nil
		}},
	}
	body := []byte(`{"model":"grok-4.7","input":[{"type":"compaction","encrypted_content":"gAAAAABrOpenAI"},{"type":"reasoning","summary":[],"encrypted_content":"gAAAAABrReason"},{"type":"message","role":"user","content":"grok, save me!"}]}`)
	stripped, changed, err := stripForeignEncryptedHistory(body, s.grokBindings.hasOpaque)
	if err != nil || !changed {
		t.Fatalf("strip failed: changed=%t err=%v", changed, err)
	}
	if _, err := s.grokBindings.requestState(stripped, "grok-4.7"); err != nil {
		t.Fatalf("grok requestState rejected stripped foreign history: %v", err)
	}
	encoded, _, err := normaliseGrokRequest(stripped)
	if err != nil {
		t.Fatalf("normaliseGrokRequest rejected stripped foreign history: %v", err)
	}
	if bytes.Contains(encoded, []byte("gAAAAABr")) || !bytes.Contains(encoded, []byte("grok, save me!")) || !bytes.Contains(encoded, []byte(foreignCompactionNotice)) {
		t.Fatalf("unexpected encoded Grok body: %s", encoded)
	}
}
