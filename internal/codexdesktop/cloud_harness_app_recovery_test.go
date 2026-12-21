package codexdesktop

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCloudHarnessAppToolRecovery(t *testing.T) {
	for _, scenario := range []string{"timeout", "other", "auth", "disabled", "connected", "pending", "active", "queued", "turn/start", "thread/queue/add", "thread/queue/start", "thread/compact/start"} {
		t.Run(scenario, func(t *testing.T) {
			thread := &cloudHarnessThread{
				id: "chat", boundModel: geminiAstra, selectedModel: geminiAstra, model: geminiAstra,
				owned: true, subscriptions: map[string]bool{"stdio": true},
				settings: cloudHarnessObject([]byte(`{"modelProvider":"openai","permissions":":read-only","approvalPolicy":"never"}`)),
				baseline: cloudHarnessObject([]byte(`{"disabledPluginIds":["other"]}`)),
			}
			h := &cloudHarness{b: &cloudBridge{ctx: t.Context()}, threads: map[string]*cloudHarnessThread{"chat": thread},
				requests: make(map[string]cloudHarnessRequest), calls: make(map[string]chan cloudMessage), prefix: "cq-harness/app/"}
			failure := map[string]string{"threadId": "chat", "name": "codex_app", "status": "failed", "error": "MCP client for codex_app timed out after 10 seconds"}
			switch scenario {
			case "other":
				failure["name"] = "other"
			case "auth":
				failure["failureReason"] = "reauthenticationRequired"
			case "pending":
				thread.pendingTurns = 1
			case "active":
				cloudHarnessTurnStarted(thread, "turn")
			}
			notify := func() {
				if h.observe(cloudHarnessRaw(map[string]any{"method": "mcpServer/startupStatus/updated", "params": failure})) {
					t.Fatal("swallowed the native startup notification")
				}
			}
			probes, resumes := 0, 0
			h.b.local = &cloudLocal{input: cloudTestWriter{write: func(raw []byte) (int, error) {
				request := cloudHarnessObject(raw)
				params := cloudHarnessObject(request["params"])
				if cloudThreadID(request["params"]) != "chat" {
					t.Fatal("touched another thread")
				}
				result := map[string]any{}
				switch request.method() {
				case "mcpServerStatus/list":
					probes++
					if cloudHarnessString(params, "serverName") != "codex_app" {
						t.Fatal("broad discovery")
					}
					status := "failed"
					if scenario == "disabled" || scenario == "connected" {
						status = scenario
					}
					result["data"] = []map[string]string{{"name": "codex_app", "runtimeStatus": status}}
					result["nextCursor"] = nil
					if cloudHarnessSubmission(scenario) {
						// A user submission wins the race with the status lookup.
						submit := cloudHarnessRaw(map[string]any{"id": 31, "method": scenario, "params": map[string]string{"threadId": "chat"}})
						if got, err := h.prepare(cloudHarnessObject(submit), submit); err != nil || string(got) != string(submit) || thread.pendingTurns != 1 {
							t.Fatal("blocked, changed, or lost a new submission")
						}
					}
				case "thread/queue/list":
					result["data"], result["nextCursor"] = []string{}, nil
					if scenario == "queued" {
						result["data"] = []string{"queued"}
					}
				case "thread/read":
					result["thread"] = map[string]any{"id": "chat", "modelProvider": "openai", "status": map[string]string{"type": "idle"}}
				case "thread/unsubscribe":
					if scenario != "timeout" || !h.observe([]byte(`{"method":"thread/closed","params":{"threadId":"chat"}}`)) {
						t.Fatal("unexpected detach or leaked internal close")
					}
					result["status"] = "unsubscribed"
				case "thread/resume", "thread/settings/update":
					if cloudHarnessString(params, "permissions") != ":read-only" || cloudHarnessString(params, "approvalPolicy") != "never" || string(params["disabledPluginIds"]) != `["other"]` {
						t.Fatal("changed authority or plugin exclusions")
					}
					if request.method() == "thread/resume" {
						resumes++
						result["thread"], result["modelProvider"], result["model"] = map[string]string{"id": "chat"}, "openai", geminiAstra
					}
				default:
					t.Fatalf("unexpected request %s", request.method())
				}
				h.observe(cloudHarnessRaw(map[string]any{"id": request["id"], "result": result}))
				return len(raw), nil
			}}}
			notify()
			h.recoverAppTools("chat")
			switch scenario {
			case "timeout":
				notify()
				h.recoverAppTools("chat")
				if probes != 1 || resumes != 1 {
					t.Fatal("did not bound recovery to one attempt")
				}
			case "auth", "other", "pending", "active":
				if probes != 0 {
					t.Fatal("unrelated or busy chat probed")
				}
			default:
				if probes != 1 || resumes != 0 {
					t.Fatal("invalid recovery on a stale result")
				}
			}
		})
	}
}

// The real server retains a failed MCP connection across a warm resume.
// Exercise cold recovery without model traffic or a user profile.
func TestCloudHarnessInstalledAppToolRecovery(t *testing.T) {
	exe := os.Getenv("CQ_DOTS_HARNESS_INSTALLED_CODEX")
	if !filepath.IsAbs(exe) {
		t.Skip("requires installed Codex")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	home, cwd := t.TempDir(), t.TempDir()
	delay := filepath.Join(home, "delay")
	config := fmt.Sprintf(`[mcp_servers.codex_app]
command = %q
args = ["harness-mcp-fixture"]
startup_timeout_sec = 1
[mcp_servers.codex_app.env]
CQ_HARNESS_INSTALLED_MCP_HELPER = "1"
CQ_HARNESS_INSTALLED_MCP_DELAY = %q
`, os.Args[0], delay)
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	bridge := func() (*harnessInstalledRPC, func()) {
		g := testGemini(t)
		g.binary = ""
		return geminiInstalledBridgeWithAgent(t, ctx, home, exe, "http://127.0.0.1:1", g)
	}
	var id string
	func() {
		rpc, finish := bridge()
		defer finish()
		id = cloudThreadID(rpc.call("thread/start", map[string]any{"model": geminiAstra, "cwd": cwd, "permissions": ":read-only", "approvalPolicy": "never"}))
		rpc.call("thread/read", map[string]any{"threadId": id, "includeTurns": true})
	}()
	if err := os.WriteFile(delay, nil, 0600); err != nil {
		t.Fatal(err)
	}
	rpc, finish := bridge()
	defer finish()
	rpc.call("thread/resume", map[string]any{"threadId": id, "permissions": ":read-only", "approvalPolicy": "never"})
	failed := false
	for {
		event := rpc.next()
		if cloudThreadID(event.Params) != id {
			continue
		}
		switch event.Method {
		case "turn/started", "thread/closed":
			t.Fatalf("unexpected %s", event.Method)
		case "mcpServer/startupStatus/updated":
			params := cloudHarnessObject(event.Params)
			if cloudHarnessString(params, "name") != "codex_app" {
				continue
			}
			switch cloudHarnessString(params, "status") {
			case "failed":
				if failed {
					t.Fatal("recovery attempt failed")
				}
				failed = true
				if err := os.Remove(delay); err != nil {
					t.Fatal(err)
				}
			case "ready":
				if !failed {
					t.Fatal("fixture did not time out")
				}
				var status struct {
					Data []struct {
						RuntimeStatus string
						Tools         map[string]json.RawMessage
					}
				}
				result := rpc.call("mcpServerStatus/list", map[string]any{"threadId": id, "serverName": "codex_app", "detail": "toolsAndAuthOnly"})
				if json.Unmarshal(result, &status) != nil || len(status.Data) != 1 || status.Data[0].RuntimeStatus != "connected" || status.Data[0].Tools["probe_marker_tool"] == nil {
					t.Fatal("recovered chat missing fixture tool")
				}
				return
			}
		}
	}
}
