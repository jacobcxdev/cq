package dots

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jacobcxdev/cq/internal/antigravity"
)

func TestGeminiScopeFollowsNativeSettings(t *testing.T) {
	g := testGemini(t)
	b := &cloudBridge{ctx: t.Context()}
	if _, _, err := geminiPrepare(t, g, b, `{"id":1,"method":"thread/start","params":{"model":"cq-agy-gemini-4-neon","sandbox":"danger-full-access"}}`); err != nil {
		t.Fatal(err)
	}
	g.observe([]byte(`{"id":1,"result":{"modelProvider":"cq-antigravity","cwd":"/project","sandbox":{"type":"readOnly"},"approvalPolicy":"on-request","thread":{"id":"T"}}}`))
	s := g.threads["T"].scope
	if s.sandbox != "readOnly" || !s.directReads() || s.cwd != "/project" {
		t.Fatal("ignored effective native policy")
	}
	update := `{"method":"thread/settings/updated","params":{"threadId":"T","threadSettings":{"cwd":"/project","sandboxPolicy":{"type":"workspaceWrite"},"activePermissionProfile":{"id":":workspace"},"approvalPolicy":"on-request"}}}`
	g.observe([]byte(update))
	s = g.threads["T"].scope
	if s.sandbox != "workspaceWrite" {
		t.Fatal("missing project write access")
	}
	if !s.updated(cloudHarnessObject([]byte(`{"collaborationMode":{"mode":"plan"}}`))).plan {
		t.Fatal("Plan mode permitted edits")
	}
	if s.updated(cloudHarnessObject([]byte(`{"permissions":"custom"}`))).directReads() {
		t.Fatal("expanded custom permissions")
	}
	if s.updated(cloudHarnessObject([]byte(`{"permissions":":read-only"}`))).sandbox != "readOnly" {
		t.Fatal("ignored read-only override")
	}
}

func TestGeminiProjectUsesScopedRulesAndToolPermissions(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(base, "home")
	root := filepath.Join(base, "repo")
	cwd := filepath.Join(root, "pkg")
	for _, dir := range []string{home, filepath.Join(root, ".git"), cwd} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte("rule-"+filepath.Base(dir)), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte("rule-repo"), 0600); err != nil {
		t.Fatal(err)
	}
	g := testGemini(t)
	b := &cloudBridge{ctx: t.Context(), deps: cloudStdioDependencies{environment: []string{"HOME=" + base, "CODEX_HOME=" + home}}}
	for _, policy := range []string{"readOnly", "workspaceWrite", "plan"} {
		g.run = func(ctx context.Context, _ string, req antigravity.Request, emit func(string) error) (string, error) {
			if req.Dir == cwd || !strings.Contains(req.Prompt, "rule-home") || !strings.Contains(req.Prompt, "rule-repo") || !strings.Contains(req.Prompt, "rule-pkg") || !strings.HasSuffix(req.Prompt, "TASK") {
				t.Fatal("missing scoped rules or wrong ACP directory")
			}
			for _, test := range []struct {
				kind, server, tool string
				want               bool
			}{
				{"execute", "cq", "read_file", true},
				{"execute", "cq", "apply_patch", policy != "plan"},
				{"execute", "cq", "spawn_agent", policy != "plan"},
				{"execute", "other", "read_file", false},
				{"execute", "cq", "unregistered", false},
				{"read", "cq", "read_file", false},
			} {
				raw := cloudHarnessRaw(map[string]string{"ServerName": test.server, "ToolName": test.tool})
				if req.Permission(ctx, antigravity.Permission{Kind: test.kind, RawInput: string(raw)}) != test.want {
					t.Errorf("unexpected permission %+v", test)
				}
			}
			return "saved", emit("ok")
		}
		s := geminiScope{cwd: cwd, sandbox: policy}
		if policy == "plan" {
			s.sandbox = "workspaceWrite"
			s.plan = true
		}
		native, err := new(geminiDisplayTask).nativeTools(strings.NewReader(`{"tools":[{"type":"custom","name":"apply_patch"},{"type":"function","name":"spawn_agent","parameters":{"type":"object"}}]}`))
		if err != nil {
			t.Fatal(err)
		}
		if err := g.saveSelection(policy, geminiPrefix+"gemini-4-neon", "low"); err != nil {
			t.Fatal(err)
		}
		if err := g.runTask(t.Context(), b, policy, "gemini-4-neon-low", s, geminiTask{Prompt: "TASK"}, func(string) error { return nil }, native); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{home, base, ".", ""} {
		if _, _, dir := geminiProject(path, b.deps.environment); dir != "" {
			t.Fatal("unscoped project access")
		}
	}
}

func TestGeminiInputAttachments(t *testing.T) {
	image := filepath.Join(t.TempDir(), "test.png")
	if err := os.WriteFile(image, []byte("\x89PNG\r\n\x1a\n"), 0600); err != nil {
		t.Fatal(err)
	}
	raw := cloudHarnessRaw([]any{map[string]string{"type": "localImage", "path": image}, map[string]string{"type": "mention", "name": "code", "path": "code.go"}})
	task, err := geminiInput(raw)
	if err != nil || len(task.images) != 1 || task.images[0].MIMEType != "image/png" || !strings.Contains(task.Prompt, "code.go") {
		t.Fatal("attachment missing", err)
	}
	for _, bad := range []string{`[{"type":"image","url":"https://example.org/image"}]`, `[{"type":"image","url":"data:image/png;base64,eA=="}]`, `[{"type":"skill","path":"../SKILL.md"}]`, `[{"type":"audio"}]`} {
		if _, err := geminiInput([]byte(bad)); err == nil {
			t.Fatal("accepted unsupported or invalid attachment")
		}
	}
}

func TestGeminiPlanOffersInspectionAndQuestionsOnly(t *testing.T) {
	offers := []geminiOffer{
		{Type: "function", Name: "request_user_input"},
		{Type: "function", Name: "exec_command"},
		{Type: "namespace", Name: "codex_app", Tools: []geminiOffer{{Name: "create_thread"}, {Name: "read_thread"}}},
		{Type: "namespace", Name: "mcp__unrelated", Tools: []geminiOffer{{Name: "read_thread"}}},
	}
	got := geminiPlanOffers(offers)
	if len(got) != 2 || got[0].Name != "request_user_input" || got[1].Name != "codex_app" || len(got[1].Tools) != 1 || got[1].Tools[0].Name != "read_thread" || offers[2].Tools[0].Name != "create_thread" {
		t.Fatalf("unexpected plan offers: %+v", got)
	}
}
