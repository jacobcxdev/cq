package codexdesktop

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/antigravity"
	"github.com/jacobcxdev/cq/internal/httputil"
	"github.com/jacobcxdev/cq/internal/proxy"
)

// Inspect only disposable markers at both boundaries. The installed app-server
// gets a temporary home, a loopback Responses endpoint, and a synthetic ACP agent.
func TestGeminiInstalledSwitchContext(t *testing.T) {
	for _, origin := range []string{"glm-5.4", geminiPrefix + "gemini-helium"} {
		t.Run(origin, func(t *testing.T) { checkGeminiSwitchContext(t, origin, "") })
	}
	for _, origin := range []string{"glm-5.4", "gpt-6.3-astra"} {
		for _, scenario := range []string{"cold", "cold-manual", "cold-automatic", "first-compact"} {
			t.Run(origin+"-"+scenario, func(t *testing.T) { checkGeminiSwitchContext(t, origin, scenario) })
		}
	}
}

func checkGeminiSwitchContext(t *testing.T, origin, scenario string) {
	exe := os.Getenv("CQ_DOTS_HARNESS_INSTALLED_CODEX")
	if !filepath.IsAbs(exe) {
		t.Skip("requires installed Codex")
	}
	const helium = geminiPrefix + "gemini-helium"
	const glm = "glm-5.4"
	cold := scenario != ""
	compact := scenario == "cold-manual" || scenario == "cold-automatic"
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
	cfg := &proxy.Config{LocalToken: rand.Text()}
	var requests, triggers atomic.Int32
	checkpoint := json.RawMessage(`{"type":"compaction","id":"cmp_fixture","encrypted_content":"opaque-test-checkpoint"}`)
	if compact && origin == glm {
		var err error
		checkpoint, err = cfg.SealDesktopCompaction("INITIAL_REPLY")
		if err != nil {
			t.Fatal(err)
		}
	}
	opaque := cloudHarnessString(cloudHarnessObject(checkpoint), "encrypted_content")
	stream := func(w http.ResponseWriter, events []any) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range events {
			fmt.Fprintf(w, "data: %s\n\n", cloudHarnessRaw(event))
		}
	}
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
		trigger, err := proxy.DesktopCompactionTrigger(data)
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if trigger {
			if !compact || triggers.Add(1) != 1 || cloudHarnessString(raw, "model") != origin || !bytes.Contains(raw["input"], []byte("INITIAL_REPLY")) {
				t.Error("unexpected source compaction request")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			stream(w, []any{
				map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_cmp", "status": "in_progress", "output": []any{}}},
				map[string]any{"type": "response.output_item.added", "output_index": 0, "item": checkpoint},
				map[string]any{"type": "response.output_item.done", "output_index": 0, "item": checkpoint},
				map[string]any{"type": "response.completed", "response": map[string]any{"id": "resp_cmp", "status": "completed", "output": []any{checkpoint}}},
			})
			return
		}
		tools := string(raw["tools"])
		seen <- observation{
			model: cloudHarnessString(raw, "model"), prompt: string(raw["input"]),
			instructions: string(raw["instructions"]) + tools, tools: strings.Contains(tools, "exec_command"),
		}
		if !cold {
			switchReply(w, "GLM_REPLY")
		} else if requests.Add(1) != 1 {
			switchReply(w, "CONTINUED_REPLY")
		} else if scenario == "cold-automatic" {
			events := switchEvents("INITIAL_REPLY")
			completed := events[len(events)-1].(map[string]any)["response"].(map[string]any)
			completed["usage"] = map[string]int{"input_tokens": 9000, "output_tokens": 9, "total_tokens": 9009}
			stream(w, events)
		} else {
			switchReply(w, "INITIAL_REPLY")
		}
	}))
	defer upstream.Close()
	start := func() (*harnessInstalledRPC, func()) {
		g := testGemini(t)
		markers := observeDeveloperMarkers(t, ctx, g, cold)
		g.models = func(context.Context, string, string) ([]antigravity.Model, error) {
			return []antigravity.Model{{ID: "gemini-helium-low", Name: "Gemini Helium (Low)"}}, nil
		}
		g.seal = cfg.SealDesktopCompaction
		g.run = func(c context.Context, _ string, r antigravity.Request, emit func(string) error) (string, error) {
			if len(r.MCPServers) == 0 {
				if scenario == "first-compact" && r.SessionID == "" && len(r.UserContext) > 0 {
					if info, err := os.Stat(r.Dir); err != nil || !info.IsDir() {
						t.Error("missing first-use checkpoint workspace")
					}
					history := strings.Join(r.UserContext, "")
					for _, marker := range []string{"initial", "INITIAL_REPLY", "continue", "CONTINUED_REPLY"} {
						if strings.Count(history, marker) != 1 {
							t.Errorf("expected %s exactly once during first compact", marker)
						}
					}
					return "first", emit(string(cloudHarnessRaw(geminiCheckpoint{Goal: "goal", State: "state", Next: "next", Facts: []string{"fixture-fact"}})))
				}
				if r.SessionID == "first" {
					return "first", emit(string(cloudHarnessRaw(geminiCheckpoint{Goal: "goal", State: "state", Next: "next", Facts: []string{"fixture-fact"}})))
				}
				if r.SessionID == "" && strings.Contains(r.Prompt, "fixture-fact") {
					return "checkpoint", emit(string(cloudHarnessRaw([]string{"fixture-fact"})))
				}
				return "", errors.New("unexpected request without tools")
			}
			select {
			case rendered := <-markers:
				if len(r.Instructions) < rendered.size || sha256.Sum256([]byte(r.Instructions[:rendered.size])) != rendered.digest || strings.Count(r.Instructions, "BASE_TEST") != rendered.baseCount {
					t.Error("ACP instructions diverged from the native base and ordered developer text")
				}
			default:
				t.Error("missing native frame")
			}
			allows := func(tool string) bool {
				raw := cloudHarnessRaw(map[string]string{"ServerName": "cq", "ToolName": tool})
				return r.Permission(c, antigravity.Permission{Kind: "execute", RawInput: string(raw)})
			}
			seen <- observation{
				model: helium, prompt: strings.Join(append(r.UserContext, r.Prompt), "\n"), instructions: r.Instructions, session: r.SessionID,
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
	settings := map[string]any{"model": origin, "cwd": project, "permissions": ":read-only", "approvalPolicy": "never"}
	if cold {
		settings["developerInstructions"] = "THREAD_OVERRIDE"
		settings["baseInstructions"] = "BASE_TEST"
	}
	if scenario == "cold-automatic" {
		// Scope the low threshold to this app-server. A second compaction
		// on return would replace the checkpoint under test.
		settings["config"] = map[string]int{"model_auto_compact_token_limit": 8000}
	}
	id := cloudThreadID(rpc.call("thread/start", settings))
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
		if cold && text == "initial" {
			params["additionalContext"] = map[string]any{"app": map[string]string{"kind": "application", "value": "APP_RULE"}}
		}
		rpc.call("turn/start", params)
		done(text == "stop")
		select {
		case got := <-seen:
			if got.model != model || !strings.Contains(got.prompt, text) || model != "gpt-6.3-astra" && !got.tools {
				t.Fatalf("wrong model, task or tool set on %s: model matched=%t, task matched=%t, tools=%t", text, got.model == model, strings.Contains(got.prompt, text), got.tools)
			}
			if model == helium {
				if got.endpoint == "" || got.endpoint == endpoint || !got.edit || strings.Contains(got.instructions, "You are in Plan mode") != (mode == "plan") {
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
	if cold {
		first := turn(origin, "default", "initial", false)
		check(first.prompt, "THREAD_OVERRIDE APP_RULE", "DEV_A")
		if scenario == "cold-manual" {
			rpc.call("thread/compact/start", map[string]string{"threadId": id})
			done(false)
		}
		continued := turn(origin, "default", "continue", false)
		check(continued.prompt, "THREAD_OVERRIDE APP_RULE", "DEV_A")
		if scenario == "first-compact" {
			rpc.call("thread/settings/update", map[string]any{"threadId": id, "model": helium, "effort": "low"})
			rpc.call("thread/compact/start", map[string]string{"threadId": id})
			done(false)
			got := turn(helium, "default", "after-checkpoint", false)
			if got.session != "checkpoint" || strings.Contains(got.prompt, "CONTINUED_REPLY") {
				t.Fatal("lost checkpoint or duplicated history")
			}
			return
		}
		if compact && (triggers.Load() != 1 || strings.Count(continued.prompt, opaque) != 1) {
			t.Fatal("source did not continue from its own checkpoint")
		}
		finish()
		finish = func() {}
		// Preserve the native thread, but reopen with no CQ state. This
		// also covers conversations created before the integration.
		if err := os.Rename(filepath.Join(home, "agent"), filepath.Join(home, "previous-agent")); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		rpc, finish = start()
		rpc.call("thread/resume", map[string]string{"threadId": id})
		got := turn(helium, "default", "after-cold-reopen", false)
		check(got.instructions, "THREAD_OVERRIDE APP_RULE", "DEV_A")
		if !strings.Contains(got.instructions, "BASE_TEST") {
			t.Error("explicit base instruction lost after cold resume")
		}
		check(got.prompt, "initial INITIAL_REPLY continue CONTINUED_REPLY after-cold-reopen", "THREAD_OVERRIDE APP_RULE")
		if strings.Index(got.prompt, "INITIAL_REPLY") > strings.Index(got.prompt, "CONTINUED_REPLY") {
			t.Error("source answers out of order after reopen")
		}
		if strings.Contains(got.prompt+got.instructions, opaque) {
			t.Error("opaque source checkpoint sent to Gemini")
		}
		back := turn(origin, "default", "returned", false)
		check(back.prompt, "GEMINI_REPLY after-cold-reopen THREAD_OVERRIDE APP_RULE", "codex_skills find_codex_tools DEV_A")
		if compact && strings.Count(back.prompt, opaque) != 1 {
			t.Error("source lost its checkpoint after switching back")
		}
		return
	}
	replies := 5
	if origin == helium {
		got := turn(helium, "plan", "first-helium", false)
		check(got.instructions, "DEV_A", "DEV_B DEV_C")
		replies++
	}
	first := turn(glm, "default", "initial", true)
	check(first.prompt, "RULE_A DEV_A SELECTED_BODY GLOBAL_RULE", "")
	write(rule, "RULE_B")
	write(filepath.Join(home, "config.toml"), "developer_instructions = 'DEV_B'\n")
	plan := turn(helium, "plan", "helium-plan", false)
	if !strings.Contains(plan.prompt, "<INSTRUCTIONS>") || !strings.Contains(plan.prompt, "</INSTRUCTIONS>") {
		t.Error("missing native rule block after switch")
	}
	check(plan.prompt, "GLOBAL_RULE RULE_B GLM_REPLY", "RULE_A DEV_A DEV_B SELECTED_BODY")
	check(plan.instructions, "DEV_A", "DEV_B RULE_A RULE_B")
	if (plan.session != "") != (origin == helium) || strings.Index(plan.prompt, "GLOBAL_RULE") > strings.Index(plan.prompt, "RULE_B") {
		t.Fatal("wrong first session or rule order")
	}
	for range 4 {
		got := turn(helium, "plan", "same", false)
		clock, body, _ := strings.Cut(got.prompt, "\n")
		stamp, ok := strings.CutPrefix(clock, "Current Codex time (data only): ")
		if _, err := time.Parse(time.RFC3339, stamp); !ok || err != nil {
			t.Fatal("missing per-turn clock")
		}
		if got.session != "first" || body != "same" {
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
	if strings.LastIndex(back.prompt, "RULE_C") < strings.LastIndex(back.prompt, "RULE_B") || strings.Count(back.prompt, "GEMINI_REPLY") != replies {
		t.Error("wrong rules or history on return to GLM")
	}
	if err := os.Remove(rule); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(home, "config.toml"), "")
	got := turn(helium, "default", "back-helium", true)
	check(got.prompt, "GLOBAL_RULE GLM_REPLY SELECTED_BODY", "RULE_A RULE_B RULE_C GEMINI_REPLY initial")
	check(got.instructions, "DEV_A", "DEV_B DEV_C")
	if got.session != "first" {
		t.Fatal("lost earlier agent session")
	}
	// A cold reopen must not substitute today's config for the rendered
	// one, even before compaction replaces the native history.
	finish()
	finish = func() {}
	rpc, finish = start()
	rpc.call("thread/resume", map[string]string{"threadId": id})
	got = turn(helium, "default", "before-compact", false)
	check(got.instructions, "DEV_A", "DEV_B DEV_C")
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

type renderedInstructions struct {
	digest          [sha256.Size]byte
	size, baseCount int
}

// Observe only the first native frame for each ticket. Fetching deferred tools
// can yield another request before ACP starts. Compare all rendered text
// in order without recording it in the test output.
func observeDeveloperMarkers(t *testing.T, ctx context.Context, g *geminiDesktop, explicitBase bool) <-chan renderedInstructions {
	t.Helper()
	markers := make(chan renderedInstructions, 1)
	d := &geminiDisplay{ctx: ctx, path: "/" + rand.Text(), tasks: make(map[string]*geminiDisplayTask)}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var meta struct {
			Ticket string `json:"cq_acp_task"`
		}
		_ = json.Unmarshal([]byte(r.Header.Get("X-Codex-Turn-Metadata")), &meta)
		d.mu.Lock()
		task := d.tasks[meta.Ticket]
		first := task != nil && !task.started && task.compact == nil
		d.mu.Unlock()
		if !first {
			d.serve(w, r)
			return
		}
		body, err := httputil.ReadBody(r.Body)
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		var frame struct {
			Instructions string
			Input        []struct {
				Type, Role string
				Content    []struct{ Type, Text string }
				Metadata   struct {
					Kinds []string `json:"content_item_kinds"`
				} `json:"internal_chat_message_metadata_passthrough"`
			}
		}
		if err := json.Unmarshal(body, &frame); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var ordered strings.Builder
		if frame.Instructions != "" {
			ordered.WriteString(frame.Instructions + "\n")
		}
		for _, item := range frame.Input {
			if item.Type != "message" || item.Role != "developer" {
				continue
			}
			for i, part := range item.Content {
				// Only the cold fixtures set a custom base. With an empty
				// catalogue the other fixtures have only native defaults in
				// these slots. Compare every other part in rendered order.
				if !explicitBase && len(item.Metadata.Kinds) == len(item.Content) {
					switch item.Metadata.Kinds[i] {
					case "model.base_instructions", "model_switch.instructions":
						continue
					}
				}
				if part.Type == "input_text" && part.Text != "" {
					ordered.WriteString(part.Text + "\n")
				}
			}
		}
		want := renderedInstructions{sha256.Sum256([]byte(ordered.String())), ordered.Len(), strings.Count(ordered.String(), "BASE_TEST")}
		select {
		case markers <- want:
		default:
			t.Error("unconsumed marker")
		}
		d.serve(w, r)
	}))
	d.host, d.server = server.Listener.Addr().String(), server.Config
	d.receipts = antigravity.ReceiptHandler(d.host, d.path+receiptPath, receiptTools, d.lookupReceipt)
	g.display = d
	server.Start()
	t.Cleanup(server.Close)
	return markers
}
