package codexdesktop

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/antigravity"
)

// Exercise the actual native renderer and the final ACP request. Only
// synthetic markers in a temporary home, no provider calls or real sessions.
func TestGeminiInstalledNativeInput(t *testing.T) {
	exe := os.Getenv("CQ_DOTS_HARNESS_INSTALLED_CODEX")
	if !filepath.IsAbs(exe) {
		t.Skip("requires installed Codex")
	}
	for _, mode := range []string{"home", "default", "override", "empty"} {
		t.Run(mode, func(t *testing.T) {
			checkGeminiNativeInput(t, exe, mode)
		})
	}
}

// Each case starts three app servers. One slow startup on Windows should
// not consume a later case's deadline or share a restored model catalogue.
func checkGeminiNativeInput(t *testing.T, exe, mode string) {
	t.Helper()
	home, project := t.TempDir(), t.TempDir()
	for file, value := range map[string]string{filepath.Join(home, "config.toml"): "developer_instructions = 'HOME_TEST'\n", filepath.Join(project, "AGENTS.md"): "PROJECT_TEST"} {
		if err := os.WriteFile(file, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	seen := make(chan antigravity.Request, 1)
	open := func() (*harnessInstalledRPC, func()) {
		g := testGemini(t)
		g.models = func(context.Context, string, string) ([]antigravity.Model, error) {
			return []antigravity.Model{{ID: "gemini-helium-low", Name: "Gemini Helium (Low)"}}, nil
		}

		g.run = func(_ context.Context, _ string, r antigravity.Request, emit func(string) error) (string, error) {
			seen <- r
			return "session", emit("ACK_TEST")
		}
		return geminiInstalledBridgeWithAgent(t, ctx, home, exe, "http://127.0.0.1:1", g)
	}
	const model = geminiPrefix + "gemini-helium"
	writeGeminiModelCache(t, filepath.Join(home, "models_cache.json"), []byte(`{"models":[{"slug":"gpt-6.3-astra","priority":1,"visibility":"list","model_messages":{"instructions_template":"TEMPLATE_TEST"}}]}`))
	rpc, finish := open()
	params := map[string]any{"cwd": project, "permissions": ":read-only", "approvalPolicy": "never", "model": model, "baseInstructions": "BASE_TEST"}
	if mode == "default" {
		delete(params, "baseInstructions")
	} else if mode != "home" {
		params["developerInstructions"] = ""
	}
	if mode == "override" {
		params["developerInstructions"] = "THREAD_TEST"
	}
	id := cloudThreadID(rpc.call("thread/start", params))
	for i, app := range []string{"CLIENT_TEST", "SECOND_TEST", "CLIENT_TEST", "resume", "clear", "resume"} {
		if app == "resume" {
			finish()
			rpc, finish = open()
			rpc.call("thread/resume", map[string]string{"threadId": id})
		}
		p := map[string]any{"threadId": id, "effort": "low", "input": []map[string]string{{"type": "text", "text": "REPEATED_TEST"}}}
		if i < 3 {
			p["additionalContext"] = map[string]any{"app": map[string]string{"kind": "application", "value": app}, "other": map[string]string{"kind": "untrusted", "value": "UNTRUSTED_TEST"}}
		}
		if app == "clear" {
			p["additionalContext"] = map[string]any{}
		}
		rpc.call("turn/start", p)
		for rpc.next().Method != "turn/completed" {
		}
		var got antigravity.Request
		select {
		case got = <-seen:
		default:
			t.Fatal("missing ACP request")
		}
		for marker, want := range map[string]bool{"HOME_TEST": mode == "home" || mode == "default", "TEMPLATE_TEST": false, "THREAD_TEST": mode == "override", "UNTRUSTED_TEST": false, "BASE_TEST": mode != "default", "PROJECT_TEST": false, "REPEATED_TEST": false} {
			count := strings.Count(got.Instructions, marker)
			if (count == 1) != want || count > 1 {
				t.Errorf("%s turn %d incorrect developer marker %s count=%d", mode, i, marker, count)
			}
		}
		var sequence []string
		for _, part := range strings.Split(got.Instructions, "<app>")[1:] {
			if before, _, ok := strings.Cut(part, "</app>"); ok {
				sequence = append(sequence, before)
			}
		}
		want := []string{"CLIENT_TEST", "CLIENT_TEST SECOND_TEST", "CLIENT_TEST SECOND_TEST CLIENT_TEST", "CLIENT_TEST SECOND_TEST CLIENT_TEST", "CLIENT_TEST SECOND_TEST CLIENT_TEST", "CLIENT_TEST SECOND_TEST CLIENT_TEST"}[i]
		if strings.Join(sequence, " ") != want {
			t.Errorf("%s turn %d lost application chronology, got %d parts", mode, i, len(sequence))
		}
		if got.Prompt != "REPEATED_TEST" {
			t.Errorf("%s turn %d user input changed", mode, i)
		}
		if len(got.UserContext) == 0 || !strings.HasPrefix(got.UserContext[0], "Current Codex time (data only): ") {
			t.Fatal("missing turn time")
		}
		got.UserContext = got.UserContext[1:]
		if i == 0 {
			if len(got.UserContext) != 2 || !strings.Contains(got.UserContext[0], "PROJECT_TEST") || !strings.HasPrefix(got.UserContext[1], "<environment_context>") {
				t.Errorf("%s native context count=%d", mode, len(got.UserContext))
			}
		} else if app != "resume" && len(got.UserContext) != 0 {
			t.Error("repeated context")
		}
	}
	finish()
}

func TestGeminiNativeDeveloperSequence(t *testing.T) {
	const body = `{"instructions":"BASE","input":[
		{"type":"message","role":"developer","content":[{"type":"input_text","text":"A"},{"type":"input_text","text":"APP"}]},
		{"type":"message","role":"user","content":[{"type":"input_text","text":"U"}]},
		{"type":"reasoning","encrypted_content":"OPAQUE"},
		{"type":"message","role":"developer","encrypted_content":"OPAQUE","content":[{"type":"input_text","text":"B"},{"type":"output_text","text":"OTHER"}]},
		{"type":"message","role":"system","content":[{"type":"input_text","text":"SYSTEM"}]},
		{"type":"function_call_output","role":"developer","content":[{"type":"input_text","text":"TOOL"}]},
		{"type":"message","role":"developer","content":[{"type":"input_text","text":"A"}]},
		{"type":"message","role":"user","content":[{"type":"input_text","text":"V"}]}
	]}`
	got, err := new(geminiDisplayTask).nativeTools(strings.NewReader(body))
	if err != nil || got.base != "BASE" || !slices.Equal(got.rendered, []geminiInstruction{{text: "A"}, {text: "APP"}, {text: "B"}, {text: "A"}}) || !slices.Equal(got.blocks.text, []string{"V"}) {
		t.Fatal("lost ordered developer text or mixed other roles into the instructions")
	}
}

func TestGeminiNativeLargeUserBlocks(t *testing.T) {
	cwd := t.TempDir()
	doc := strings.Repeat("x", 150<<10) + "π"
	path := filepath.Join(cwd, "AGENTS.md")
	if err := os.WriteFile(path, []byte(doc), 0600); err != nil {
		t.Fatal(err)
	}
	scope := geminiScope{environmentID: "local", cwd: cwd, roots: cloudHarnessRaw([]string{cwd}), sandbox: "readOnly", instructionSources: []string{path}}
	budget := len(doc)
	set, err := scope.loadInstructions("", cwd, cwd, &budget)
	if err != nil {
		t.Fatal(err)
	}
	rules := "# AGENTS.md instructions\n\n<INSTRUCTIONS>\n" + doc + "\n</INSTRUCTIONS>"
	env := "<environment_context><cwd>" + cwd + "</cwd><shell>zsh</shell><filesystem><workspace_roots><root>" + cwd + "</root></workspace_roots></filesystem>" + strings.Repeat(" ", 130<<10) + "</environment_context>"
	user := func(parts ...string) geminiInputItem {
		var content []map[string]string
		for _, part := range parts {
			content = append(content, map[string]string{"type": "input_text", "text": part})
		}
		return geminiInputItem{Type: "message", Role: "user", Content: cloudHarnessRaw(content)}
	}
	for _, task := range []string{"small", strings.Repeat("a", 1<<20) + "π"} {
		got := geminiBlocks([]geminiInputItem{user(env, rules), user(task, "last")})
		if !slices.Equal(got.text, []string{task, "last"}) || !got.envFirst || got.environment != env || got.rules != rules {
			t.Errorf("lost native block or ordering with %d task bytes", len(task))
			continue
		}
		if !got.matchesRules(set, scope, cwd) || !got.matchesEnvironment(scope, cwd, "zsh") {
			t.Fatal("rejected a matching large block")
		}
		got.rules = strings.Replace(got.rules, "π", "other", 1)
		if got.matchesRules(set, scope, cwd) || got.matchesEnvironment(scope, cwd, "bash") {
			t.Fatal("accepted changed instructions or environment")
		}
	}
}

func TestGeminiNativeEnvironmentBoundaries(t *testing.T) {
	cwd := t.TempDir()
	s := geminiScope{environmentID: "local", cwd: cwd, roots: cloudHarnessRaw([]string{cwd}), sandbox: "readOnly"}
	body := "<environment_context><cwd>" + cwd + "</cwd><shell>zsh</shell><filesystem><workspace_roots><root>" + cwd + "</root></workspace_roots><permission_profile type=\"managed\"><file_system type=\"restricted\"><entry access=\"read\"><special>:root</special></entry></file_system></permission_profile></filesystem></environment_context>"
	item := func(role, text string) geminiInputItem {
		return geminiInputItem{Type: "message", Role: role, Content: cloudHarnessRaw([]map[string]string{{"type": "input_text", "text": text}})}
	}
	current := item("user", "again")
	env := item("user", body)
	frames := []geminiInputItem{current, item("assistant", "ok"), env, current}
	b := geminiBlocks(frames)
	if !b.matchesEnvironment(s, cwd, "zsh") || b.environment != body || len(b.text) != 1 || b.text[0] != "again" {
		t.Fatal("lost native context or repeated task")
	}
	if geminiBlocks([]geminiInputItem{env, item("assistant", "ok"), current}).environment != "" {
		t.Fatal("replayed historical environment")
	}
	for _, bad := range []string{
		body + body, strings.Replace(body, "<cwd>", "<other>extra</other><cwd>", 1),
		strings.Replace(body, "zsh", "powershell", 1), strings.Replace(body, "read", "write", 1),
		strings.Replace(body, "managed", "disabled", 1), strings.Replace(body, "<root>", "<root>wrong", 1),
		strings.Replace(body, "<shell>", "<shell info=\"extra\">", 1),
	} {
		if (geminiUserBlocks{environment: bad}).matchesEnvironment(s, cwd, "zsh") {
			t.Error("accepted incompatible environment")
		}
	}
	s.profile = "private-profile"
	if b.matchesEnvironment(s, cwd, "zsh") {
		t.Fatal("custom policy projected from legacy sandbox")
	}
}

func TestGeminiNativeRulesAcrossRepresentations(t *testing.T) {
	g := testGemini(t)
	g.threads = map[string]geminiThread{"chat": {}}
	if err := g.saveSelection("chat", geminiPrefix+"gemini-helium", "low"); err != nil {
		t.Fatal(err)
	}
	var requests []antigravity.Request
	g.run = func(_ context.Context, _ string, r antigravity.Request, _ func(string) error) (string, error) {
		requests = append(requests, r)
		return "session", nil
	}
	native := geminiUserBlocks{environment: "native environment", rules: "native rules"}
	for _, b := range []geminiUserBlocks{native, {}, native} {
		if err := g.executeWithContext(t.Context(), "chat", antigravity.Request{Prompt: "again"}, "same file", b, func(string) error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	if len(requests) != 3 || len(requests[0].UserContext) != 2 || requests[0].UserContext[0] != native.rules || requests[0].UserContext[1] != native.environment {
		t.Fatal("wrong context order")
	}
	for _, r := range requests[1:] {
		if len(r.UserContext) != 0 || r.Prompt != "again" {
			t.Error("repeated unchanged rules or environment")
		}
	}
}

func TestGeminiNativePlainInput(t *testing.T) {
	for _, input := range []string{`"not an instruction"`, `null`, `[{"type":"message","role":"developer","content":"not a typed part"}]`} {
		got, err := new(geminiDisplayTask).nativeTools(strings.NewReader(`{"tools":[{"type":"function","name":"exec_command","parameters":{"type":"object"}}],"input":` + input + `}`))
		if err != nil || !got.hasTool("exec_command") || len(got.blocks.text) != 0 || len(got.rendered) != 0 || got.blocks.rules != "" || got.blocks.environment != "" {
			t.Fatal("untyped input altered the authorised tool catalogue or supplied instructions")
		}
	}
}

func TestGeminiEnvironmentChildren(t *testing.T) {
	for _, tc := range []struct {
		content string
		valid   bool
	}{
		{`<subagents><agent name="/root/a"/><agent name="/root/a/b"/></subagents>`, true},
		{`<subagents><agent name="/root/a" scope="full"/></subagents>`, false},
		{`<filesystem><agent name="/root/a"/></filesystem>`, false},
		{`<subagents><agent name="bad"/></subagents>`, false},
	} {
		if geminiEnvironmentXML("<environment_context>"+tc.content+"</environment_context>", "readOnly") != tc.valid {
			t.Fatal(tc.content)
		}
	}
}

func TestGeminiNativeInstructionSelection(t *testing.T) {
	home, root := t.TempDir(), t.TempDir()
	source := filepath.Join(root, "AGENTS.md")
	full := strings.Repeat("x", 32<<10-1) + "π final"
	if err := os.WriteFile(filepath.Join(home, "AGENTS.md"), []byte("not selected\x00"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(source, []byte(full), 0600); err != nil {
		t.Fatal(err)
	}
	scope := geminiScope{cwd: root, instructionSources: []string{source}}
	set, err := scope.loadInstructions(home, root, root, nil)
	if err != nil || len(set.Documents) != 1 || set.Documents[0].Text != full[:32<<10-1] {
		t.Fatal("unselected global file or partial rune blocked bounded project context")
	}
	native := geminiUserBlocks{rules: "# AGENTS.md instructions for " + root + "\n\n<INSTRUCTIONS>\n" + full + "\n</INSTRUCTIONS>"}
	if native.matchesRules(set, scope, root) {
		t.Fatal("accepted a native wrapper beyond the project limit")
	}
	settings := geminiSettings(cloudHarnessObject([]byte(`{"config":{"project_doc_max_bytes":65536}}`)))
	set, err = scope.loadInstructions(home, root, root, settings.projectBytes)
	if err != nil || !native.matchesRules(set, scope, root) {
		t.Fatal("accepted native budget did not preserve selected instructions")
	}
	scope.instructionSources = []string{}
	set, err = scope.loadInstructions(home, root, root, nil)
	if err != nil || set.Text != "" || len(set.Documents) != 0 {
		t.Fatal("empty selection loaded instructions")
	}
}
