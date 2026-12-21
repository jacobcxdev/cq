package codexdesktop

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

func TestGeminiSensitiveOrdinaryTasks(t *testing.T) {
	for _, message := range []string{
		"Cookie: change the banner colour",
		"Authorization: review the guide", "Token = punctuation in the grammar", "Secret: optional area in the game",
		"Please update the cookie banner layout", "Please revise the authorization guide", "PC-TASK-continue-913",
		"password", "access_token", "Review OAuth, passphrase, API key and private key documentation",
		"Discuss the credential manager, bearer token, secret sharing and keychain status",
	} {
		t.Run(message, func(t *testing.T) {
			block := strings.Replace(historyDelegation, "echo example", message, 1)
			h := historyHarness(t, func(cloudMessage) json.RawMessage {
				item := map[string]string{"type": "functionCallOutput", "namespace": "codex_app", "name": "send_message_to_thread", "output": block}
				return cloudHarnessRaw(map[string]any{"data": []any{map[string]any{"id": "past", "items": []any{item}}}})
			})
			if history, err := geminiHistory(t.Context(), h, "chat", ""); err != nil || strings.Count(history, message) != 1 {
				t.Error("lost a public task in quoted history")
			}
			entry := geminiHostEntry{namespace: "codex_app", Tool: "send_message_to_thread", InputSchema: json.RawMessage(`{"type":"object"}`)}
			reply, err := entry.invoke(t.Context(), cloudHarnessRaw(map[string]string{"prompt": message}), func(context.Context, string, string, json.RawMessage) (string, error) {
				return message, nil
			})
			if err != nil || reply != message {
				t.Error("withheld a public mailbox request or reply")
			}
			checkpoint := geminiCheckpoint{Goal: "finish", State: "ready", Next: "continue", Facts: []string{message}}
			if _, err := checkpointFacts(string(cloudHarnessRaw(checkpoint))); err != nil || !publicActivity(message) {
				t.Error("rejected a public checkpoint or activity")
			}
			task := &geminiDisplayTask{ctx: t.Context(), deltas: make(chan geminiDelta, 1)}
			if _, err := task.progressTools(nil)[0].Call(t.Context(), cloudHarnessRaw(map[string]string{"message": message})); err != nil || len(task.deltas) != 1 {
				t.Error("lost a public progress update")
			}
			settings := geminiContextSettings{skillChars: 4096, descriptions: true}
			skill := geminiSkill{Enabled: true, Name: "PC-TASK-continue-913", Path: filepath.Join(t.TempDir(), "SKILL.md"), Description: message}
			if index := settings.skillIndex([]geminiSkill{skill}); !strings.Contains(index, `"`+message+`"`) {
				t.Error("lost a public skill name or description")
			}
		})
	}
}

func TestGeminiSensitiveWordsInTools(t *testing.T) {
	const schema = `{"type":"object","required":["cookieBanner"],"properties":{"cookieBanner":{"type":"string"},"passwordHint":{"type":"string"},"nextToken":{"type":"string"}}}`
	offer := geminiOffer{Type: "function", Name: "review_credential_docs", Parameters: json.RawMessage(schema)}
	tools := geminiHostTools([]geminiOffer{offer}, func(_ context.Context, _, name string, raw json.RawMessage) (string, error) {
		if name != offer.Name || string(raw) != `{"cookieBanner":"access_token","nextToken":"page2"}` {
			t.Fatal("changed the tool or its arguments")
		}
		return `{"label":"password","next_page_token":"page3"}`, nil
	}, nil)
	if len(tools) != 2 || !strings.Contains(tools[0].Description, offer.Name) {
		t.Fatal("ordinary tool missing from inventory")
	}
	reply, err := tools[1].Call(t.Context(), json.RawMessage(`{"server":"codex","tool":"review_credential_docs","arguments":{"cookieBanner":"access_token","nextToken":"page2"}}`))
	if err != nil || reply != `{"label":"password","next_page_token":"page3"}` {
		t.Fatal("ordinary tool result unavailable", err)
	}
}
