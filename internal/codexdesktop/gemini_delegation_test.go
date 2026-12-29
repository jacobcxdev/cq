package codexdesktop

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/antigravity"
)

func TestGeminiInstalledIncomingDelegation(t *testing.T) {
	exe := os.Getenv("CQ_DOTS_HARNESS_INSTALLED_CODEX")
	if !filepath.IsAbs(exe) {
		t.Skip("requires installed Codex")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	g := testGemini(t)
	g.models = func(context.Context, string, string) ([]antigravity.Model, error) {
		return []antigravity.Model{{ID: "gemini-helium-low", Name: "Gemini Helium (Low)"}}, nil
	}
	g.run = func(ctx context.Context, _ string, req antigravity.Request, emit func(string) error) (string, error) {
		if strings.Count(req.Prompt, desktopBlock) != 1 || strings.Contains(req.Prompt, "Delegated task from another chat") || strings.Contains(req.Prompt, "unrelated-data") {
			return "", errors.New("missing or unrelated delegated content")
		}
		return "session", emit("received")
	}
	home := t.TempDir()
	const endpoint = "http://127.0.0.1:1"
	rpc, finish := geminiInstalledBridgeWithAgent(t, ctx, home, exe, endpoint, g)
	defer func() { finish() }()
	thread := cloudThreadID(rpc.call("thread/start", map[string]any{"model": geminiPrefix + "gemini-helium", "cwd": t.TempDir(), "permissions": ":read-only", "approvalPolicy": "never"}))
	var clients []string
	for _, name := range []string{"create_thread", "send_message_to_thread"} {
		tool := map[string]any{"name": name, "namespace": "codex_app", "output": desktopBlock, "retain": true}
		if name == "send_message_to_thread" {
			tool["kind"] = "delegation"
		}
		client := "client-" + name
		rpc.call("turn/start", map[string]any{"clientUserMessageId": client, "threadId": thread, "input": []any{}, "toolOutput": tool, "effort": "low"})
		var output strings.Builder
		for {
			ev := rpc.next()
			if ev.Method == "item/agentMessage/delta" {
				output.WriteString(cloudHarnessString(cloudHarnessObject(ev.Params), "delta"))
			}
			if ev.Method == "turn/completed" {
				break
			}
		}
		if output.String() != "received" {
			t.Fatalf("%s did not reach the agent", name)
		}
		clients = append(clients, client)
		checkDelegationReceipts(t, rpc, thread, clients)
	}

	// A lost response can leave the sender waiting through a recipient restart.
	// Identical messages must still have two distinct, recoverable receipts.
	finish()
	finish = func() {}
	reopened := testGemini(t)
	reopened.models = g.models
	reopened.run = func(context.Context, string, antigravity.Request, func(string) error) (string, error) {
		t.Error("replayed a delivery on resume")
		return "", errors.New("unexpected dispatch")
	}
	rpc, finish = geminiInstalledBridgeWithAgent(t, ctx, home, exe, endpoint, reopened)
	rpc.call("thread/resume", map[string]string{"threadId": thread})
	checkDelegationReceipts(t, rpc, thread, clients)
}

func checkDelegationReceipts(t *testing.T, rpc *harnessInstalledRPC, thread string, clients []string) {
	t.Helper()
	list := rpc.call("thread/turns/list", map[string]any{"threadId": thread, "sortDirection": "asc", "limit": len(clients) + 1, "itemsView": "full", "deferImages": true})
	var page struct {
		Data []struct{ Items []cloudMessage }
	}
	if err := json.Unmarshal(list, &page); err != nil || len(page.Data) != len(clients) {
		t.Fatalf("got %d saved turns, want %d (decode error %v)", len(page.Data), len(clients), err)
	}
	for i, client := range clients {
		matched := 0
		for _, item := range page.Data[i].Items {
			if cloudHarnessString(item, "type") == "functionCallOutput" {
				t.Error("delegation also saved as a result")
			}
			if cloudHarnessString(item, "type") != "userMessage" {
				continue
			}
			var parts []struct{ Type, Text string }
			if cloudHarnessString(item, "clientId") != client || json.Unmarshal(item["content"], &parts) != nil || len(parts) != 1 || parts[0].Type != "text" || parts[0].Text != desktopBlock {
				t.Fatal("lost delegation content or confirmation identity")
			}
			matched++
		}
		if matched != 1 {
			t.Fatalf("got %d acknowledged messages, want one", matched)
		}
	}
}

func TestGeminiDelegationRejectsUnrelatedOutputs(t *testing.T) {
	for _, data := range []string{`{"name":"create_thread","namespace":"other","output":"unrelated-data"}`, `{"name":"arbitrary","namespace":"codex_app","output":"unrelated-data"}`, `{"name":"send_message_to_thread","namespace":"codex_app","output":[]}`, `{"name":"send_message_to_thread","namespace":"codex_app","output":"  "}`} {
		params := cloudMessage{"input": json.RawMessage("[]"), "toolOutput": json.RawMessage(data)}
		if _, err := geminiTurnInput(params); err == nil {
			t.Fatal("accepted unrelated or missing assignment")
		}
	}
}

// Current deliveries are converted before model selection. A tagged output
// reaching the legacy input path failed that check.
func TestGeminiRejectedDeliveryIsNotLegacyInput(t *testing.T) {
	for _, kind := range []any{"delegation", "other", nil} {
		params := desktopDelivery()
		tool := cloudHarnessObject(params["toolOutput"])
		tool["kind"] = cloudHarnessRaw(kind)
		if kind == "delegation" {
			tool["output"] = cloudHarnessRaw("missing envelope")
		}
		params["toolOutput"] = cloudHarnessRaw(tool)
		if desktopDelegationInput(params) {
			t.Fatal("converted invalid delivery")
		}
		if _, err := geminiTurnInput(params); err == nil {
			t.Fatalf("accepted rejected delivery as legacy input for kind %v", kind)
		}
	}
}
