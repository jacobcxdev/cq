package codexdesktop

import (
	"bytes"
	"encoding/json"
	"testing"
)

const desktopBlock = "<codex_delegation>\n  <source_thread_id>00000000-0000-7000-8000-000000000002</source_thread_id>\n  <input>fixture-marker &amp; ✓</input>\n</codex_delegation>"

func desktopDelivery() cloudMessage {
	return cloudHarnessObject(cloudHarnessRaw(map[string]any{
		"threadId": "chat", "clientUserMessageId": "origin", "input": []any{}, "approvalPolicy": "never", "permissions": ":read-only",
		"toolOutput": map[string]any{"namespace": "codex_app", "name": "send_message_to_thread", "retain": true, "output": desktopBlock},
	}))
}

func TestDesktopDelegationRetainedOnly(t *testing.T) {
	for name, change := range map[string]func(cloudMessage, cloudMessage){
		"other kind":   func(_, tool cloudMessage) { tool["kind"] = cloudHarnessRaw("other") },
		"empty kind":   func(_, tool cloudMessage) { tool["kind"] = cloudHarnessRaw("") },
		"null kind":    func(_, tool cloudMessage) { tool["kind"] = cloudHarnessRaw(nil) },
		"invalid kind": func(_, tool cloudMessage) { tool["kind"] = cloudHarnessRaw(true) },
		"paired":       func(_, tool cloudMessage) { tool["callId"] = cloudHarnessRaw("paired") },
		"unrelated":    func(_, tool cloudMessage) { tool["name"] = cloudHarnessRaw("read_thread") },
		"unknown":      func(_, tool cloudMessage) { tool["namespace"] = cloudHarnessRaw("other") },
		"malformed":    func(_, tool cloudMessage) { tool["output"] = cloudHarnessRaw("check this") },
		"temporary":    func(_, tool cloudMessage) { tool["retain"] = cloudHarnessRaw(false) },
		"unspecified":  func(_, tool cloudMessage) { delete(tool, "retain") },
		"missing":      func(p, _ cloudMessage) { delete(p, "input") },
		"mixed": func(p, _ cloudMessage) {
			p["input"] = cloudHarnessRaw([]any{map[string]string{"type": "text", "text": desktopBlock}})
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := desktopDelivery()
			tool := cloudHarnessObject(p["toolOutput"])
			change(p, tool)
			p["toolOutput"] = cloudHarnessRaw(tool)
			original := cloudHarnessRaw(p)
			if desktopDelegationInput(p) || !bytes.Equal(original, cloudHarnessRaw(p)) {
				t.Fatal("changed non-delivery")
			}
		})
	}
}

func TestDesktopDelegationGatewayReplay(t *testing.T) {
	f := newCloudGatewayFixture(t)
	native, backend := f.connect(t)
	f.subscribe(t, native, backend, "chat")
	delivery := desktopDelivery()
	tool := cloudHarnessObject(delivery["toolOutput"])
	tool["kind"] = cloudHarnessRaw("delegation")
	delivery["toolOutput"] = cloudHarnessRaw(tool)
	raw := cloudHarnessRaw(map[string]any{"type": "client_message", "client_id": "background", "stream_id": "shared", "seq_id": 7, "message": map[string]any{"id": "send", "method": "turn/start", "params": delivery}})
	var first []byte
	for range 2 {
		cloudGatewaySend(t, backend, raw)
		got := cloudGatewayRead(t, native)
		if first != nil && !bytes.Equal(first, got) {
			t.Fatal("replayed delivery changed")
		}
		first = got
		rpc := cloudHarnessObject(cloudHarnessObject(got)["message"])
		params := cloudHarnessObject(rpc["params"])
		var input []struct{ Type, Text string }
		if cloudHarnessString(rpc, "id") != "send" || params["toolOutput"] != nil || json.Unmarshal(params["input"], &input) != nil || len(input) != 1 || input[0].Type != "text" || input[0].Text != desktopBlock {
			t.Fatal("wrong remote message")
		}
		for _, field := range []string{"threadId", "clientUserMessageId", "approvalPolicy", "permissions"} {
			if !bytes.Equal(params[field], delivery[field]) {
				t.Fatalf("changed %s", field)
			}
		}
		if desktopDelegationInput(params) {
			t.Fatal("already delivered")
		}
	}
	f.harness.mu.Lock()
	defer f.harness.mu.Unlock()
	if f.harness.threads["chat"].pendingTurns != 1 {
		t.Fatal("registered turn twice")
	}
}
