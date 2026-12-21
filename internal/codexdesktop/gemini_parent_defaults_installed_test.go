package codexdesktop

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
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
)

// Desktop may open a chat before asking for the picker. Keep the native
// selection on both ID-only resumes and those carrying the rollout path.
func TestGeminiInstalledDesktopParentDefaults(t *testing.T) {
	exe := os.Getenv("CQ_DOTS_HARNESS_INSTALLED_CODEX")
	if !filepath.IsAbs(exe) {
		t.Skip("requires the installed Codex app server")
	}
	for _, scenario := range []string{"explicit", "configured", "builtin", "resume", "resume-path", "overflow"} {
		t.Run(scenario, func(t *testing.T) {
			checkGeminiParentDefault(t, exe, scenario)
		})
	}
}

func checkGeminiParentDefault(t *testing.T, exe, scenario string) {
	const child = geminiPrefix + "gemini-helium"
	const luna = "gpt-5.6-luna"
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	home, cwd := t.TempDir(), t.TempDir()
	config := "[features.multi_agent_v2]\nenabled = true\nexpose_spawn_agent_model_overrides = true\n"
	if scenario != "builtin" {
		// The explicit model and the resumed model each outrank the default.
		model := luna
		if scenario == "resume" {
			model = geminiAstra
		}
		config = fmt.Sprintf("model = %q\n", model) + config
	}
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	open := map[string]any{"cwd": cwd, "modelProvider": nil, "approvalPolicy": "never", "permissions": ":read-only", "config": nil, "serviceTier": nil, "baseInstructions": nil, "developerInstructions": nil}
	parent := geminiAstra
	switch scenario {
	case "explicit", "overflow":
		open["model"] = parent
	case "builtin":
		// Ask the native client for its default without a custom catalogue.
		g := testGemini(t)
		g.binary = ""
		func() {
			rpc, finish := geminiInstalledBridgeWithAgent(t, ctx, home, exe, "http://127.0.0.1:1", g)
			defer finish()
			parent = cloudHarnessString(cloudHarnessObject(rpc.call("thread/start", open)), "model")
		}()
		if parent == "" {
			t.Fatal("missing native default")
		}
	case "configured", "resume":
		parent = luna
	}
	record := (&geminiEntry{Slug: parent, Name: parent, Default: "low", Efforts: []string{"low", "high"}}).native()
	record["description"] = "Native parent"
	records := []any{record}
	models := []antigravity.Model{{ID: "gemini-helium-low", Name: "Gemini Helium (Low)"}}
	if scenario == "overflow" {
		// Four Gemini models follow nineteen higher-priority native choices.
		record["priority"] = 0
		for i := range 18 {
			slug := fmt.Sprintf("gpt-fixture-%02d", i)
			other := (&geminiEntry{Slug: slug, Name: slug, Default: "low", Efforts: []string{"low", "medium", "high"}}).native()
			other["description"], other["priority"] = "Synthetic model", 0
			records = append(records, other)
		}
		for _, name := range []string{"neon", "oxygen", "xenon"} {
			models = append(models, antigravity.Model{ID: "gemini-" + name + "-low", Name: "Gemini " + name + " (Low)"})
		}
	}
	catalogueTestWrite(t, filepath.Join(home, "models_cache.json"), map[string]any{"models": records})
	assignment, proof, private := rand.Text(), rand.Text(), rand.Text()
	list := geminiAction{id: "call_list", kind: "function_call", name: "list_agent_models", args: "{}"}
	spawn := geminiAction{id: "call_spawn", kind: "function_call", namespace: "collaboration", name: "spawn_agent", args: string(cloudHarnessRaw(map[string]string{"task_name": "helper", "fork_turns": "none", "model": child, "reasoning_effort": "low", "message": assignment}))}
	wait := geminiAction{id: "call_wait", kind: "function_call", namespace: "collaboration", name: "wait_agent", args: `{"timeout_ms":10000}`, recipient: "/root"}
	var calls, runs atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/responses" {
			w.WriteHeader(http.StatusUpgradeRequired)
			return
		}
		body, err := httputil.ReadBody(r.Body)
		if err != nil || cloudHarnessString(cloudHarnessObject(body), "model") != parent {
			t.Error("unexpected parent or leaked child request")
			http.Error(w, "unexpected", 400)
			return
		}
		if !bytes.Contains(body, []byte(private)) {
			switchReply(w, "seed")
			return
		}
		response := switchEvents("done")
		call := func(action geminiAction) {
			item := action.item()
			response[1].(map[string]any)["item"] = item
			response[2].(map[string]any)["response"].(map[string]any)["output"] = []any{item}
		}
		switch calls.Add(1) {
		case 1:
			call(list)
		case 2:
			out, ok := list.output(bytes.NewReader(body))
			if !ok {
				t.Error("missing list_agent_models output")
			} else if scenario == "overflow" {
				// Current clients list only the first sixteen choices without
				// pagination. Exact selection must still reach the child.
				if !strings.Contains(out.text, parent) || !strings.Contains(out.text, "gpt-fixture-14") {
					t.Error("native choices missing from the combined catalogue")
				}
				for _, row := range records {
					slug := row.(map[string]any)["slug"].(string)
					if !strings.Contains(out.text, "`"+slug+"`") {
						t.Errorf("missing child option %s", slug)
					}
				}
				for _, slug := range []string{child, geminiPrefix + "gemini-oxygen", geminiPrefix + "gemini-xenon", geminiPrefix + "gemini-neon"} {
					if !strings.Contains(out.text, "`"+slug+"`") {
						t.Errorf("missing child option %s", slug)
					}
				}
			} else if !strings.Contains(out.text, child) {
				t.Errorf("list_agent_models omitted Helium for %s", parent)
			}
			call(spawn)
		case 3:
			out, ok := spawn.output(bytes.NewReader(body))
			if !ok || !strings.Contains(out.text, "/root/helper") {
				t.Error("missing child identity")
				break
			}
			call(wait)
		case 4:
			out, ok := wait.output(bytes.NewReader(body))
			if !ok || !strings.Contains(out.text, proof) {
				t.Error("missing child result")
			}
		default:
			t.Error("extra parent request")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range response {
			fmt.Fprintf(w, "data: %s\n\n", cloudHarnessRaw(event))
		}
	}))
	defer upstream.Close()
	turn := func(rpc *harnessInstalledRPC, id, prompt string) {
		t.Helper()
		rpc.call("turn/start", map[string]any{"threadId": id, "model": nil, "effort": nil, "input": []map[string]string{{"type": "text", "text": prompt}}})
		for {
			event := rpc.next()
			if event.Method == "turn/completed" && cloudThreadID(event.Params) == id {
				if cloudHarnessString(cloudHarnessObject(cloudHarnessObject(event.Params)["turn"]), "status") != "completed" {
					t.Fatal("parent failed")
				}
				return
			}
		}
	}
	method := "thread/start"
	if scenario == "resume" || scenario == "resume-path" {
		g := testGemini(t)
		g.binary = ""
		func() {
			rpc, finish := geminiInstalledBridgeWithAgent(t, ctx, home, exe, upstream.URL, g)
			defer finish()
			open["model"] = parent
			id := cloudThreadID(rpc.call("thread/start", open))
			turn(rpc, id, "seed")
			method = "thread/resume"
			open = map[string]any{"threadId": id, "model": nil, "modelProvider": nil, "path": nil, "history": nil, "config": nil, "cwd": nil, "serviceTier": nil}
			if scenario == "resume-path" {
				original := cloudHarnessObject(rpc.call("thread/read", map[string]any{"threadId": id, "includeTurns": false}))
				path := cloudHarnessString(cloudHarnessObject(original["thread"]), "path")
				if path == "" {
					t.Fatal("missing rollout path")
				}
				open["path"] = path
			}
		}()
	}
	g := testGemini(t)
	g.models = func(context.Context, string, string) ([]antigravity.Model, error) {
		return models, nil
	}
	g.run = func(_ context.Context, _ string, req antigravity.Request, emit func(string) error) (string, error) {
		if runs.Add(1) != 1 || req.Model != "gemini-helium-low" || !strings.HasSuffix(req.Prompt, assignment) || strings.Contains(req.Prompt, private) {
			t.Error("wrong child assignment or variant")
		}
		return "child", emit(proof)
	}
	rpc, finish := geminiInstalledBridgeWithAgent(t, ctx, home, exe, upstream.URL, g)
	defer finish()
	result := rpc.call(method, open)
	if got := cloudHarnessString(cloudHarnessObject(result), "model"); got != parent {
		t.Fatalf("expected native parent %q, got %q", parent, got)
	}
	turn(rpc, cloudThreadID(result), private)
	if calls.Load() != 4 || runs.Load() != 1 {
		t.Fatalf("parent requests=%d child runs=%d", calls.Load(), runs.Load())
	}
}
