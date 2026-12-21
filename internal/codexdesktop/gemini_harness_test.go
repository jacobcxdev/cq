package codexdesktop

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jacobcxdev/cq/internal/antigravity"
	"github.com/jacobcxdev/cq/internal/harness"
)

func TestGeminiHarnessProfiles(t *testing.T) {
	const id = "00000000-0000-0000-0000-000000000001"
	const model = geminiPrefix + "gemini-4-neon"
	for _, tc := range []struct {
		name, method   string
		minimal, retry bool
	}{
		{"minimal start", "thread/start", true, false},
		{"minimal resume", "thread/resume", true, false},
		{"selective retry", "thread/start", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCloudHarnessSelectiveFixture(t)
			// Exercise inventory recovery, not the fixture's 100 ms RPC timeout.
			// Keep the real deadline for background settings updates under -race.
			f.deps.harnessTimeout = 0
			if tc.minimal {
				f.policy.Global.All = harness.Binding{Profiles: []string{"minimal"}}
			}
			g := testGemini(t)
			f.deps.gemini = g
			f.deps.environment = []string{"HOME=" + t.TempDir()}
			cwd, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			var reject atomic.Bool
			f.deps.readHarnessInventory = func(string) (harness.Inventory, error) {
				if reject.Load() {
					return harness.Inventory{}, errors.New("inventory unavailable")
				}
				inventory := cloudHarnessSelectiveInventory()
				for i, c := range inventory.Capabilities {
					if c.Kind == harness.SkillKind {
						inventory.Capabilities[i].Path = filepath.Join(cwd, strings.TrimPrefix(c.ID, "user:"), "SKILL.md")
					}
				}
				return inventory, nil
			}
			f.onRequest = func(msg cloudMessage) (any, error, bool) {
				switch msg.method() {
				case "thread/start", "thread/resume":
					p := cloudHarnessObject(msg["params"])
					f.models[id] = cloudHarnessString(p, "model")
					f.configs[id] = cloudHarnessObject(p["config"])
					return map[string]any{"thread": map[string]string{"id": id}, "cwd": cwd, "sandbox": map[string]string{"type": "readOnly"},
						"modelProvider": cloudHarnessString(p, "modelProvider"), "model": f.models[id], "disabledPluginIds": f.plugins[id]}, nil, true
				case "skills/list":
					// The native list is scoped to the cwd, not the thread.
					return map[string]any{"data": []any{map[string]any{"cwd": cwd, "skills": []geminiSkill{
						{Name: "keep", Path: filepath.Join(cwd, "keep", "SKILL.md"), Enabled: true},
						{Name: "drop", Path: filepath.Join(cwd, "drop", "SKILL.md"), Enabled: true},
					}}}}, nil, true
				}
				return nil, nil, false
			}
			g.run = func(ctx context.Context, _ string, req antigravity.Request, emit func(string) error) (string, error) {
				if strings.Contains(req.Instructions, " keep") == tc.minimal || strings.Contains(req.Instructions, " drop") {
					t.Error("skill inventory did not follow the active profile")
				}
				for _, check := range []struct{ tool, query, keep, drop string }{
					{"codex_skills", "", "keep", "drop"},
					{"find_codex_tools", "lookup", "first", "second"},
				} {
					allowed := req.Permission(ctx, antigravity.Permission{Kind: "execute", RawInput: string(cloudHarnessRaw(map[string]string{"ServerName": "cq", "ToolName": check.tool}))})
					if allowed == tc.minimal {
						t.Errorf("unexpected permission for %s", check.tool)
					}
					if allowed {
						got, err := geminiFixtureCall(ctx, req, check.tool, map[string]string{"query": check.query})
						if err != nil || strings.Contains(got, check.drop) || strings.Contains(got, `"server":"fixture"`) || !strings.Contains(got, check.keep) {
							t.Errorf("wrong %s selection: %q, %v", check.tool, got, err)
						}
					}
				}
				return "saved", emit("profile verified")
			}
			params := map[string]any{"cwd": cwd, "model": model}
			if tc.method == "thread/resume" {
				if err := g.saveSelection(id, model, "low"); err != nil {
					t.Fatal(err)
				}
				params = map[string]any{"threadId": id}
			}
			f.start()
			f.initialize()
			if res := f.request(2, tc.method, params); cloudThreadID(res["result"]) != id {
				t.Fatalf("%s rejected: %s", tc.method, res["error"])
			}
			input := map[string]any{"threadId": id, "input": []map[string]string{{"type": "text", "text": "test"}}}
			if tc.retry {
				reject.Store(true)
				res := f.request(3, "turn/start", input)
				if cloudHarnessString(cloudHarnessObject(res["error"]), "message") != "native harness inventory unavailable" {
					t.Fatalf("expected missing inventory, got %s", res["error"])
				}
				if len(f.messages("turn/start")) != 0 {
					t.Fatal("forwarded a turn without its profile")
				}
				reject.Store(false)
			}
			if res := f.request(4, "turn/start", input); len(res["error"]) > 0 {
				t.Fatalf("turn rejected: %s", res["error"])
			}
			requests := f.messages(tc.method)
			p := cloudHarnessObject(requests[len(requests)-1]["params"])
			config := cloudHarnessObject(p["config"])
			server := cloudHarnessObject(cloudHarnessObject(config["model_providers"])[geminiProvider])
			if cloudHarnessString(p, "modelProvider") != geminiProvider || cloudHarnessString(server, "base_url") != g.display.baseURL() {
				t.Fatal("profile assembly lost the Gemini provider")
			}
			for _, key := range []string{"features.plugins", "skills.include_instructions", "mcp_servers.first.enabled", "mcp_servers.second.enabled"} {
				want := !tc.minimal && key != "mcp_servers.second.enabled"
				if cloudHarnessBool(config, key, !want) != want {
					t.Errorf("%s should be %t", key, want)
				}
			}
			turn := cloudHarnessObject(f.messages("turn/start")[0]["params"])
			ticket := cloudHarnessString(cloudHarnessObject(turn["responsesapiClientMetadataPatch"]), "cq_acp_task")
			req := geminiDisplayRequest(t, g.display.baseURL(), id, ticket)
			// Another subscription can retain an older catalogue in Codex.
			first := strings.Replace(geminiFixtureHostOffer, "mcp__fixture", "mcp__first", 1)
			second := strings.Replace(geminiFixtureHostOffer, "mcp__fixture", "mcp__second", 1)
			// Minimal also excludes optional servers absent from the new inventory.
			body := `{"tools":[` + first + "," + second + "," + geminiFixtureHostOffer + "]}"
			req.Body = io.NopCloser(strings.NewReader(body))
			req.ContentLength = int64(len(body))
			reply := geminiDisplayResponse(t, req, 200)
			// Complete each native history item before expecting the final answer.
			if !tc.minimal {
				for _, name := range []string{"codex_skills", "find_codex_tools"} {
					var call string
					for line := range strings.SplitSeq(reply, "\n") {
						data, ok := strings.CutPrefix(line, "data: ")
						if !ok {
							continue
						}
						event := cloudHarnessObject([]byte(data))
						item := cloudHarnessObject(event["item"])
						if cloudHarnessString(event, "type") == "response.output_item.done" &&
							cloudHarnessString(item, "namespace") == receiptNamespace && cloudHarnessString(item, "name") == name {
							call = cloudHarnessString(item, "call_id")
						}
					}
					if call == "" {
						t.Fatalf("missing %s receipt", name)
					}
					next := geminiDisplayRequest(t, g.display.baseURL(), id, ticket)
					output := `{"input":[{"type":"function_call_output","call_id":"` + call + `","output":"recorded"}]}`
					next.Body = io.NopCloser(strings.NewReader(output))
					next.ContentLength = int64(len(output))
					reply = geminiDisplayResponse(t, next, 200)
				}
			}
			if !strings.Contains(reply, "profile verified") {
				t.Fatal("Gemini did not finish the profiled turn")
			}
		})
	}
}
