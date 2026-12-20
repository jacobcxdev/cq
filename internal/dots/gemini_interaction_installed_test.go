package dots

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/antigravity"
)

// The bundled app-server owns the user prompt, answers and goals. Exercise
// its actual offers in an isolated home with a synthetic ACP participant.
func TestGeminiInstalledInteraction(t *testing.T) {
	exe := os.Getenv("CQ_DOTS_HARNESS_INSTALLED_CODEX")
	if !filepath.IsAbs(exe) {
		t.Skip("requires installed desktop client")
	}
	for _, tc := range []struct{ mode, answer string }{
		{"plan", "Two"}, {"plan", "other words"}, {"plan", ""},
		{"default", "Two"}, {"default", "other words"}, {"default", ""}, {"default", "disabled"},
	} {
		t.Run(tc.mode+"/"+tc.answer, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
			defer cancel()
			enabled := tc.answer != "disabled"
			g := testGemini(t)
			g.run = func(ctx context.Context, _ string, req antigravity.Request, emit func(string) error) (string, error) {
				for _, name := range []string{"request_user_input", "goal"} {
					result, err := geminiFixtureCall(ctx, req, "find_codex_tools", map[string]string{"query": name})
					var entries []geminiHostEntry
					if err != nil || json.Unmarshal([]byte(result), &entries) != nil {
						t.Errorf("invalid search for %q: %v", name, err)
						continue
					}
					has := func(server, tool string) bool {
						return slices.ContainsFunc(entries, func(e geminiHostEntry) bool {
							return e.Server == server && e.Tool == tool && len(e.InputSchema) > 0
						})
					}
					if name == "request_user_input" && !has("message_user", name) {
						t.Error("missing native question")
					}
					if name == "goal" && (!has("goals", "get_goal") || has("goals", "create_goal") != (tc.mode == "default") || has("goals", "update_goal") != (tc.mode == "default")) {
						t.Error("incorrect goal ownership")
					}
				}
				q := map[string]any{"id": "choice", "header": "Fixture", "question": "Pick one", "options": []map[string]string{{"label": "One", "description": "First"}, {"label": "Two", "description": "Second"}}}
				ans, err := geminiFixtureCall(ctx, req, "call_codex_tool", map[string]any{"server": "message_user", "tool": "request_user_input", "arguments": map[string]any{"questions": []any{q}}})
				if enabled {
					var reply struct {
						Answers map[string]struct{ Answers []string }
					}
					if err != nil || json.Unmarshal([]byte(ans), &reply) != nil || reply.Answers == nil || (tc.answer == "" && len(reply.Answers) != 0) || (tc.answer != "" && !slices.Equal(reply.Answers["choice"].Answers, []string{tc.answer})) {
						t.Errorf("unexpected reply: %.200s, %v", ans, err)
					}
				} else if err == nil || !strings.Contains(err.Error(), "unavailable in Default mode") {
					t.Errorf("expected unavailable tool error, got %.200s, %v", ans, err)
				}
				goal, err := geminiFixtureCall(ctx, req, "call_codex_tool", map[string]any{"server": "goals", "tool": "get_goal", "arguments": map[string]any{}})
				if err != nil || string(cloudHarnessObject([]byte(goal))["goal"]) != "null" {
					t.Errorf("could not continue with native goal lookup: %.200s, %v", goal, err)
				}
				for _, step := range []antigravity.PlanEntry{{Content: "Review", Status: "in_progress"}, {Content: "Reviewed", Status: "completed"}} {
					req.OnActivity(antigravity.Activity{Kind: "plan", Plan: []antigravity.PlanEntry{step}})
				}
				return "active", emit("finished")
			}
			rpc, finish := geminiInstalledBridgeWithAgent(t, ctx, t.TempDir(), exe, "http://127.0.0.1:1", g)
			defer finish()
			model := geminiPrefix + "gemini-4-neon"
			start := map[string]any{"model": model, "cwd": t.TempDir(), "permissions": ":read-only", "approvalPolicy": "never",
				"config": map[string]bool{"features.default_mode_request_user_input": enabled}}
			id := cloudThreadID(rpc.call("thread/start", start))
			turn := map[string]any{"threadId": id, "input": []map[string]string{{"type": "text", "text": "review"}}, "collaborationMode": map[string]any{"mode": tc.mode, "settings": map[string]any{"model": model, "reasoning_effort": "low"}}}
			started := rpc.call("turn/start", turn)
			turnID := cloudHarnessString(cloudHarnessObject(cloudHarnessObject(started)["turn"]), "id")
			var plans []string
			asked := false
			for {
				var msg cloudMessage
				if err := rpc.decoder.Decode(&msg); err != nil {
					t.Fatal(err)
				}
				params := cloudHarnessObject(msg["params"])
				if len(msg["id"]) != 0 {
					if msg.method() != "item/tool/requestUserInput" || asked || !enabled {
						t.Fatalf("unexpected request %s", msg.method())
					}
					asked = true
					var questions []struct {
						ID      string
						IsOther bool
						Options []struct{ Label string }
					}
					if cloudHarnessString(params, "threadId") != id || cloudHarnessString(params, "turnId") != turnID || cloudHarnessBool(params, "isBlocking", tc.mode != "plan") != (tc.mode == "plan") || json.Unmarshal(params["questions"], &questions) != nil || len(questions) != 1 || !questions[0].IsOther || questions[0].ID != "choice" || len(questions[0].Options) != 2 || questions[0].Options[1].Label != "Two" {
						t.Errorf("incorrect native user question for %s", tc.mode)
					}
					answers := map[string]any{}
					if tc.answer != "" {
						answers["choice"] = map[string]any{"answers": []string{tc.answer}}
					}
					if err := rpc.encoder.Encode(map[string]any{"id": msg["id"], "result": map[string]any{"answers": answers}}); err != nil {
						t.Fatal(err)
					}
				}
				switch msg.method() {
				case "turn/plan/updated":
					var plan []struct{ Step, Status string }
					if cloudHarnessString(params, "threadId") != id || cloudHarnessString(params, "turnId") != turnID || json.Unmarshal(params["plan"], &plan) != nil || len(plan) != 1 {
						t.Fatal("incorrect plan update")
					}
					plans = append(plans, plan[0].Step+" "+plan[0].Status)
				case "turn/completed":
					if cloudHarnessString(cloudHarnessObject(params["turn"]), "status") != "completed" || asked != enabled || !slices.Equal(plans, []string{"Review inProgress", "Reviewed completed"}) {
						t.Fatalf("turn failed or missing updates: asked=%t plans=%v", asked, plans)
					}
					return
				}
			}
		})
	}
}
