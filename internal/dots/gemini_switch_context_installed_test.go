package dots

import (
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/antigravity"
	"github.com/jacobcxdev/cq/internal/httputil"
	"github.com/jacobcxdev/cq/internal/proxy"
)

// Inspect only disposable markers at both boundaries. The installed app-server
// gets a temporary home, a loopback Responses endpoint, and a synthetic ACP agent.
func TestGeminiInstalledSwitchContext(t *testing.T) {
	exe := os.Getenv("CQ_DOTS_HARNESS_INSTALLED_CODEX")
	if !filepath.IsAbs(exe) {
		t.Skip("requires installed Codex")
	}
	const helium = geminiPrefix + "gemini-helium"
	const glm = "glm-5.4"
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	dir := func() string {
		p, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	home, project := dir(), dir()
	write := func(path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	rule := filepath.Join(project, "AGENTS.md")
	write(filepath.Join(home, "AGENTS.md"), "GLOBAL_RULE\n"+strings.Repeat("test rule. ", 2200))
	skill := filepath.Join(home, "skills", "switch-skill", "SKILL.md")
	write(skill, "---\nname: switch-skill\ndescription: Test fixture.\n---\nSELECTED_BODY")
	type observation struct {
		model, prompt, instructions, session, endpoint string
		tools, edit                                    bool
	}
	seen := make(chan observation, 4)
	stopped := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/responses" {
			w.WriteHeader(http.StatusUpgradeRequired)
			return
		}
		data, err := httputil.ReadBody(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		raw := cloudHarnessObject(data)
		tools := string(raw["tools"])
		seen <- observation{
			model: cloudHarnessString(raw, "model"), prompt: string(raw["input"]),
			instructions: string(raw["instructions"]) + tools, tools: strings.Contains(tools, "exec_command"),
		}
		switchReply(w, "GLM_REPLY")
	}))
	defer upstream.Close()
	start := func() (*harnessInstalledRPC, func()) {
		g := testGemini(t)
		g.models = func(context.Context, string, string) ([]antigravity.Model, error) {
			return []antigravity.Model{{ID: "gemini-helium-low", Name: "Gemini Helium (Low)"}}, nil
		}
		g.seal = (&proxy.Config{LocalToken: rand.Text()}).SealDesktopCompaction
		g.run = func(c context.Context, _ string, r antigravity.Request, emit func(string) error) (string, error) {
			if len(r.MCPServers) == 0 {
				if r.SessionID == "first" {
					return "first", emit(string(cloudHarnessRaw(geminiCheckpoint{Goal: "goal", State: "state", Next: "next", Facts: []string{"fixture-fact"}})))
				}
				if r.SessionID == "" && strings.Contains(r.Prompt, "fixture-fact") {
					return "checkpoint", emit(string(cloudHarnessRaw([]string{"fixture-fact"})))
				}
				return "", errors.New("unexpected request without tools")
			}
			allows := func(tool string) bool {
				raw := cloudHarnessRaw(map[string]string{"ServerName": "cq", "ToolName": tool})
				return r.Permission(c, antigravity.Permission{Kind: "execute", RawInput: string(raw)})
			}
			seen <- observation{
				model: helium, prompt: r.Prompt, instructions: r.Instructions, session: r.SessionID,
				endpoint: r.MCPServers[0]["url"].(string), tools: allows("read_file"), edit: allows("apply_patch"),
			}
			if strings.HasSuffix(r.Prompt, "stop") || strings.HasSuffix(r.Prompt, "retry") {
				value, err := geminiFixtureCall(c, r, "read_file", map[string]string{"path": "workspace.txt"})
				if err != nil || !strings.Contains(value, "NEW_WORKSPACE") {
					t.Error("expected the new workspace through the current MCP endpoint")
				}
				if strings.HasSuffix(r.Prompt, "stop") {
					if err := emit("ready"); err != nil {
						return "", err
					}
					<-c.Done()
					close(stopped)
					return "", c.Err()
				}
			}
			session := r.SessionID
			if session == "" {
				session = "first"
			}
			return session, emit("GEMINI_REPLY")
		}
		return geminiInstalledBridgeWithAgent(t, ctx, home, exe, upstream.URL, g)
	}
	write(rule, "RULE_A")
	write(filepath.Join(home, "config.toml"), "developer_instructions = 'DEV_A'\n")
	rpc, finish := start()
	defer func() { finish() }()
	id := cloudThreadID(rpc.call("thread/start", map[string]any{"model": glm, "cwd": project, "permissions": ":read-only", "approvalPolicy": "never"}))
	done := func(stop bool) {
		t.Helper()
		for {
			ev := rpc.next()
			if stop && ev.Method == "item/agentMessage/delta" && strings.Contains(cloudHarnessString(cloudHarnessObject(ev.Params), "delta"), "ready") {
				// Interrupt can complete before the RPC acknowledgement.
				rpc.id++
				params := map[string]string{"threadId": id, "turnId": cloudHarnessString(cloudHarnessObject(ev.Params), "turnId")}
				if err := rpc.encoder.Encode(map[string]any{"id": rpc.id, "method": "turn/interrupt", "params": params}); err != nil {
					t.Fatal(err)
				}
			}
			if ev.Method == "turn/completed" && cloudThreadID(ev.Params) == id {
				if status := cloudHarnessString(cloudHarnessObject(cloudHarnessObject(ev.Params)["turn"]), "status"); stop && status != "interrupted" || !stop && status != "completed" {
					t.Fatalf("turn status %s", status)
				}
				return
			}
		}
	}
	var endpoint string
	turn := func(model, mode, text string, selectSkill bool) observation {
		t.Helper()
		input := []map[string]string{{"type": "text", "text": text}}
		if selectSkill {
			input = append(input, map[string]string{"type": "skill", "name": "switch-skill", "path": skill})
		}
		permissions := ":workspace"
		if mode == "plan" || text == "initial" {
			permissions = ":read-only"
		}
		params := map[string]any{
			"threadId": id, "model": model, "effort": "low", "input": input, "permissions": permissions, "cwd": project,
			"collaborationMode": map[string]any{"mode": mode, "settings": map[string]string{"model": model, "reasoning_effort": "low"}},
		}
		rpc.call("turn/start", params)
		done(text == "stop")
		select {
		case got := <-seen:
			if got.model != model || !strings.Contains(got.prompt, text) || !got.tools {
				t.Fatalf("wrong model, task or tool set on %s", text)
			}
			if model == helium {
				if got.endpoint == "" || got.endpoint == endpoint || got.edit != (mode != "plan") || strings.Contains(got.instructions, "You are in Plan mode") != (mode == "plan") {
					t.Fatalf("stale tools or mode on %s", text)
				}
				endpoint = got.endpoint
			}
			return got
		default:
			t.Fatal("missing request")
			return observation{}
		}
	}
	check := func(text string, present, absent string) {
		t.Helper()
		for _, m := range strings.Fields(present) {
			if strings.Count(text, m) != 1 {
				t.Errorf("expected one occurrence of %s", m)
			}
		}
		for _, m := range strings.Fields(absent) {
			if strings.Contains(text, m) {
				t.Errorf("stale marker %s", m)
			}
		}
	}
	first := turn(glm, "default", "initial", true)
	check(first.prompt, "RULE_A DEV_A SELECTED_BODY GLOBAL_RULE", "")
	write(rule, "RULE_B")
	write(filepath.Join(home, "config.toml"), "developer_instructions = 'DEV_B'\n")
	plan := turn(helium, "plan", "helium-plan", false)
	check(plan.prompt, "GLOBAL_RULE RULE_B GLM_REPLY", "RULE_A DEV_A DEV_B SELECTED_BODY")
	check(plan.instructions, "DEV_B", "DEV_A RULE_A RULE_B")
	if plan.session != "" || strings.Index(plan.prompt, "GLOBAL_RULE") > strings.Index(plan.prompt, "RULE_B") {
		t.Fatal("wrong first session or rule order")
	}
	for range 4 {
		got := turn(helium, "plan", "same", false)
		if got.session != "first" || got.prompt != "same" {
			t.Fatal("repeated history or unchanged rules")
		}
	}
	write(rule, "RULE_C")
	write(filepath.Join(home, "config.toml"), "developer_instructions = 'DEV_C'\n")
	back := turn(glm, "default", "back-glm", false)
	// The native transcript retains older instructions and selections.
	// The newest workspace rules must follow them, with no ACP helpers.
	check(back.prompt, "RULE_C SELECTED_BODY workspace-write", "")
	check(back.prompt+back.instructions, "", "codex_skills find_codex_tools")
	if strings.Contains(back.prompt+back.instructions, "Antigravity owns this turn") {
		t.Error("ACP ownership instruction survived the return to GLM")
	}
	if strings.LastIndex(back.prompt, "RULE_C") < strings.LastIndex(back.prompt, "RULE_B") || strings.Count(back.prompt, "GEMINI_REPLY") != 5 {
		t.Error("wrong rules or history on return to GLM")
	}
	if err := os.Remove(rule); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(home, "config.toml"), "")
	got := turn(helium, "default", "back-helium", true)
	check(got.prompt, "GLOBAL_RULE GLM_REPLY SELECTED_BODY", "RULE_A RULE_B RULE_C GEMINI_REPLY initial")
	check(got.instructions, "", "DEV_A DEV_B DEV_C")
	if got.session != "first" {
		t.Fatal("lost earlier agent session")
	}
	rpc.call("thread/compact/start", map[string]string{"threadId": id})
	done(false)
	got = turn(helium, "default", "compacted", false)
	check(got.prompt, "GLOBAL_RULE", "SELECTED_BODY RULE_B")
	if got.session != "checkpoint" {
		t.Fatal("old session after checkpoint")
	}
	finish()
	finish = func() {}
	rpc, finish = start()
	rpc.call("thread/resume", map[string]string{"threadId": id})
	got = turn(helium, "default", "restart", false)
	check(got.prompt, "GLOBAL_RULE", "SELECTED_BODY RULE_B")
	if got.session != "checkpoint" {
		t.Fatal("lost checkpoint on restart")
	}
	project = dir()
	write(filepath.Join(project, "workspace.txt"), "NEW_WORKSPACE")
	write(filepath.Join(project, "AGENTS.md"), "NEW_RULE")
	turn(helium, "default", "stop", false)
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("ACP request survived Stop")
	}
	got = turn(helium, "default", "retry", false)
	check(got.prompt, "GLOBAL_RULE NEW_RULE", "SELECTED_BODY RULE_B")
	if got.session != "checkpoint" || len(seen) != 0 {
		t.Fatal("stale session or duplicate execution after Stop")
	}
}
