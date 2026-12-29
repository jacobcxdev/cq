package codexdesktop

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/antigravity"
)

type steeringRuntime struct {
	geminiRuntime
	calls *atomic.Int32
}

func (r steeringRuntime) Run(ctx context.Context, binary string, req antigravity.Request, emit func(string) error) (string, error) {
	r.calls.Add(1)
	return r.geminiRuntime.Run(ctx, binary, req, emit)
}

// Exercise the native app-server, including its own turn/steer queue,
// session transcript, and command execution. Live ACP is independently opt-in.
func TestGeminiInstalledSteering(t *testing.T) {
	exe := os.Getenv("CQ_DOTS_HARNESS_INSTALLED_CODEX")
	if !filepath.IsAbs(exe) {
		t.Skip("requires the installed Codex app server")
	}
	for _, mode := range []string{"text", "delegation", "neon-delegation", "command", "live"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
			defer cancel()
			hits := atomic.Int32{}
			blocked := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.URL.Path, "responses") {
					hits.Add(1)
				}
				http.Error(w, "quota exhausted", 429)
			}))
			defer blocked.Close()
			receipt := rand.Text()
			g := testGemini(t)
			var calls atomic.Int32
			prompt := "start"
			cwd := t.TempDir()
			// A rejected command can echo its arguments. Only a successful
			// read can return this marker.
			marker := rand.Text()
			commandMode := mode == "command" || mode == "live"
			client := rand.Text()
			delegated := mode == "delegation" || mode == "neon-delegation"
			if delegated {
				receipt = desktopBlock
				if mode == "neon-delegation" {
					receipt = strings.Replace(receipt, "fixture-marker", strings.Repeat("x", 3797), 1)
				}
			}
			if commandMode {
				if err := os.WriteFile(filepath.Join(cwd, "signal.txt"), []byte(marker+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			command := "sleep 2 && cat signal.txt"
			if runtime.GOOS == "windows" {
				command = "Start-Sleep -Seconds 2; Get-Content -LiteralPath signal.txt"
			}
			g.run = func(ctx context.Context, _ string, req antigravity.Request, emit func(string) error) (string, error) {
				if calls.Add(1) != 1 || !strings.HasSuffix(req.Prompt, prompt) {
					return "", fmt.Errorf("task replayed")
				}
				if mode == "command" {
					out, err := geminiFixtureCall(ctx, req, "exec_command", map[string]any{"cmd": command, "yield_time_ms": 5000})
					if err != nil || !strings.Contains(out, marker) {
						t.Errorf("command failed %v %s", err, out)
						return "", fmt.Errorf("command failed")
					}
				} else if err := emit("before"); err != nil {
					return "", err
				}
				select {
				case s := <-req.Steer:
					return "session", emit(s.Prompt)
				case <-ctx.Done():
					return "", ctx.Err()
				}
			}
			model, effort := geminiPrefix+"gemini-4-neon", "low"
			if mode == "neon-delegation" {
				g.models = mobileModels
				model, effort = mobileNeon, "xhigh"
			}
			if mode == "live" {
				model = geminiPrefix + "gemini-helium"
				if os.Getenv("CQ_GEMINI_INSTALLED_ACCEPTANCE") != "1" {
					t.Skip("uses the signed-in Antigravity agent")
				}
				g = newGeminiDesktop()
				if g == nil || !g.enabled() {
					t.Fatal("Antigravity unavailable")
				}
				prompt = "Call the cq MCP exec_command tool exactly once with cmd set to \"" + command + "\" and yield_time_ms 5000. Reply ONLY with the command output unless I send another instruction. Never repeat the command."
				newRuntime := g.newRuntime
				g.newRuntime = func() geminiRuntime {
					return steeringRuntime{geminiRuntime: newRuntime(), calls: &calls}
				}
			}
			rpc, finish := geminiInstalledBridgeWithAgent(t, ctx, geminiCommandHome(t), exe, blocked.URL, g)
			defer finish()
			id := cloudThreadID(rpc.call("thread/start", map[string]any{"model": model, "cwd": cwd, "permissions": ":read-only", "approvalPolicy": "never"}))
			input := func(text string) any { return []map[string]string{{"type": "text", "text": text}} }
			result := cloudHarnessObject(rpc.call("turn/start", map[string]any{"threadId": id, "input": input(prompt), "effort": effort}))
			turn := cloudHarnessString(cloudHarnessObject(result["turn"]), "id")
			steered := false
			var output strings.Builder
			var commands int
			for {
				ev := rpc.next()
				params := cloudHarnessObject(ev.Params)
				kind := cloudHarnessString(cloudHarnessObject(params["item"]), "type")
				if ev.Method == "item/started" && kind == "commandExecution" {
					commands++
				}
				if !steered && ((!commandMode && ev.Method == "item/agentMessage/delta") || (commandMode && commands == 1)) {
					steered = true
					text := receipt
					if mode == "live" {
						text = "Change of plan. Do not run any further commands. Reply only with this exact value: " + receipt
					}
					if delegated {
						tool := map[string]any{"name": "send_message_to_thread", "namespace": "codex_app", "output": receipt, "retain": true}
						if mode == "neon-delegation" {
							tool["kind"] = "delegation"
						}
						reply := cloudHarnessObject(rpc.call("turn/start", map[string]any{"threadId": id, "input": []any{}, "toolOutput": tool, "clientUserMessageId": client}))
						if cloudHarnessString(cloudHarnessObject(reply["turn"]), "id") != turn {
							t.Fatal("second start did not join the active turn")
						}
						continue
					}
					reply := cloudHarnessObject(rpc.call("turn/steer", map[string]any{"threadId": id, "expectedTurnId": turn, "input": input(text), "clientUserMessageId": client}))
					if cloudHarnessString(reply, "turnId") != turn {
						t.Fatal("wrong steer acknowledgement")
					}
					continue
				}
				if ev.Method == "item/agentMessage/delta" && steered {
					output.WriteString(cloudHarnessString(params, "delta"))
				}
				if ev.Method != "turn/completed" {
					continue
				}
				status := cloudHarnessString(cloudHarnessObject(params["turn"]), "status")
				if !steered || status != "completed" || strings.TrimSpace(output.String()) != receipt || calls.Load() != 1 || hits.Load() != 0 || (commandMode && commands != 1) {
					t.Fatalf("steered=%v status=%s output=%q commands=%d ACP runs=%d OpenAI=%d", steered, status, output.String(), commands, calls.Load(), hits.Load())
				}
				break
			}
			var history struct {
				Thread struct {
					Turns []struct {
						Items []struct {
							Type, ClientID string
							Content        []struct{ Text string }
						}
					}
				}
			}
			if json.Unmarshal(rpc.call("thread/read", map[string]any{"threadId": id, "includeTurns": true}), &history) != nil || len(history.Thread.Turns) != 1 {
				t.Fatal("turn count mismatch")
			}
			var users int
			for _, item := range history.Thread.Turns[0].Items {
				if item.Type == "userMessage" {
					users++
					if delegated && users == 2 && (item.ClientID != client || len(item.Content) != 1 || item.Content[0].Text != receipt) {
						t.Fatal("lost delegated input or client ID")
					}
				}
			}
			if users != 2 {
				t.Fatalf("wrong user message count %d", users)
			}
			t.Logf("1 turn, %d user messages, %d commands, %d ACP runs, %d OpenAI calls", users, commands, calls.Load(), hits.Load())
		})
	}
}
