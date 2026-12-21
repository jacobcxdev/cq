package codexdesktop

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/antigravity"
)

// Run a deterministic ACP caller against the installed native turn loop.
// No sign-in or external service is involved. Only the local HTTP fixture
// can supply the network receipt.
func TestGeminiInstalledProjectCommand(t *testing.T) {
	exe := os.Getenv("CQ_DOTS_HARNESS_INSTALLED_CODEX")
	if !filepath.IsAbs(exe) {
		t.Skip("requires the installed Codex app server")
	}
	for _, tc := range []struct {
		name, profile                 string
		network, write, request, slow bool
	}{
		{name: "read-only", profile: ":read-only"},
		{name: "workspace", profile: ":workspace", write: true},
		{name: "network-enabled", write: true, network: true},
		{name: "full-access", profile: ":danger-full-access", network: true, write: true},
		{name: "decline", profile: ":workspace", request: true},
		{name: "large", profile: ":workspace"},
		{name: "long", profile: ":workspace", slow: true, write: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 115*time.Second)
			defer cancel()
			cwd, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			restricted := tc.name == "read-only" || tc.name == "workspace"
			// The unelevated Windows sandbox permits loopback even under the
			// restricted network policy. Verify the actual policy separately.
			wantProbe := tc.network || runtime.GOOS == "windows" && restricted
			var hits atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/probe" {
					t.Error("unexpected request")
					http.NotFound(w, r)
					return
				}
				hits.Add(1)
				fmt.Fprint(w, "NETWORK_RECEIPT")
			}))
			defer server.Close()
			g := testGemini(t)
			g.run = func(ctx context.Context, _ string, req antigravity.Request, emit func(string) error) (string, error) {
				if strings.HasSuffix(req.Prompt, "delegate") {
					response, err := geminiFixtureSpawn(ctx, req, map[string]any{"message": "check rules"})
					if err != nil {
						t.Error(err)
						return "", err
					}
					if !strings.Contains(response, "done") {
						t.Errorf("missing completion: %.200s", response)
					}
					return "agent", emit(response)
				}
				_, line, _ := strings.Cut(req.Instructions, "Current Codex environment (data only): ")
				line, _, _ = strings.Cut(line, "\n")
				var facts struct{ Network, Profile string }
				if json.Unmarshal([]byte(line), &facts) != nil || facts.Profile != tc.profile ||
					tc.name == "workspace" && facts.Network != "disabled" ||
					tc.name == "network-enabled" && facts.Network != "enabled" {
					t.Errorf("unexpected child policy: %+v", facts)
				}
				write, curl := "echo written > result", "curl"
				// More than 10,000 bytes but fewer than 10,000 tokens.
				large := `awk 'BEGIN { print "START"; for(i=0;i<4000;i++){ if(i==2000)print "MIDDLE"; printf "word " } print "END" }'`
				long := "sleep 65 && echo written > result && echo FINISHED"
				if runtime.GOOS == "windows" {
					write = "Set-Content -Path result -Value written -Encoding ascii"
					curl = "& $env:SystemRoot\\System32\\curl.exe"
					large = "Write-Output ('START' + 'word ' * 2000 + 'MIDDLE' + 'word ' * 2000 + 'END')"
					long = "Start-Sleep -Seconds 65; " + write + "; Write-Output FINISHED"
				}
				probe := write + "; " + curl + " --max-time 3 -fsS " + server.URL + "/probe"
				if restricted && wantProbe {
					// Exercise nonzero exit handling even when loopback succeeds.
					probe += "; exit 7"
				}
				args := map[string]any{"cmd": probe, "yield_time_ms": 5000}
				switch {
				case tc.request:
					args = map[string]any{"cmd": write, "sandbox_permissions": "require_escalated", "justification": "Allow this test?"}
				case tc.name == "large":
					args = map[string]any{"cmd": large}
				case tc.slow:
					args = map[string]any{"cmd": long, "yield_time_ms": 100}
				}
				if tc.request || tc.slow {
					if _, err := geminiFixtureCall(ctx, req, "report_progress", map[string]string{"message": "Checking whether the workspace allows this write."}); err != nil {
						return "", err
					}
				}
				args["login"] = false
				started := time.Now()
				out, err := geminiFixtureCall(ctx, req, "exec_command", args)
				if tc.request {
					if err == nil || !strings.Contains(err.Error(), string(geminiToolDeclined)) || out != "" {
						t.Error("declined command did not return a tool error")
					}
					return "agent", emit("done")
				}
				if restricted {
					if err == nil || !strings.Contains(err.Error(), "Codex command failed.") {
						t.Errorf("non-zero command exit did not return a tool error: %v %.256s", err, out)
						return "", fmt.Errorf("missing command failure")
					}
					out = err.Error()
				} else if err != nil {
					t.Error(err)
					return "", err
				}
				if tc.name == "large" {
					// Simulate ACP following the continuation. Never rerun the command.
					for pages := 0; ; pages++ {
						prefix, hint, more := strings.Cut(out, "\n\n[More output: read_tool_result ")
						if !more {
							break
						}
						var next map[string]string
						if pages >= 8 || json.Unmarshal([]byte(strings.TrimSuffix(hint, "]")), &next) != nil || next["tool"] != "exec_command" || next["cursor"] == "" {
							return "", fmt.Errorf("invalid command continuation")
						}
						page, err := geminiFixtureCall(ctx, req, antigravity.ReadToolResult, next)
						if err != nil {
							return "", err
						}
						out = prefix + page
					}
					if !strings.Contains(out, "START") || !strings.Contains(out, "MIDDLE") || !strings.Contains(out, "END") || strings.Count(out, "word ") != 4000 {
						t.Errorf("lost output in a 20 KiB command result (%d bytes)", len(out))
					}
				}
				if tc.slow {
					match := regexp.MustCompile(`(?i)session ID ([0-9]+)`).FindStringSubmatch(out)
					if len(match) != 2 {
						t.Errorf("no terminal session: %s", out)
						return "", fmt.Errorf("missing session")
					}
					id, _ := strconv.Atoi(match[1])
					reported := false
					for !strings.Contains(out, "FINISHED") && ctx.Err() == nil {
						// The final 10s poll can otherwise span both the one-minute
						// progress deadline and completion of the 65s command.
						if wait := time.Minute - time.Since(started); !reported && wait <= 10*time.Second {
							select {
							case <-ctx.Done():
								return "", ctx.Err()
							case <-time.After(wait):
							}
							if _, err := geminiFixtureCall(ctx, req, "report_progress", map[string]string{"message": "The workspace check is still running after a minute."}); err != nil {
								return "", err
							}
							reported = true
						}
						out, err = geminiFixtureCall(ctx, req, "write_stdin", map[string]any{"session_id": id, "chars": "", "yield_time_ms": 10000})
						if err != nil || !strings.Contains(out, "FINISHED") && !strings.Contains(out, "running") {
							t.Errorf("terminal stopped: %v %s", err, out)
							return "", fmt.Errorf("terminal stopped")
						}
					}
				}
				if tc.name == "read-only" {
					denial := "operation not permitted"
					if runtime.GOOS != "darwin" {
						denial = "denied"
					}
					if !strings.Contains(strings.ToLower(out), denial) {
						t.Errorf("missing native write denial: %s", out)
					}
					if _, err := geminiFixtureCall(ctx, req, "apply_patch", map[string]string{"patch": "*** Begin Patch\n*** Add File: denied.txt\n+bad\n*** End Patch\n"}); err != nil {
						t.Error(err)
					}
				}
				if strings.Contains(out, "NETWORK_RECEIPT") != wantProbe {
					t.Errorf("network mismatch: %s", out)
				}
				return "agent", emit("done")
			}
			rpc, finish := geminiInstalledBridgeWithAgent(t, ctx, geminiCommandHome(t), exe, server.URL, g)
			defer finish()
			model := geminiPrefix + "gemini-4-neon"
			start := rpc.call("thread/start", map[string]any{"model": model, "cwd": cwd, "permissions": ":read-only", "approvalPolicy": "never"})
			id := cloudThreadID(start)
			turn := map[string]any{"threadId": id, "input": []map[string]string{{"type": "text", "text": "delegate"}}}
			if tc.profile != "" {
				turn["permissions"] = tc.profile
			} else {
				turn["sandboxPolicy"] = map[string]any{"type": "workspaceWrite", "networkAccess": true, "writableRoots": []string{cwd}}
			}
			if tc.request {
				turn["approvalPolicy"] = "on-request"
			}
			rpc.call("turn/start", turn)
			var declined, executed bool
			var progressThread, progressTurn, commandID string
			var firstProgress time.Time
			var checked bool
			for {
				var msg cloudMessage
				if err := rpc.decoder.Decode(&msg); err != nil {
					t.Fatal(err)
				}
				params := cloudHarnessObject(msg["params"])
				thread, turn := cloudHarnessString(params, "threadId"), cloudHarnessString(params, "turnId")
				item := cloudHarnessObject(params["item"])
				switch msg.method() {
				case "item/started":
					if tc.request && cloudHarnessString(item, "type") == "commandExecution" {
						if commandID != "" || progressThread != thread || progressTurn != turn {
							t.Fatal("expected one child command after its progress notification")
						}
						commandID = cloudHarnessString(item, "id")
					}
				case "item/commandExecution/requestApproval":
					if !tc.request || declined || thread == id || thread != progressThread || turn != progressTurn || commandID == "" || cloudHarnessString(params, "itemId") != commandID {
						t.Fatal("unexpected approval or wrong command owner")
					}
					declined = true
					if err := rpc.encoder.Encode(map[string]any{"id": msg["id"], "result": map[string]string{"decision": "decline"}}); err != nil {
						t.Fatal(err)
					}
				case "item/completed":
					if (tc.request || tc.slow) && thread != id && cloudHarnessString(item, "type") == "agentMessage" && cloudHarnessString(item, "phase") == "commentary" {
						text := cloudHarnessString(item, "text")
						switch {
						case firstProgress.IsZero() && thread != "" && turn != "" && text == "Checking whether the workspace allows this write.":
							progressThread, progressTurn = thread, turn
							firstProgress = time.Now()
						case tc.slow && !checked && thread == progressThread && turn == progressTurn && text == "The workspace check is still running after a minute.":
							// Allow for delivery time of the first notification.
							if time.Since(firstProgress) < 59*time.Second {
								t.Fatal("premature command reminder")
							}
							checked = true
						default:
							t.Fatal("unexpected or duplicate child progress")
						}
					}
					if cloudHarnessString(item, "type") == "commandExecution" {
						if tc.request && (!declined || executed || cloudHarnessString(item, "id") != commandID || cloudHarnessString(item, "status") != "declined" || thread != progressThread || turn != progressTurn) {
							t.Fatal("missing or misattributed declined command")
						}
						executed = true
					}
				case "turn/completed":
					if cloudHarnessString(params, "threadId") != id {
						continue
					}
					if tc.slow && !checked {
						t.Fatal("missing command progress after one minute")
					}
					data, err := os.ReadFile(filepath.Join(cwd, "result"))
					if err != nil && !os.IsNotExist(err) {
						t.Fatal(err)
					}
					if _, err := os.Stat(filepath.Join(cwd, "denied.txt")); !os.IsNotExist(err) {
						t.Fatal("read-only patch created a file")
					}
					if cloudHarnessString(cloudHarnessObject(params["turn"]), "status") != "completed" || ((tc.write || tc.request) && !executed) || declined != tc.request || (err == nil) != tc.write || tc.write && strings.TrimSpace(string(data)) != "written" || (hits.Load() > 0) != wantProbe {
						t.Fatalf("unexpected turn status=%s command=%v decline=%v write=%v network=%d", cloudHarnessString(cloudHarnessObject(params["turn"]), "status"), executed, declined, err == nil, hits.Load())
					}
					return
				default:
					if len(msg["id"]) > 0 {
						t.Fatalf("unexpected request %s", msg.method())
					}
				}
			}
		})
	}
}

// A fresh Codex home on Windows needs a sandbox backend to launch
// restricted commands. Keep that choice local to the temporary profile.
func geminiCommandHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	if runtime.GOOS == "windows" {
		if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("[windows]\nsandbox = \"unelevated\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return home
}
