package codexdesktop

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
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

// The installed app-server chooses and starts a Gemini child of a native
// parent. Neither the account nor the network is needed outside loopback.
func TestGeminiInstalledNativeParent(t *testing.T) {
	exe := os.Getenv("CQ_DOTS_HARNESS_INSTALLED_CODEX")
	if !filepath.IsAbs(exe) {
		t.Skip("requires the installed Codex app server")
	}
	for _, mode := range []string{"multi_agent_v1", "collaboration"} {
		for _, parent := range []string{geminiAstra, "glm-5.4"} {
			t.Run(mode+"/"+parent, func(t *testing.T) {
				geminiNativeParent(t, exe, mode, parent)
			})
		}
	}
}

func geminiNativeParent(t *testing.T, exe, mode, parent string) {
	const child = geminiPrefix + "gemini-helium"
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	home, cwd := t.TempDir(), t.TempDir()
	collaboration := mode == "collaboration"
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(fmt.Sprintf("[features]\nmulti_agent_v2=%t\n", collaboration)), 0600); err != nil {
		t.Fatal(err)
	}
	record := (&geminiEntry{Slug: parent, Name: parent, Default: "medium", Efforts: []string{"low", "medium", "high"}}).native()
	record["description"] = "Native fixture"
	// The original parent must survive resume even when another native
	// model is the default and appears first in the published catalogue.
	other := (&geminiEntry{Slug: "gpt-5.6-luna", Name: "Luna", Default: "low", Efforts: []string{"low", "medium"}}).native()
	other["description"], other["priority"] = "Native default", 0
	if err := os.WriteFile(filepath.Join(home, "models_cache.json"), cloudHarnessRaw(map[string]any{"models": []any{other, record}}), 0600); err != nil {
		t.Fatal(err)
	}
	// Each turn gets independent assignment and result markers. A retained
	// spawn or a prior tool result cannot satisfy the resumed turn.
	var work [2]struct{ prompt, first, next, proof, confirm string }
	for i := range work {
		work[i].prompt, work[i].first, work[i].next = rand.Text(), "First "+rand.Text(), "Next "+rand.Text()
		work[i].proof, work[i].confirm = rand.Text(), rand.Text()
	}
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/responses" {
			w.WriteHeader(http.StatusUpgradeRequired)
			return
		}
		request := int(calls.Add(1))
		if request > 6*len(work) {
			t.Error("extra parent request")
			http.Error(w, "unexpected", http.StatusBadRequest)
			return
		}
		turn := (request - 1) / 6
		n := request - turn*6
		job := work[turn]
		body, err := httputil.ReadBody(r.Body)
		if err != nil || cloudHarnessString(cloudHarnessObject(body), "model") != parent || !bytes.Contains(body, []byte(job.prompt)) {
			t.Error("unexpected request to the native parent route")
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		call := func(name string, args map[string]any) {
			namespace := ""
			if name != "list_agent_models" {
				namespace = mode
			}
			action := geminiAction{id: fmt.Sprint("call_", request), kind: "function_call", namespace: namespace, name: name, args: string(cloudHarnessRaw(args))}
			item := action.item()
			// Z.ai marks collaboration arguments as plaintext.
			if collaboration && parent == "glm-5.4" && (name == "spawn_agent" || name == "followup_task") {
				item["encrypted_function_args"] = []string{}
			}
			id := fmt.Sprint("resp_", request)
			w.Header().Set("Content-Type", "text/event-stream")
			for _, ev := range []any{
				map[string]any{"type": "response.created", "response": map[string]any{"id": id, "status": "in_progress", "output": []any{}}},
				map[string]any{"type": "response.output_item.done", "output_index": 0, "item": item},
				map[string]any{"type": "response.completed", "response": map[string]any{"id": id, "status": "completed", "output": []any{item}}},
			} {
				fmt.Fprintf(w, "data: %s\n\n", cloudHarnessRaw(ev))
			}
		}
		result := func(i int) string {
			action := geminiAction{id: fmt.Sprint("call_", 6*turn+i), kind: "function_call"}
			// Only wait_agent also consumes a subsequent child message.
			if i == 3 || i == 5 {
				action.recipient = "/root"
			}
			out, ok := action.output(bytes.NewReader(body))
			if !ok || out.failure != "" {
				t.Errorf("missing parent result %d", i)
			}
			return out.text
		}
		switch n {
		case 1:
			call("list_agent_models", map[string]any{})
		case 2:
			if choices := result(1); !strings.Contains(choices, child) || !strings.Contains(choices, parent) {
				t.Errorf("parent list_agent_models: parent=%v child=%v", strings.Contains(choices, parent), strings.Contains(choices, child))
				switchReply(w, "missing child")
				return
			}
			args := map[string]any{"model": child, "reasoning_effort": "low", "message": job.first, "fork_context": false}
			if collaboration {
				delete(args, "fork_context")
				args["task_name"], args["fork_turns"] = fmt.Sprint("worker", turn), "none"
			}
			call("spawn_agent", args)
		case 3, 4, 5:
			key, send := "agent_id", "send_input"
			if collaboration {
				key, send = "task_name", "followup_task"
			}
			id := cloudHarnessString(cloudHarnessObject([]byte(result(2))), key)
			if id == "" {
				t.Errorf("no native child: %.200s", result(2))
				switchReply(w, "spawn failed")
				return
			}
			if n == 4 {
				if !strings.Contains(result(3), job.proof) {
					t.Errorf("missing initial child result: %.180s", result(3))
					switchReply(w, "child failed")
					return
				}
				call(send, map[string]any{"target": id, "message": job.next})
				return
			}
			args := map[string]any{"timeout_ms": 10000}
			if !collaboration {
				args["targets"] = []string{id}
			}
			call("wait_agent", args)
		case 6:
			if !strings.Contains(result(5), job.confirm) {
				t.Errorf("missing child follow-up: %.180s", result(5))
			}
			switchReply(w, "finished")
		}
	}))
	defer upstream.Close()
	var id string
	var children [2]string
	run := func(turn int) {
		t.Helper()
		job := work[turn]
		if err := os.WriteFile(filepath.Join(cwd, "proof.txt"), []byte(job.proof), 0600); err != nil {
			t.Fatal(err)
		}
		var runs atomic.Int32
		session := rand.Text()
		g := testGemini(t)
		g.models = func(context.Context, string, string) ([]antigravity.Model, error) {
			return []antigravity.Model{{ID: "gemini-helium-low", Name: "Gemini Helium (Low)"}}, nil
		}
		g.run = func(ctx context.Context, _ string, req antigravity.Request, emit func(string) error) (string, error) {
			n := runs.Add(1)
			input := req.Instructions + req.Prompt + strings.Join(req.UserContext, "")
			if req.Model != "gemini-helium-low" || strings.Contains(input, work[0].prompt) || strings.Contains(input, work[1].prompt) {
				t.Error("wrong variant or parent prompt leaked")
			}
			if turn == 1 && (strings.Contains(input, work[0].first) || strings.Contains(input, work[0].proof)) {
				t.Error("fresh child received previous child history")
			}
			if n == 1 && req.SessionID == "" && strings.HasSuffix(req.Prompt, job.first) {
				content, err := geminiFixtureCall(ctx, req, "read_file", map[string]string{"path": "proof.txt"})
				if err != nil || !strings.Contains(content, job.proof) {
					t.Errorf("child missing read-only project access: %v", err)
					return "", errors.New("child scope lost")
				}
				return session, emit(job.proof)
			}
			if n == 2 && req.SessionID == session && strings.HasSuffix(req.Prompt, job.next) {
				return session, emit(job.confirm)
			}
			t.Error("unexpected child input or session")
			return "", errors.New("invalid child")
		}
		rpc, finish := geminiInstalledBridgeWithAgent(t, ctx, home, exe, upstream.URL, g)
		defer finish()
		if turn == 0 {
			rpc.call("model/list", map[string]any{"modelProvider": "openai"})
			id = cloudThreadID(rpc.call("thread/start", map[string]any{"model": parent, "cwd": cwd, "permissions": ":read-only", "approvalPolicy": "never"}))
		} else {
			// New bridge and app-server, same home and upstream. No picker,
			// model override or project settings on resume.
			resumed := rpc.call("thread/resume", map[string]string{"threadId": id})
			if cloudThreadID(resumed) != id || cloudHarnessString(cloudHarnessObject(resumed), "model") != parent {
				t.Fatalf("resumed wrong parent: model=%q", cloudHarnessString(cloudHarnessObject(resumed), "model"))
			}
		}
		rpc.call("turn/start", map[string]any{"threadId": id, "input": []map[string]string{{"type": "text", "text": job.prompt}}})
		var reply string
		for {
			event := rpc.next()
			if thread := cloudThreadID(event.Params); thread != id {
				if event.Method == "turn/started" && thread != "" {
					if turn == 1 && thread == children[0] || children[turn] != "" && children[turn] != thread {
						t.Fatal("child reused after restart or replaced during follow-up")
					}
					children[turn] = thread
				}
				continue
			}
			if event.Method == "item/completed" {
				item := cloudHarnessObject(cloudHarnessObject(event.Params)["item"])
				if cloudHarnessString(item, "type") == "agentMessage" {
					reply = cloudHarnessString(item, "text")
				}
			}
			if event.Method == "turn/completed" {
				status := cloudHarnessString(cloudHarnessObject(cloudHarnessObject(event.Params)["turn"]), "status")
				if status != "completed" || reply != "finished" || children[turn] == "" || int(calls.Load()) != 6*(turn+1) || runs.Load() != 2 {
					t.Fatalf("turn=%d parent status=%q calls=%d child runs=%d", turn, status, calls.Load(), runs.Load())
				}
				return
			}
		}
	}
	run(0)
	run(1)
}
