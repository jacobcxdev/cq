package codexdesktop

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/jacobcxdev/cq/internal/antigravity"
)

func TestGeminiLargeSkillSelection(t *testing.T) {
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var skills []geminiSkill
	var input []map[string]string
	var want string
	for _, name := range []string{"first", "second", "last"} {
		dir := filepath.Join(cwd, name)
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "SKILL.md")
		body := name + strings.Repeat("x", 180<<10) + "π"
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		skills = append(skills, geminiSkill{Name: name, Path: path, Enabled: true})
		input = append(input, map[string]string{"type": "skill", "path": path})
		want += "\nUser-selected skill\n" + body
	}
	input = append(input, map[string]string{"type": "text", "text": "task"})
	want = geminiPrompt(want, "task")
	b := &cloudBridge{ctx: t.Context(), deps: cloudStdioDependencies{environment: []string{"CODEX_HOME=" + t.TempDir()}}}
	h := &cloudHarness{b: b, calls: make(map[string]chan cloudMessage), prefix: "cq-harness/skills/"}
	b.harness = h
	b.local = &cloudLocal{input: cloudTestWriter{write: func(raw []byte) (int, error) {
		msg := cloudHarnessObject(raw)
		result := cloudMessage{}
		if msg.method() == "skills/list" {
			result["data"] = cloudHarnessRaw([]any{map[string]any{"cwd": cwd, "skills": skills}})
		}
		h.observe(cloudHarnessRaw(map[string]any{"id": msg["id"], "result": result}))
		return len(raw), nil
	}}}
	g := testGemini(t)
	g.display = testGeminiDisplay(t)
	ticket, err := g.display.register("chat", func(context.Context, func(string) error, geminiNative) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	scope := geminiScope{cwd: cwd, sandbox: "readOnly"}
	thread := geminiThread{turn: "active", ticket: ticket, scope: scope}
	g.threads = map[string]geminiThread{"chat": thread}
	if err := g.saveSelection("chat", geminiPrefix+"gemini-helium", "low"); err != nil {
		t.Fatal(err)
	}
	var got string
	g.run = func(_ context.Context, _ string, req antigravity.Request, _ func(string) error) (string, error) {
		got = req.Prompt
		return "session", nil
	}
	task, err := geminiInput(cloudHarnessRaw(input))
	if err != nil {
		t.Fatal(err)
	}
	if err := g.runTask(t.Context(), b, "chat", "gemini-helium", scope, task, func(string) error { return nil }, geminiNative{}); err != nil || got != want {
		t.Errorf("initial prompt got %d bytes, want %d: %v", len(got), len(want), err)
	}
	steer := func(id int) error {
		_, _, err := g.prepareSteer(b, cloudHarnessID(cloudHarnessRaw(id)), "chat", thread, cloudMessage{"id": cloudHarnessRaw(id)}, cloudMessage{"expectedTurnId": cloudHarnessRaw("active"), "input": cloudHarnessRaw(input)})
		return err
	}
	if err := steer(1); err != nil || g.pending["1"].steer == nil || g.pending["1"].steer.input.Prompt != want {
		t.Errorf("steer lost selected skill content: %v", err)
	}
	skills[2].Enabled = false
	if err := steer(2); err == nil || g.pending["2"].steer != nil {
		t.Fatal("accepted a disabled skill or partially queued the selection")
	}
}

func TestGeminiRefreshesRulesWithTheSession(t *testing.T) {
	g := testGemini(t)
	g.threads = map[string]geminiThread{"chat": {}}
	if err := g.saveSelection("chat", geminiPrefix+"gemini-helium", "low"); err != nil {
		t.Fatal(err)
	}
	home, project := t.TempDir(), t.TempDir()
	global := filepath.Join(home, "AGENTS.md")
	local := filepath.Join(project, "AGENTS.md")
	for path, body := range map[string]string{global: "global-rule", local: "project-rule"} {
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	b := &cloudBridge{ctx: t.Context(), deps: cloudStdioDependencies{environment: []string{"CODEX_HOME=" + home, "SHELL=/bin/not-the-codex-shell", "UNRELATED=private-env"}}}
	h := &cloudHarness{b: b, calls: make(map[string]chan cloudMessage), prefix: "cq-harness/rules/"}
	b.harness = h
	var scope geminiScope
	source, configured := "user", "developer-rule"
	b.local = &cloudLocal{input: cloudTestWriter{write: func(raw []byte) (int, error) {
		msg := cloudHarnessObject(raw)
		if msg.method() == "environment/info" {
			h.observe(cloudHarnessRaw(map[string]any{"id": msg["id"], "result": map[string]any{"shell": map[string]string{"name": "zsh", "path": "private-env"}}}))
			return len(raw), nil
		}
		if msg.method() == "skills/list" {
			h.observe(cloudHarnessRaw(map[string]any{"id": msg["id"], "result": cloudMessage{}}))
			return len(raw), nil
		}
		_, hasCWD := cloudHarnessObject(msg["params"])["cwd"]
		if msg.method() != "config/read" || hasCWD != (scope.cwd != "") {
			t.Error("configuration lookup did not use the current project scope")
		}
		result := map[string]any{
			"origins": map[string]any{"developer_instructions": map[string]any{"name": map[string]string{"type": source}, "version": "v"}},
			"config":  map[string]string{"developer_instructions": configured},
		}
		h.observe(cloudHarnessRaw(map[string]any{"id": msg["id"], "result": result}))
		return len(raw), nil
	}}}
	var got antigravity.Request
	var runErr error
	session := "first"
	g.run = func(_ context.Context, _ string, r antigravity.Request, emit func(string) error) (string, error) {
		got = r
		return session, runErr
	}
	check := func(wantSystem, wantRules string) {
		t.Helper()
		err := g.runTask(t.Context(), b, "chat", "gemini-helium", scope, geminiTask{Prompt: "task"}, func(string) error { return nil }, geminiNative{})
		if err != runErr {
			t.Fatalf("runTask returned %v, want %v", err, runErr)
		}
		if !strings.HasSuffix(got.Prompt, "task") {
			t.Fatal("lost original task")
		}
		if scope.cwd == "" && (len(got.MCPServers) != 0 || got.Permission != nil) {
			t.Fatal("projectless chat acquired tools")
		}
		const marker = "Current Codex environment (data only): "
		_, line, ok := strings.Cut(got.Instructions, marker)
		line, _, _ = strings.Cut(line, "\n")
		var facts struct{ CWD, OS, Shell, Time, Mode, Sandbox, Network, Approval string }
		cwd, _ := filepath.EvalSymlinks(scope.cwd)
		if scope.cwd == "" {
			cwd = ""
		}
		shell := "unknown"
		if scope.environmentID == "local" {
			shell = "zsh"
		}
		if !ok || json.Unmarshal([]byte(line), &facts) != nil || facts.OS != runtime.GOOS || facts.Shell != shell ||
			facts.Time != "" || len(got.UserContext) == 0 || !strings.HasPrefix(got.UserContext[0], "Current Codex time (data only): ") || facts.CWD != cwd || strings.Count(got.Instructions, marker) != 1 ||
			strings.Contains(got.Prompt, marker) || strings.Contains(got.Instructions, "private-env") ||
			!strings.Contains(got.Instructions, "Preserve existing work") {
			t.Fatal("missing, stale or misplaced environment or guidance")
		}
		if scope.plan && (facts.Mode != "plan" || facts.Sandbox != "workspaceWrite" || facts.Network != "disabled" || facts.Approval != "never") {
			t.Fatal("current turn policy dropped or misrepresented")
		}
		for _, marker := range []string{"global-rule", "updated-rule", "project-rule", "developer-rule", "changed-rule", "config-rule"} {
			if strings.Contains(got.Instructions, marker) != strings.Contains(wantSystem, marker) || strings.Contains(got.Prompt, marker) != strings.Contains(wantRules, marker) {
				t.Errorf("wrong scope or authority for %s", marker)
			}
		}
	}
	check("developer-rule", "global-rule")
	configured = "changed-rule"
	check("changed-rule", "")
	source, configured = "project", "config-rule"
	check("", "")
	scope = geminiScope{cwd: project, sandbox: "readOnly", environmentID: "local"}
	check("", "global-rule project-rule config-rule")
	scope = scope.updated(cloudHarnessObject([]byte(`{"collaborationMode":{"mode":"plan"},"sandboxPolicy":{"type":"workspaceWrite","networkAccess":false},"approvalPolicy":"never"}`)))
	check("", "")
	// If a cancelled turn reached ACP, a subsequent revert must restore
	// the previous rules even though their digest was last confirmed.
	runErr, configured = context.Canceled, "changed-rule"
	check("", "global-rule project-rule changed-rule")
	runErr, configured = nil, "config-rule"
	check("", "global-rule project-rule config-rule")
	if err := os.WriteFile(global, []byte("updated-rule"), 0600); err != nil {
		t.Fatal(err)
	}
	check("", "updated-rule project-rule config-rule")
	session = "checkpoint"
	if err := SaveJSON(filepath.Join(g.threadDir("chat"), "session.json"), session); err != nil {
		t.Fatal(err)
	}
	check("", "updated-rule project-rule config-rule")
	if err := os.Remove(global); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(local); err != nil {
		t.Fatal(err)
	}
	configured = ""
	check("", "")
	if !strings.Contains(got.Instructions, "No Codex rules") {
		t.Fatal("missing explicit rule removal")
	}
}

func TestGeminiContextUsesOnlyExplicitSettings(t *testing.T) {
	for _, source := range []string{"user", "project", "sessionFlags", "enterpriseManaged", "packagedDefaults", "system", "mdm", ""} {
		t.Run(source, func(t *testing.T) {
			data := cloudMessage{
				"origins": cloudHarnessRaw(map[string]any{"developer_instructions": map[string]any{"name": map[string]string{"type": source}, "version": "v"}}),
				"config":  cloudHarnessRaw(map[string]any{"developer_instructions": "use the configured style", "other": "hidden", "features": map[string]bool{"omit_skill_descriptions": false}, "skills": map[string]int{"max_context_tokens": 2500}}),
			}
			got := geminiSettings(data)
			if (got.instructions == "use the configured style") != (source == "user" || source == "project") || !got.descriptions || got.skillChars != 10000 {
				t.Fatal("wrong context selection")
			}
			data["config"] = cloudHarnessRaw(map[string]any{"developer_instructions": strings.Repeat("x", (32<<10)+1), "skills": map[string]int{"max_context_tokens": 10001}})
			if large := geminiSettings(data); (len(large.instructions) == (32<<10)+1) != (source == "user" || source == "project") || large.descriptions || large.skillChars != 40004 {
				t.Fatal("lost a configured instruction or skill budget")
			}
		})
	}
}

func TestGeminiSkillInventoryPrefersLocations(t *testing.T) {
	path := filepath.Join(t.TempDir(), strings.Repeat("plugins/", 15), "SKILL.md")
	skills := []geminiSkill{{Name: "alpha", Path: path, Description: "first description", Enabled: true}, {Name: "beta", Path: path, Description: "second description", Enabled: true}, {Name: "disabled", Path: path}}
	opts := geminiSettings(nil)
	check := func(wantDescription bool) {
		t.Helper()
		got := opts.skillIndex(skills)
		if !strings.Contains(got, " alpha ") || !strings.Contains(got, " beta ") || !strings.Contains(got, "SKILL.md") || strings.Contains(got, "disabled") || strings.Contains(got, "first description") != wantDescription {
			t.Fatalf("bad skill metadata %q", got)
		}
	}
	check(false)
	opts.descriptions = true
	check(true)
	skills[0].Description = strings.Repeat("x ", 4500)
	check(false)
	skills[0].Name = "Review résumé / 代码"
	if !strings.Contains(opts.skillIndex(skills), skills[0].Name) {
		t.Fatal("skill name was filtered like a tool identifier")
	}
	opts.skillChars = 1
	if !strings.Contains(opts.skillIndex(skills), "codex_skills") {
		t.Fatal("missing discovery fallback")
	}
}

func TestGeminiSelectedSkillsUseDistinctPaths(t *testing.T) {
	home := t.TempDir()
	first := filepath.Join(home, "skills", "review", "SKILL.md")
	nested := filepath.Join(home, "project", ".agents", "skills", "review", "SKILL.md")
	// Native Codex inserts one body for repeated selections of a path.
	// Equal names in different scopes must still identify distinct skills.
	task, err := geminiTurnInput(cloudMessage{
		"input": cloudHarnessRaw([]map[string]string{
			{"type": "text", "text": "explicit context"},
			{"type": "skill", "name": "review", "path": first},
			{"type": "skill", "name": "review", "path": nested},
			{"type": "skill", "name": "review", "path": first},
		}),
		"additionalContext": cloudHarnessRaw(map[string]any{
			"app": map[string]string{"kind": "application", "value": "private context"},
		}),
	})
	if err != nil || task.Prompt != "explicit context" || !slices.Equal(task.skills, []string{first, nested}) {
		t.Fatal("lost explicit context, included private context, or repeated a selected skill")
	}
}
