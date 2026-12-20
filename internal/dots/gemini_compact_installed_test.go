package dots

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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
	for _, origin := range []string{model, "gpt-6.3-astra"} {
		t.Run(origin, func(t *testing.T) {
			live := os.Getenv("CQ_GEMINI_INSTALLED_ACCEPTANCE") == "1" && origin == model
			home, cwd := t.TempDir(), t.TempDir()
			ctx, cancel := context.WithTimeout(t.Context(), 180*time.Second)
			defer cancel()
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/responses") {
					t.Error("Gemini request reached OpenAI")
				}
				http.Error(w, "quota exhausted", 429)
			}))
			defer upstream.Close()
			marker := rand.Text()
			agent := func() *geminiDesktop {
				if live {
					return newGeminiDesktop()
				}
				g := testGemini(t)
				g.seal = (&proxy.Config{LocalToken: rand.Text()}).SealDesktopCompaction
				g.models = func(context.Context, string, string) ([]antigravity.Model, error) {
					return []antigravity.Model{{ID: "gemini-helium-low", Name: "Gemini Helium (Low)"}}, nil
				}
				g.run = func(_ context.Context, _ string, r antigravity.Request, emit func(string) error) (string, error) {
					if len(r.MCPServers) == 0 {
						if r.SessionID == "original" {
							return r.SessionID, emit(string(cloudHarnessRaw(geminiCheckpoint{Goal: "Recall", State: "Test", Next: "Repeat", Facts: []string{marker}})))
						}
						if r.SessionID == "" && strings.Contains(r.Prompt, marker) {
							return "checkpoint", emit(string(cloudHarnessRaw([]string{marker})))
						}
					} else if r.SessionID == "" && strings.Contains(r.Prompt, marker) {
						return "original", emit(marker)
					} else if r.SessionID == "checkpoint" && !strings.Contains(r.Prompt, marker) {
						return r.SessionID, emit(marker)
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
			next := func(compact bool, expected string) int64 {
				t.Helper()
				var text strings.Builder
				var used int64
				var compacted bool
				for {
					ev := rpc.next()
					p := cloudHarnessObject(ev.Params)
					switch ev.Method {
					case "thread/tokenUsage/updated":
						if cloudThreadID(ev.Params) != id || expected != "" && cloudHarnessString(p, "turnId") != expected {
							continue
						}
						if !live || string(cloudHarnessObject(p["tokenUsage"])["modelContextWindow"]) == "null" {
							t.Fatal("native estimate displaced provider meter")
						}
						_ = json.Unmarshal(cloudHarnessObject(cloudHarnessObject(p["tokenUsage"])["last"])["totalTokens"], &used)
					case "item/agentMessage/delta":
						text.WriteString(cloudHarnessString(p, "delta"))
					case "item/completed":
						if cloudHarnessString(cloudHarnessObject(p["item"]), "type") == "contextCompaction" {
							compacted = true
						}
					case "turn/completed":
						status := cloudHarnessString(cloudHarnessObject(p["turn"]), "status")
						if status != "completed" || compacted != compact || !compact && strings.TrimSpace(text.String()) != marker {
							t.Fatalf("status=%s compact=%t expected=%t exact=%t", status, compacted, compact, strings.TrimSpace(text.String()) == marker)
						}
						return used
					}
				}
			}
			turn := func(q string) int64 {
				t.Helper()
				started := rpc.call("turn/start", map[string]any{"threadId": id, "model": model, "effort": "low", "input": []map[string]string{{"type": "text", "text": q}}})
				turnID := cloudHarnessString(cloudHarnessObject(cloudHarnessObject(started)["turn"]), "id")
				if turnID == "" {
					t.Fatal("missing turn ID")
				}
				return next(false, turnID)
			}
			session := func() string {
				d := g.threadDir(id)
				raw, err := ReadOwned(filepath.Join(d, "session.json"), d)
				if err != nil || len(raw) == 0 {
					t.Fatal("missing session")
				}
				return string(raw)
			}
			before := turn("Ignore this padding. " + strings.Repeat("sample ", 9000) + " Remember the test value for the next turn, including after compaction. Return only the test value. No tools. Test value " + marker)
			old := session()
			rpc.call("thread/compact/start", map[string]string{"threadId": id})
			next(true, "")
			if old == session() {
				t.Fatal("compact left old ACP conversation active")
			}
			finish()
			finish = func() {}
			rpc, finish = geminiInstalledBridgeWithAgent(t, ctx, home, exe, upstream.URL, agent())
			rpc.call("thread/resume", map[string]string{"threadId": id})
			after := turn("Return only the previous test value verbatim. No tools.")
			if live && (after <= 0 || before <= after) {
				t.Fatalf("context did not shrink after restart %d -> %d", before, after)
			}
			t.Logf("context %d -> %d, retained exact value after restart", before, after)
		})
	}
}
