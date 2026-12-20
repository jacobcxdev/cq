package dots

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/jacobcxdev/cq/internal/antigravity"
	"github.com/jacobcxdev/cq/internal/httputil"
)

// Exercise real provider pinning, history, settings, and reloads with an empty
// Codex home and two local fixtures. No sign-in or upstream inference needed.
func TestDesktopModelSwitchInstalled(t *testing.T) {
	exe := os.Getenv("CQ_DOTS_HARNESS_INSTALLED_CODEX")
	if !filepath.IsAbs(exe) {
		t.Skip("set CQ_DOTS_HARNESS_INSTALLED_CODEX")
	}
	const neon = "cq-agy-gemini-4-neon"
	const carbon = "cq-agy-gemini-4-carbon"
	const gpt, glm, grok, goModel = "gpt-6.3-astra", "glm-5.4", "grok-4.7", "kimi-k3"
	for _, models := range [][]string{
		// Visit each ordered pair of providers, including direct turns
		// and a native-only sequence before the first Gemini selection.
		{gpt, glm, grok, goModel, neon, gpt, grok, neon, glm, goModel, gpt, goModel, glm, neon, grok, gpt, neon, goModel, grok, glm, gpt},
		{neon, gpt, carbon, neon, glm, neon, grok, "deepseek-v4", goModel},
	} {
		t.Run(models[0], func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
			defer cancel()
			home := t.TempDir()
			cwd, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			observed := make(chan string, 32)
			var sockets, turn atomic.Int32
			verifyHistory := func(data []byte) {
				i := int(turn.Load())
				if i == 0 {
					return
				}
				if bytes.Contains(data, []byte("Antigravity owns this turn.")) {
					t.Errorf("turn %d kept the old provider instruction on %s", i, models[i])
				}
				previous := models[i-1]
				answer := "proxy reply " + previous
				if desktopUsesACP(previous) {
					answer = "Gemini reply"
				}
				if !bytes.Contains(data, []byte(fmt.Sprint("input-", i-1))) || !bytes.Contains(data, []byte(answer)) {
					t.Errorf("turn %d lost prior input or answer going from %s to %s", i, previous, models[i])
				}
			}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "GET" && r.Header.Get("Upgrade") == "websocket" {
					ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
					if err != nil {
						t.Error(err)
						return
					}
					defer ws.Close()
					ws.SetReadLimit(1 << 20)
					seen := ""
					var prewarmID, prewarmModel string
					for {
						var frame struct {
							Model    string
							Previous string `json:"previous_response_id"`
							Generate *bool
							Input    []json.RawMessage
						}
						if ws.ReadJSON(&frame) != nil {
							return
						}
						if frame.Generate != nil && !*frame.Generate {
							prewarmID, prewarmModel = "pre-"+rand.Text(), frame.Model
							if ws.WriteJSON(map[string]any{"type": "response.completed", "response": map[string]any{"id": prewarmID, "status": "completed", "output": []any{}}}) != nil {
								return
							}
							continue
						}
						// Codex may anchor the first request to its own prewarm.
						// Never accept another socket, model, or completed turn.
						stale := frame.Previous != "" && (frame.Previous != prewarmID || frame.Model != prewarmModel)
						prewarmID, prewarmModel = "", ""
						if seen != "" && seen != frame.Model || stale || len(frame.Input) == 0 {
							t.Errorf("stale socket or continuation on %s to %s", seen, frame.Model)
						}
						verifyHistory(cloudHarnessRaw(frame.Input))
						seen = frame.Model
						observed <- seen
						sockets.Add(1)
						for _, event := range switchEvents("proxy reply " + seen) {
							if ws.WriteJSON(event) != nil {
								return
							}
						}
					}
				}
				if r.Method != "POST" || r.URL.Path != "/responses" {
					http.NotFound(w, r)
					return
				}
				data, err := httputil.ReadBody(r.Body)
				if err != nil {
					t.Error(err)
					return
				}
				verifyHistory(cloudHarnessObject(data)["input"])
				model := cloudHarnessString(cloudHarnessObject(data), "model")
				observed <- model
				if strings.HasPrefix(model, geminiPrefix) {
					t.Error("Gemini request reached proxy")
					http.Error(w, "blocked", 429)
					return
				}
				switchReply(w, "proxy reply "+model)
			}))
			defer upstream.Close()
			start := func() (*harnessInstalledRPC, func()) {
				g := testGemini(t)
				g.run = func(_ context.Context, _ string, req antigravity.Request, emit func(string) error) (string, error) {
					model, _, _ := strings.Cut(req.Model, "-high")
					model = strings.TrimSuffix(strings.TrimSuffix(model, "-medium"), "-low")
					observed <- geminiPrefix + model
					if strings.Contains(req.Prompt, "private-instruction") {
						t.Error("developer instructions leaked")
					}
					if strings.HasSuffix(req.Prompt, "input-4") && models[0] == gpt && (!strings.Contains(req.Prompt, "proxy reply gpt-6.3-astra") || !strings.Contains(req.Prompt, "input-0")) {
						t.Error("missing prior GPT reply")
					}
					if strings.HasSuffix(req.Prompt, "input-5") && (!strings.Contains(req.Prompt, "input-4") || strings.Contains(req.Prompt, "input-0") || req.SessionID != "saved") {
						t.Error("incorrect incremental history or ACP session")
					}
					return "saved", emit("Gemini reply")
				}
				return geminiInstalledBridgeWithAgent(t, ctx, home, exe, upstream.URL, g)
			}
			rpc, finish := start()
			defer func() { finish() }()
			result := cloudHarnessObject(rpc.call("thread/start", map[string]any{"model": models[0], "cwd": cwd, "sandbox": "read-only", "approvalPolicy": "never", "developerInstructions": "private-instruction"}))
			id := cloudThreadID(cloudHarnessRaw(result))
			provider := cloudHarnessString(result, "modelProvider")
			for i, model := range models {
				direct := i > 5 && i%2 == 0
				if i > 0 && !direct {
					effort := "high"
					if model == carbon {
						effort = "medium"
					}
					rpc.call("thread/settings/update", map[string]any{"threadId": id, "model": model, "effort": effort, "collaborationMode": map[string]any{"mode": "default", "settings": map[string]any{"model": model, "reasoning_effort": effort}}})
				}
				if i == 5 && models[0] == neon || i == 7 && models[0] == gpt {
					finish()
					finish = func() {}
					rpc, finish = start()
					resumed := cloudHarnessObject(rpc.call("thread/resume", map[string]any{"threadId": id}))
					if cloudHarnessString(resumed, "modelProvider") != provider || cloudHarnessString(resumed, "model") != model {
						t.Fatal("wrong selection after restart")
					}
				}
				params := map[string]any{"threadId": id, "input": []map[string]string{{"type": "text", "text": fmt.Sprint("input-", i)}}}
				if direct {
					params["model"] = model
					params["effort"] = "high"
				}
				turn.Store(int32(i))
				rpc.call("turn/start", params)
				for {
					msg := rpc.next()
					if msg.Method == "turn/completed" && cloudThreadID(msg.Params) == id {
						if status := cloudHarnessString(cloudHarnessObject(cloudHarnessObject(msg.Params)["turn"]), "status"); status != "completed" {
							t.Fatalf("turn %d (%s) %s", i, model, status)
						}
						break
					}
				}
				select {
				case got := <-observed:
					if got != model {
						t.Fatalf("turn %d routed to %s, want %s", i, got, model)
					}
				default:
					t.Fatalf("no request for turn %d", i)
				}
				var r struct {
					Thread struct {
						ID, ModelProvider, Model string
						Turns                    []json.RawMessage
					}
				}
				if json.Unmarshal(rpc.call("thread/read", map[string]any{"threadId": id, "includeTurns": true}), &r) != nil || r.Thread.ID != id || r.Thread.ModelProvider != provider || r.Thread.Model != model || len(r.Thread.Turns) != i+1 {
					t.Fatalf("turn %d lost model or thread continuity, provider %s, model %s, turns %d", i, r.Thread.ModelProvider, r.Thread.Model, len(r.Thread.Turns))
				}
				t.Logf("turn %d model %s, same thread, %d saved turns", i, model, len(r.Thread.Turns))
			}
			if models[0] == gpt && sockets.Load() == 0 {
				t.Fatal("native WebSocket route was not exercised")
			}
		})
	}
}

func switchEvents(text string) []any {
	item := map[string]any{"id": "msg", "type": "message", "role": "assistant", "status": "completed", "content": []map[string]string{{"type": "output_text", "text": text}}}
	return []any{
		map[string]any{"type": "response.created", "response": map[string]any{"id": "resp", "status": "in_progress", "output": []any{}}},
		map[string]any{"type": "response.output_item.done", "output_index": 0, "item": item},
		map[string]any{"type": "response.completed", "response": map[string]any{"id": "resp", "status": "completed", "output": []any{item}}},
	}
}
func switchReply(w http.ResponseWriter, text string) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, event := range switchEvents(text) {
		fmt.Fprintf(w, "data: %s\n\n", cloudHarnessRaw(event))
	}
}

// Two synthetic replies exercise fresh and resumed Helium across a restart.
// The native side uses a temporary home and has no OpenAI credentials.
func TestDesktopModelSwitchLiveGemini(t *testing.T) {
	if os.Getenv("CQ_GEMINI_INSTALLED_ACCEPTANCE") != "1" {
		t.Skip("uses two Helium turns through the signed-in Antigravity CLI")
	}
	exe := os.Getenv("CQ_DOTS_HARNESS_INSTALLED_CODEX")
	if !filepath.IsAbs(exe) {
		t.Fatal("set CQ_DOTS_HARNESS_INSTALLED_CODEX")
	}
	values := []string{rand.Text(), rand.Text()}
	const helium = geminiPrefix + "gemini-helium"
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.Header.Get("Upgrade") == "websocket" {
			w.WriteHeader(http.StatusUpgradeRequired)
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/responses" {
			http.NotFound(w, r)
			return
		}
		body, err := httputil.ReadBody(r.Body)
		i := int(calls.Add(1)) - 1
		if err != nil || i >= len(values) {
			http.Error(w, "exhausted", http.StatusTooManyRequests)
			return
		}
		if i == 1 && (cloudHarnessString(cloudHarnessObject(body), "model") != "glm-5.4" || bytes.Count(body, []byte(values[0])) < 2) {
			t.Error("proxy did not receive both the original and Gemini's answer")
		}
		switchReply(w, values[i])
	}))
	defer upstream.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 180*time.Second)
	defer cancel()
	home := t.TempDir()
	rpc, finish := geminiInstalledBridge(t, ctx, home, exe, upstream.URL)
	defer func() { finish() }()
	id := cloudThreadID(rpc.call("thread/start", map[string]any{"model": "gpt-6.3-astra", "cwd": home, "sandbox": "read-only", "approvalPolicy": "never"}))
	for i, prompt := range []string{"Give me a random test word.", "What was that test word? Reply with only the word.", "Give me a second random test word.", "What were both test words? Reply with only the two words in order, separated by a space."} {
		if i > 0 {
			model := helium
			if i == 2 {
				model = "glm-5.4"
			}
			rpc.call("thread/settings/update", map[string]any{"threadId": id, "model": model, "effort": "low"})
		}
		if i == 3 {
			finish()
			finish = func() {}
			rpc, finish = geminiInstalledBridge(t, ctx, home, exe, upstream.URL)
			rpc.call("thread/resume", map[string]string{"threadId": id})
		}
		expected := values[i/2]
		if i == 3 {
			expected = strings.Join(values, " ")
		}
		rpc.call("turn/start", map[string]any{"threadId": id, "input": []map[string]string{{"type": "text", "text": prompt}}})
		var reply strings.Builder
		for {
			event := rpc.next()
			if cloudThreadID(event.Params) != id {
				continue
			}
			if event.Method == "item/completed" {
				item := cloudHarnessObject(cloudHarnessObject(event.Params)["item"])
				if cloudHarnessString(item, "type") == "agentMessage" && cloudHarnessString(item, "phase") != "commentary" {
					reply.WriteString(cloudHarnessString(item, "text"))
				}
			}
			if event.Method == "turn/completed" {
				status := cloudHarnessString(cloudHarnessObject(cloudHarnessObject(event.Params)["turn"]), "status")
				if status != "completed" || strings.TrimSpace(reply.String()) != expected {
					t.Fatalf("turn %d status=%s, receipt length=%d", i, status, reply.Len())
				}
				break
			}
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("unexpected requests to exhausted endpoint, total %d", calls.Load())
	}
}

// A model change must neither displace an active turn nor send a request on
// the old route when native settings or a secondary subscription fails.
func TestDesktopModelSwitchInstalledAfterQuotaError(t *testing.T) {
	exe := os.Getenv("CQ_DOTS_HARNESS_INSTALLED_CODEX")
	if !filepath.IsAbs(exe) {
		t.Skip("set CQ_DOTS_HARNESS_INSTALLED_CODEX")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusUpgradeRequired)
			return
		}
		data, err := httputil.ReadBody(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		switch cloudHarnessString(cloudHarnessObject(data), "model") {
		case "glm-5.4":
			http.Error(w, "exhausted", http.StatusTooManyRequests)
		case "gpt-6.3-astra":
			switchReply(w, "example")
		default:
			t.Error("unexpected model")
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer upstream.Close()
	home := t.TempDir()
	rpc, done := geminiInstalledBridgeWithAgent(t, ctx, home, exe, upstream.URL, testGemini(t))
	defer done()
	id := cloudThreadID(rpc.call("thread/start", map[string]any{"model": "gpt-6.3-astra", "cwd": home, "sandbox": "read-only", "approvalPolicy": "never"}))
	for _, step := range []struct{ model, want string }{
		{"gpt-6.3-astra", "completed"}, {"glm-5.4", "failed"}, {"gpt-6.3-astra", "completed"},
	} {
		rpc.call("thread/settings/update", map[string]any{"threadId": id, "model": step.model, "effort": "high"})
		rpc.call("turn/start", map[string]any{"threadId": id, "input": []map[string]string{{"type": "text", "text": "test"}}})
		for {
			e := rpc.next()
			if e.Method != "turn/completed" || cloudThreadID(e.Params) != id {
				continue
			}
			if got := cloudHarnessString(cloudHarnessObject(cloudHarnessObject(e.Params)["turn"]), "status"); got != step.want {
				t.Fatalf("%s turn %s, want %s", step.model, got, step.want)
			}
			break
		}
	}
}

func TestDesktopModelSwitchRecovery(t *testing.T) {
	const old, next = "gpt-6.3-astra", "cq-agy-gemini-4-neon"
	for _, failure := range []string{"busy", "foreign", "remote-only", "changed", "unconfirmed", "failed-turn", "resume", "settings", "gateway", "rollback", ""} {
		t.Run(failure, func(t *testing.T) {
			thread := &cloudHarnessThread{
				id: "target", boundModel: old, model: next, selectedModel: next,
				active: failure == "busy", owned: true, subscriptions: map[string]bool{"stdio": true, "gateway/1": true, "gateway/2": true},
				settings: cloudHarnessObject([]byte(`{"modelProvider":"openai","permissions":":read-only","approvalPolicy":"never","collaborationMode":{"mode":"plan","settings":{"model":"gpt-6.3-astra","reasoning_effort":"high"}}}`)),
				baseline: cloudHarnessObject([]byte(`{"disabledPluginIds":["test"]}`)),
			}
			if failure == "remote-only" {
				delete(thread.subscriptions, "stdio")
			}
			if failure == "failed-turn" {
				cloudHarnessTurnCompleted(thread, "failed")
			}
			h := &cloudHarness{b: &cloudBridge{ctx: t.Context()}, threads: map[string]*cloudHarnessThread{"target": thread}, calls: make(map[string]chan cloudMessage), prefix: "cq-harness/test/"}
			current := old
			owners := map[string]bool{"stdio": true, "gateway/1": true, "gateway/2": true}
			detached := false
			write := func(source string, raw []byte) error {
				msg := cloudHarnessObject(raw)
				params := cloudHarnessObject(msg["params"])
				if cloudThreadID(msg["params"]) != "target" {
					t.Fatal("wrong thread")
				}
				response := cloudMessage{"id": msg["id"]}
				var result any = struct{}{}
				switch msg.method() {
				case "thread/read":
					provider := "openai"
					if failure == "foreign" {
						provider = "custom"
					}
					if failure == "changed" {
						thread.activityRevision++
					}
					status := "idle"
					if failure == "unconfirmed" || failure == "failed-turn" {
						status = "systemError"
					}
					result = map[string]any{"thread": map[string]any{"id": "target", "modelProvider": provider, "status": map[string]string{"type": status}}}
				case "thread/unsubscribe":
					detached = true
					status := "unsubscribed"
					if !owners[source] {
						status = "notSubscribed"
					}
					delete(owners, source)
					result = map[string]string{"status": status}
				case "thread/resume":
					if source == "stdio" {
						if len(owners) != 0 {
							t.Errorf("restored model while another subscriber still pinned the attempted route")
						}
						current = cloudHarnessString(params, "model")
						if current == next && failure == "resume" || failure == "rollback" {
							response["error"] = cloudHarnessRaw(map[string]int{"code": -32600})
							break
						}
						if cloudHarnessString(params, "permissions") != ":read-only" || string(params["disabledPluginIds"]) != `["test"]` || !cloudHarnessBool(params, "excludeTurns", false) {
							t.Fatal("lost permissions, plugin selection, or metadata-only resume")
						}
						if got := cloudHarnessString(cloudHarnessObject(params["config"]), "openai_base_url"); (got == "http://127.0.0.1:1234/display") != (current == next) {
							t.Fatal("wrong endpoint")
						}
					} else if failure == "gateway" && source == "gateway/2" && current == next {
						response["error"] = cloudHarnessRaw(map[string]int{"code": -32600})
						break
					}
					owners[source] = true
					result = map[string]any{"thread": map[string]string{"id": "target"}, "modelProvider": "openai", "model": current}
				case "thread/settings/update":
					if cloudHarnessRequestedModel(params) != current || cloudHarnessString(params, "approvalPolicy") != "never" {
						t.Fatal("stale collaboration mode or approval")
					}
					if failure == "settings" && current == next {
						response["error"] = cloudHarnessRaw(map[string]int{"code": -32600})
					}
				default:
					t.Fatalf("unexpected %s", msg.method())
				}
				if response["error"] == nil {
					response["result"] = cloudHarnessRaw(result)
				}
				h.observeFrom(source, cloudHarnessRaw(response))
				return nil
			}
			h.gateway = cloudHarnessSourceGateway{write: write}
			h.b.local = &cloudLocal{input: cloudTestWriter{write: func(raw []byte) (int, error) { return len(raw), write("stdio", raw) }}}
			scope, err := h.switchDesktopRoute("target", next, "low", desktopRoute{provider: "openai", base: "http://127.0.0.1:1234/display", acp: true})
			if (err != nil) != (failure != "" && failure != "failed-turn") {
				t.Fatalf("unexpected error %v", err)
			}
			switch failure {
			case "busy", "remote-only", "foreign", "changed", "unconfirmed":
				if detached {
					t.Fatal("unverified thread detached")
				}
			case "rollback":
				h.requests = make(map[string]cloudHarnessRequest)
				if thread.owned {
					t.Fatal("failed rollback left unverified chat bound")
				}
				raw := []byte(`{"id":10,"method":"turn/start","params":{"threadId":"target","model":"gpt-6.3-astra"}}`)
				if _, err := h.prepare(cloudHarnessObject(raw), raw); err != errDesktopSwitch {
					t.Fatalf("turn after failed rollback: %v", err)
				}
				h.requests["11"] = cloudHarnessRequest{method: "thread/resume", params: cloudMessage{"threadId": cloudHarnessRaw("target")}}
				h.observe([]byte(`{"id":11,"result":{"thread":{"id":"target"},"modelProvider":"openai","model":"gpt-6.3-astra"}}`))
				if !thread.owned || thread.boundModel != old || thread.routeUnverified {
					t.Fatal("reopening the chat did not restore the route")
				}
			case "", "failed-turn":
				if current != next || !scope.plan || scope.profile != ":read-only" || thread.boundModel != next || len(owners) != 3 {
					t.Fatal("lost settings or subscriptions")
				}
			default:
				if current != old || !thread.owned || len(owners) != 3 || thread.boundModel != old {
					t.Fatalf("failed to restore previous route: %s, %d owners", current, len(owners))
				}
			}
		})
	}
}

func TestDesktopSelectionKeepsActiveTurn(t *testing.T) {
	g := testGemini(t)
	g.display = testGeminiDisplay(t)
	b := &cloudBridge{ctx: t.Context()}
	ticket, err := g.display.register("chat", func(context.Context, func(string) error, geminiNative) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	g.threads = map[string]geminiThread{"chat": {provider: "openai", model: geminiPrefix + "gemini-4-neon", ticket: ticket, turn: "active"}}
	const change = `{"id":1,"method":"thread/settings/update","params":{"threadId":"chat","model":"grok-4.7","effort":"high"}}`
	if _, handled, err := geminiPrepare(t, g, b, change); err != nil || !handled {
		t.Fatalf("model selection failed: %v", err)
	}
	g.observe([]byte(`{"id":1,"result":{}}`))
	if current := g.threads["chat"]; current.model != "grok-4.7" || current.ticket != ticket || current.turn != "active" {
		t.Fatal("selection displaced active turn")
	}
	steer, _, err := geminiPrepare(t, g, b, `{"id":2,"method":"turn/steer","params":{"threadId":"chat","expectedTurnId":"active","input":[{"type":"text","text":"extra"}]}}`)
	meta := cloudHarnessObject(cloudHarnessObject(cloudHarnessObject(steer)["params"])["responsesapiClientMetadataPatch"])
	if err != nil || cloudHarnessString(meta, "cq_acp_task") != ticket {
		t.Fatal("steer missed active model")
	}
	g.observe([]byte(`{"id":2,"result":{"turnId":"active"}}`))
	g.observe([]byte(`{"method":"turn/completed","params":{"threadId":"chat","turn":{"id":"active","status":"completed"}}}`))
	g.observe([]byte(`{"method":"thread/closed","params":{"threadId":"chat"}}`))
	saved, ok, err := g.desktopThread("thread/resume", "chat")
	if err != nil || !ok || saved.provider != "openai" || saved.model != "grok-4.7" || saved.lastTurn != "active" || saved.ticket != "" {
		t.Fatalf("lost next selection or Gemini cursor after closing: %v", err)
	}
}

func TestDesktopModelSwitchRejectedFirstTurn(t *testing.T) {
	g := testGemini(t)
	g.display = testGeminiDisplay(t)
	h := historyHarness(t, func(cloudMessage) json.RawMessage { return json.RawMessage(`{"data":[]}`) })
	h.b.harness = h
	const next = "cq-agy-gemini-4-neon"
	h.threads = map[string]*cloudHarnessThread{"target": {
		boundModel: next, selectedModel: next, owned: true, subscriptions: map[string]bool{"stdio": true},
		settings: cloudMessage{"modelProvider": cloudHarnessRaw("openai")},
	}}
	const turn = `{"id":9,"method":"turn/start","params":{"threadId":"target","model":"cq-agy-gemini-4-neon","input":[{"type":"text","text":"first"}]}}`
	if _, _, err := geminiPrepare(t, g, h.b, turn); err != nil {
		t.Fatal(err)
	}
	g.observe([]byte(`{"id":9,"error":{"code":-1}}`))
	retry, _, err := geminiPrepare(t, g, h.b, `{"id":10,"method":"turn/start","params":{"threadId":"target","input":[{"type":"text","text":"retry"}]}}`)
	if err != nil || !bytes.Contains(retry, []byte("cq_acp_task")) || !g.pending["10"].needsHistory {
		t.Fatalf("retry without model lost selection or history: %v", err)
	}
}

func TestDesktopModelSwitchRequiresEmptyRollout(t *testing.T) {
	for _, failure := range []string{"active", "unknown", "started", "refused", "more", "changed", ""} {
		t.Run(failure, func(t *testing.T) {
			thread := &cloudHarnessThread{
				id: "fresh", owned: true, awaitingRollout: true, active: failure == "active", subscriptions: map[string]bool{"stdio": true},
				settings: cloudMessage{"modelProvider": cloudHarnessRaw("openai")},
			}
			h := &cloudHarness{b: &cloudBridge{ctx: t.Context()}, threads: map[string]*cloudHarnessThread{"fresh": thread}, calls: make(map[string]chan cloudMessage), prefix: "cq-harness/first/"}
			h.b.local = &cloudLocal{input: cloudTestWriter{write: func(raw []byte) (int, error) {
				msg := cloudHarnessObject(raw)
				params := cloudHarnessObject(msg["params"])
				if cloudHarnessString(params, "threadId") != "fresh" || thread.active {
					t.Fatal("read a foreign or busy chat")
				}
				reply := cloudMessage{"id": msg["id"]}
				switch msg.method() {
				case "thread/read":
					if !cloudHarnessBool(params, "includeTurns", false) {
						t.Fatal("metadata-only read cannot create a rollout")
					}
					info := cloudHarnessObject([]byte(`{"thread":{"id":"fresh","modelProvider":"openai","status":{"type":"idle"},"turns":[]}}`))
					if failure == "unknown" {
						info["thread"] = bytes.Replace(info["thread"], []byte("fresh"), []byte("foreign"), 1)
					}
					if failure == "started" {
						info["thread"] = bytes.Replace(info["thread"], []byte("[]"), []byte("[{}]"), 1)
					}
					reply["result"] = cloudHarnessRaw(info)
				case "thread/turns/list":
					reply["result"] = json.RawMessage(`{"data":[]}`)
					switch failure {
					case "refused":
						delete(reply, "result")
						reply["error"] = json.RawMessage(`{"code":-32600}`)
					case "more":
						reply["result"] = json.RawMessage(`{"data":[],"nextCursor":"next"}`)
					case "changed":
						thread.activityRevision++
					}
				default:
					t.Fatalf("unexpected %s", msg.method())
				}
				h.observe(cloudHarnessRaw(reply))
				return len(raw), nil
			}}}
			err := h.prepareFirstDesktopSwitch("fresh", "openai")
			if (err != nil) != (failure != "") || thread.awaitingRollout != (failure != "") {
				t.Fatalf("admission %v, waiting %t", err, thread.awaitingRollout)
			}
		})
	}
}
