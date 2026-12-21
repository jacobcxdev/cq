package codexdesktop

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/jacobcxdev/cq/internal/antigravity"
)

func TestGeminiNativeToolsAcrossModes(t *testing.T) {
	for _, tc := range []struct {
		name  string
		scope geminiScope
	}{
		{"project-plan", geminiScope{cwd: t.TempDir(), sandbox: "workspaceWrite", plan: true}},
		{"projectless-plan", geminiScope{plan: true}},
		{"projectless", geminiScope{}},
		{"custom-host-only", geminiScope{cwd: t.TempDir(), profile: "custom", plan: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := testGemini(t)
			b := &cloudBridge{ctx: t.Context()}
			if err := g.saveSelection("chat", geminiPrefix+"gemini-helium", "low"); err != nil {
				t.Fatal(err)
			}
			offer := func(name string) geminiOffer {
				return geminiOffer{Type: "function", Name: name, Parameters: json.RawMessage(`{"type":"object"}`)}
			}
			n := geminiNative{task: new(geminiDisplayTask)}
			n.register(offer("request_user_input_async"))
			n.register(offer("update_plan"))
			if tc.scope.profile == "" {
				n.register(offer("view_image"))
				n.register(offer("exec_command"))
				n.register(geminiOffer{Type: "namespace", Name: "collaboration", Tools: []geminiOffer{offer("list_agents"), offer("spawn_agent")}})
			}
			n.search = func(context.Context, string) ([]geminiOffer, error) {
				return []geminiOffer{
					{Type: "namespace", Name: "goals", Tools: []geminiOffer{offer("get_goal"), offer("update_goal")}},
					{Type: "namespace", Name: "collaboration", Tools: []geminiOffer{offer("list_agent_models"), offer("interrupt_agent")}},
					{Type: "namespace", Name: "codex_app", Tools: []geminiOffer{offer("read_thread_terminal"), offer("create_thread")}},
				}, nil
			}
			g.run = func(ctx context.Context, _ string, r antigravity.Request, emit func(string) error) (string, error) {
				if r.Permission == nil {
					t.Fatal("missing tools")
				}
				for name, want := range map[string]bool{
					"view_image": tc.scope.profile == "",
					"read_file":  tc.scope.directReads(), "list_agents": tc.scope.profile == "",
					"list_agent_models": true, "exec_command": tc.scope.profile == "", "spawn_agent": tc.scope.profile == "", "interrupt_agent": true,
				} {
					raw := cloudHarnessRaw(map[string]string{"ServerName": "cq", "ToolName": name})
					if got := r.Permission(ctx, antigravity.Permission{Kind: "execute", RawInput: string(raw)}); got != want {
						t.Errorf("%s=%v want %v", name, got, want)
					}
				}
				for query, want := range map[string]bool{
					"get_goal": true, "request_user_input_async": true, "update_plan": true, "read_thread_terminal": true,
					"update_goal": true, "create_thread": true, "interrupt_agent": false,
				} {
					hits, err := geminiFixtureCall(ctx, r, "find_codex_tools", map[string]string{"query": query})
					if err != nil || strings.Contains(hits, query) != want {
						t.Errorf("unexpected discovery for %s: %s %v", query, hits, err)
					}
				}
				return "session", emit("ok")
			}
			if err := g.runTask(t.Context(), b, "chat", "gemini-helium-low", tc.scope, geminiTask{Prompt: "inspect"}, func(string) error { return nil }, n); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestGeminiAdditionalCollaborationFunction(t *testing.T) {
	n, err := new(geminiDisplayTask).nativeTools(strings.NewReader(`{"tools":[{"type":"namespace","name":"collaboration","tools":[
 {"type":"function","name":"inspect_agent","parameters":{"type":"object"}},
 {"type":"function","name":"spawn_agent","parameters":{"type":"object"}}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	tools := geminiHostTools(n.offers, func(_ context.Context, namespace, name string, args json.RawMessage) (string, error) {
		return namespace + "." + name, nil
	}, nil)
	if len(tools) != 2 || !n.hasTool("spawn_agent") {
		t.Fatal("missing host or dedicated adapter")
	}
	for _, name := range []string{"inspect_agent", "spawn_agent"} {
		got, err := tools[1].Call(t.Context(), cloudHarnessRaw(map[string]any{"server": "collaboration", "tool": name, "arguments": map[string]any{}}))
		if name == "inspect_agent" && (err != nil || got != "collaboration.inspect_agent") ||
			name == "spawn_agent" && err != geminiHostUnavailable {
			t.Errorf("unexpected host result %q %v", got, err)
		}
	}
}
