package codexdesktop

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/antigravity"
	"github.com/jacobcxdev/cq/internal/proxy"
)

// Both forms of Codex compaction must advance the ACP session, survive a
// bridge restart, and stay on the selected provider even without OpenAI quota.
func TestGeminiInstalledCompaction(t *testing.T) {
	exe := os.Getenv("CQ_DOTS_HARNESS_INSTALLED_CODEX")
	if !filepath.IsAbs(exe) {
		t.Skip("requires installed Codex")
	}
	const model = "cq-agy-gemini-helium"
	for _, tc := range []struct {
		name, origin string
		auto         bool
	}{{model, model, false}, {"gpt-6.3-astra", "gpt-6.3-astra", false}, {"automatic", model, true}} {
		t.Run(tc.name, func(t *testing.T) {
			origin := tc.origin
			live := os.Getenv("CQ_GEMINI_INSTALLED_ACCEPTANCE") == "1" && origin == model
			home, cwd := t.TempDir(), t.TempDir()
			if tc.auto {
				if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("model_auto_compact_token_limit = 8000\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(t.Context(), 180*time.Second)
			defer cancel()
			cfg := &proxy.Config{LocalToken: rand.Text()}
			var outbound atomic.Pointer[geminiOutboundFixture]
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if fixture := outbound.Load(); fixture != nil && r.URL.Path == "/responses" {
					if r.Method == http.MethodGet {
						w.WriteHeader(http.StatusUpgradeRequired)
						return
					}
					fixture.handler.ServeHTTP(w, r)
					return
				}
				if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/responses") {
					t.Error("Gemini request reached OpenAI")
				}
				http.Error(w, "quota exhausted", 429)
			}))
			defer upstream.Close()
			marker := rand.Text()
			rule, tool, steer, revised := rand.Text(), rand.Text(), rand.Text(), rand.Text()
			facts := []string{marker, rule, tool, steer}
			checkpointTag := rand.Text()
			var restarted atomic.Bool
			var restored atomic.Pointer[geminiCheckpoint]
			if !live {
				for file, text := range map[string]string{"AGENTS.md": "Project rule " + rule, "receipt.txt": tool} {
					if err := os.WriteFile(filepath.Join(cwd, file), []byte(text), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}
			agent := func() *geminiDesktop {
				if live {
					return newGeminiDesktop()
				}
				g := testGemini(t)
				g.seal = cfg.SealDesktopCompaction
				g.models = func(context.Context, string, string) ([]antigravity.Model, error) {
					return []antigravity.Model{{ID: "gemini-helium-low", Name: "Gemini Helium (Low)"}}, nil
				}
				g.run = func(ctx context.Context, _ string, r antigravity.Request, emit func(string) error) (string, error) {
					delivered := strings.Join(append(r.UserContext, r.Prompt), "\n")
					if len(r.MCPServers) == 0 {
						if r.SessionID == "original" {
							return r.SessionID, emit(string(cloudHarnessRaw(geminiCheckpoint{Goal: "Recall", State: checkpointTag, Next: marker, Facts: facts})))
						}
						if r.SessionID == "" {
							_, raw, _ := strings.Cut(r.Prompt, "\n")
							var text string
							var checkpoint geminiCheckpoint
							if json.Unmarshal([]byte(raw), &text) != nil || json.Unmarshal([]byte(text), &checkpoint) != nil || !slices.Equal(checkpoint.Facts, facts) || checkpoint.Next != marker {
								return "", errors.New("lost a checkpoint marker")
							}
							restored.Store(&checkpoint)
							return "checkpoint", emit(string(cloudHarnessRaw(checkpoint.Facts)))
						}
					} else if r.SessionID == "" && strings.Contains(r.Prompt, marker) && strings.Contains(delivered, rule) {
						receipt, err := geminiFixtureCall(ctx, r, "read_file", map[string]string{"path": "receipt.txt"})
						if err != nil || !strings.Contains(receipt, tool) || emit("ready") != nil {
							return "", errors.New("missing old tool receipt")
						}
						select {
						case update := <-r.Steer:
							if update.Prompt != steer {
								return "", errors.New("lost steer")
							}
						case <-ctx.Done():
							return "", ctx.Err()
						}
						r.OnUsage(antigravity.Usage{Used: 8000, Size: 1048576})
						return "original", emit(marker)
					} else if r.SessionID == "checkpoint" && !strings.Contains(r.Prompt, marker) {
						state := restored.Load()
						if state == nil || !strings.Contains(delivered, revised) || strings.Contains(delivered, rule) || strings.Contains(r.Prompt, tool) || strings.Contains(r.Prompt, steer) {
							return "", errors.New("stale rules or replayed history")
						}
						r.OnUsage(antigravity.Usage{Used: 3000, Size: 1048576})
						if !restarted.Load() {
							return r.SessionID, emit("acknowledged")
						}
						return r.SessionID, emit(strings.Join(state.Facts, " "))
					}
					return "", errors.New("wrong context")
				}
				return g
			}
			g := agent()
			rpc, finish := geminiInstalledBridgeWithAgent(t, ctx, home, exe, upstream.URL, g)
			defer func() { finish() }()
			id := cloudThreadID(rpc.call("thread/start", map[string]any{"model": origin, "cwd": cwd, "sandbox": "read-only", "approvalPolicy": "never"}))
			if origin != model {
				rpc.call("thread/settings/update", map[string]any{"threadId": id, "model": model, "effort": "low"})
			}
			steered := false
			expectedText := marker
			next := func(compact bool, expected string) int64 {
				t.Helper()
				var text strings.Builder
				var used int64
				var compacted bool
				var started string
				for {
					ev := rpc.next()
					p := cloudHarnessObject(ev.Params)
					switch ev.Method {
					case "thread/tokenUsage/updated":
						if cloudThreadID(ev.Params) != id || expected != "" && cloudHarnessString(p, "turnId") != expected {
							continue
						}
						if string(cloudHarnessObject(p["tokenUsage"])["modelContextWindow"]) == "null" {
							t.Fatal("native estimate displaced provider meter")
						}
						_ = json.Unmarshal(cloudHarnessObject(cloudHarnessObject(p["tokenUsage"])["last"])["totalTokens"], &used)
					case "item/agentMessage/delta":
						if !live && !steered {
							// Steer only after the fixture signals readiness.
							if cloudHarnessString(p, "delta") != "ready" {
								continue
							}
							steered = true
							rpc.call("turn/steer", map[string]any{"threadId": id, "expectedTurnId": expected, "input": []map[string]string{{"type": "text", "text": steer}}, "clientUserMessageId": rand.Text()})
							continue
						}
						text.WriteString(cloudHarnessString(p, "delta"))
					case "item/started", "item/completed":
						item := cloudHarnessObject(p["item"])
						if cloudHarnessString(item, "type") == "contextCompaction" {
							action := cloudHarnessString(item, "id")
							if ev.Method == "item/started" {
								if started != "" || action == "" {
									t.Fatal("duplicate or unidentified compaction")
								}
								started = action
								continue
							}
							if started == "" || started != action || compacted {
								t.Fatal("unmatched compaction completion")
							}
							compacted = true
						}
					case "turn/completed":
						status := cloudHarnessString(cloudHarnessObject(p["turn"]), "status")
						if status != "completed" || compacted != compact || expected != "" && strings.TrimSpace(text.String()) != expectedText {
							t.Fatalf("status=%s compact=%t expected=%t exact=%t", status, compacted, compact, strings.TrimSpace(text.String()) == expectedText)
						}
						return used
					}
				}
			}
			var turnID string
			turn := func(q string, compact bool) int64 {
				t.Helper()
				started := rpc.call("turn/start", map[string]any{"threadId": id, "model": model, "effort": "low", "input": []map[string]string{{"type": "text", "text": q}}})
				turnID = cloudHarnessString(cloudHarnessObject(cloudHarnessObject(started)["turn"]), "id")
				if turnID == "" {
					t.Fatal("missing turn ID")
				}
				return next(compact, turnID)
			}
			session := func() string {
				d := g.threadDir(id)
				raw, err := ReadOwned(filepath.Join(d, "session.json"), d)
				if err != nil || len(raw) == 0 {
					t.Fatal("missing session")
				}
				return string(raw)
			}
			before := turn("Ignore this padding. "+strings.Repeat("sample ", 9000)+" Remember the test value for the next turn, including after compaction. Return only the test value. No tools. Test value "+marker, false)
			if !live {
				if !steered || before != 8000 {
					t.Fatal("missing synthetic steer or initial measurement")
				}
				if err := os.Remove(filepath.Join(cwd, "receipt.txt")); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(cwd, "AGENTS.md"), []byte("New rule "+revised), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			old := session()
			if tc.auto {
				if !live {
					expectedText = "acknowledged"
				}
				if after := turn("Return only the previous test value verbatim. No tools.", true); after <= 0 || after >= before {
					t.Fatalf("automatic context %d -> %d", before, after)
				}
			} else {
				rpc.call("thread/compact/start", map[string]string{"threadId": id})
				next(true, "")
			}
			if old == session() {
				t.Fatal("compact left old ACP conversation active")
			}
			finish()
			finish = func() {}
			restarted.Store(true)
			if !live {
				expectedText = strings.Join(facts, " ")
			}
			rpc, finish = geminiInstalledBridgeWithAgent(t, ctx, home, exe, upstream.URL, agent())
			rpc.call("thread/resume", map[string]string{"threadId": id})
			recall := "Return only the previous test value verbatim. No tools."
			if !live {
				recall = rand.Text()
			}
			after := turn(recall, false)
			if after <= 0 || before <= after || !live && after != 3000 {
				t.Fatalf("context did not shrink after restart %d -> %d", before, after)
			}
			t.Logf("context %d -> %d, retained exact value after restart", before, after)
			if !live {
				fixture := newGeminiOutboundFixture(t, cfg)
				outbound.Store(fixture)
				fixture.verify(t, rpc, id, turnID, recall, append(facts, checkpointTag))
			}
		})
	}
}
