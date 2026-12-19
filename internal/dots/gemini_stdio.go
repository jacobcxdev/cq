package dots

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jacobcxdev/cq/internal/antigravity"
	"github.com/jacobcxdev/cq/internal/userdirs"
)

var errGeminiSwitch = errors.New("Gemini uses a separate Antigravity session. Choose the model in a new chat")

// prepare runs only on the local Desktop stdio input path, after Dot ownership
// checks. A dedicated provider keeps these threads off OpenAI even during
// prewarming, background requests, cancellation or loss of Google access.
func (g *geminiDesktop) prepare(b *cloudBridge, msg cloudMessage, raw []byte) ([]byte, bool, error) {
	method := msg.method()
	switch method {
	case "config/value/write", "config/batchWrite":
		return geminiConfigWrite(msg, raw), false, nil
	case "model/list", "thread/list", "thread/start", "thread/resume", "thread/settings/update", "thread/fork", "turn/start", "turn/steer", "thread/queue/add", "thread/queue/start":
	default:
		return raw, false, nil
	}
	params := cloudHarnessObject(msg["params"])
	model := cloudHarnessRequestedModel(params)
	provider := cloudHarnessString(params, "modelProvider")
	selected := strings.HasPrefix(model, geminiPrefix)
	if direct := cloudHarnessModel(params); direct != model && (selected || strings.HasPrefix(direct, geminiPrefix)) {
		return nil, true, errGeminiSwitch
	}
	if g == nil {
		if selected || provider == geminiProvider {
			return nil, true, antigravity.ErrUnavailable
		}
		return raw, false, nil
	}
	id := cloudThreadID(msg["params"])
	key := cloudHarnessID(msg["id"])
	rpc := geminiRPC{method: method, thread: id, model: model, effort: geminiEffort(params)}
	g.mu.Lock()
	thread, known := g.threads[id]
	g.mu.Unlock()
	if method == "thread/resume" && !known && id != "" {
		path := filepath.Join(g.threadDir(id), "selection.json")
		data, err := ReadOwned(path, g.threadDir(id))
		if err == nil {
			var saved struct{ Model, Effort string }
			if json.Unmarshal(data, &saved) != nil || !strings.HasPrefix(saved.Model, geminiPrefix) {
				return nil, true, antigravity.ErrSessionUnavailable
			}
			thread = geminiThread{model: saved.Model, effort: saved.Effort}
			known = true
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, true, antigravity.ErrSessionUnavailable
		}
	}
	switch method {
	case "model/list":
		if provider != "" && provider != "openai" && provider != geminiProvider || cloudHarnessString(params, "cursor") != "" {
			return raw, false, nil
		}
		if key == "" {
			return raw, false, nil
		}
		// Discover alongside the native list. Only this reply waits for agy.
		// Other threads, including interrupts, continue in both directions.
		rpc.model = provider
		rpc.catalogueReply = make(chan []byte, 1)
		g.track(key, rpc)
		b.workers.Add(1)
		go func() {
			defer b.workers.Done()
			var available bool
			b.guard("gemini_models", func() { available = g.discover(b.ctx) == nil })
			select {
			case <-b.ctx.Done():
			case reply := <-rpc.catalogueReply:
				b.guard("model_picker", func() {
					reply = g.pickerReply(reply, provider, available && g.enabled())
				})
				b.emitRaw(reply)
			}
		}()
		return raw, false, nil
	case "thread/list":
		if !g.enabled() {
			return raw, false, nil
		}
		var providers []string
		if rawProviders := params["modelProviders"]; len(rawProviders) > 0 && json.Unmarshal(rawProviders, &providers) != nil {
			return raw, false, nil
		}
		if providers == nil {
			providers = []string{"openai"}
		}
		if !slices.Contains(providers, "openai") || slices.Contains(providers, geminiProvider) {
			return raw, false, nil
		}
		params["modelProviders"] = cloudHarnessRaw(append(providers, geminiProvider))
		return geminiMessage(msg, params), false, nil
	}
	if !known && !selected && provider != geminiProvider {
		return raw, false, nil
	}
	if len(msg["id"]) == 0 {
		return nil, true, errors.New("missing Gemini request ID")
	}
	if known && model == "" {
		rpc.model = thread.model
	}
	if rpc.effort == "" && rpc.model == thread.model {
		rpc.effort = thread.effort
	}
	if !strings.HasPrefix(rpc.model, geminiPrefix) || (!known && method != "thread/start" && method != "thread/resume") {
		return nil, true, errGeminiSwitch
	}
	entry, err := g.entry(b.ctx, rpc.model)
	if err != nil {
		return nil, true, err
	}
	if rpc.effort == "" {
		rpc.effort = entry.Default
	}
	variant := entry.variants[rpc.effort]
	if variant == "" {
		return nil, true, errors.New("choose an available Gemini reasoning effort")
	}
	rpc.scope = thread.scope.updated(params)
	switch method {
	case "thread/start", "thread/resume":
		if method == "thread/resume" && !known {
			return nil, true, errGeminiSwitch
		}
		g.mu.Lock()
		if g.display == nil {
			g.display, err = newGeminiDisplay(b.ctx)
		}
		g.mu.Unlock()
		if err != nil {
			return nil, true, errors.New("could not start the local Gemini display")
		}
		g.display.bindBridge(b)
		if raw := params["dynamicTools"]; len(raw) > 0 {
			params["dynamicTools"] = geminiMailboxTools(raw)
		}
		params["model"] = cloudHarnessRaw(entry.Slug)
		params["modelProvider"] = cloudHarnessRaw(geminiProvider)
		if method == "thread/start" {
			params["allowProviderModelFallback"] = cloudHarnessRaw(false)
		}
		config := cloudHarnessObject(params["config"])
		config["model_providers"] = cloudHarnessRaw(map[string]any{geminiProvider: map[string]any{
			"name": "CQ Antigravity", "base_url": g.display.baseURL(), "wire_api": "responses", "requires_openai_auth": false,
			"request_max_retries": 0, "stream_max_retries": 0, "stream_idle_timeout_ms": 60000,
		}})
		config["model_catalog_json"] = cloudHarnessRaw(filepath.Join(g.root, "models.json"))
		config["model_reasoning_effort"] = cloudHarnessRaw(rpc.effort)
		config["features.memories"] = cloudHarnessRaw(false)
		params["config"] = cloudHarnessRaw(config)
	case "thread/settings/update":
		// The stock thread retains the selected effort between turns.
	case "turn/steer":
		return g.prepareSteer(b, id, thread, msg, params)
	case "turn/start":
		if g.display == nil || thread.ticket != "" {
			return nil, true, errors.New("wait for the current Gemini turn to finish")
		}
		task, err := geminiInput(params["input"])
		if err != nil {
			return nil, true, err
		}
		// Wait for acknowledgement so a turn-specific profile cannot race
		// with the first tool invocation or child launch.
		accepted := make(chan struct{})
		rpc.accepted = accepted
		ticket, err := g.display.register(id, func(c context.Context, emit func(string) error, native geminiNative) error {
			select {
			case <-c.Done():
				return c.Err()
			case <-accepted:
			}
			g.mu.Lock()
			current := g.threads[id]
			g.mu.Unlock()
			return g.runTask(c, b, id, variant, current.scope, task, emit, native)
		})
		if err != nil {
			return nil, true, err
		}
		rpc.ticket = ticket
		metadata := cloudHarnessObject(params["responsesapiClientMetadataPatch"])
		metadata["cq_acp_task"] = cloudHarnessRaw(ticket)
		params["responsesapiClientMetadataPatch"] = cloudHarnessRaw(metadata)
		params["model"] = cloudHarnessRaw(entry.Slug)
		params["effort"] = cloudHarnessRaw(rpc.effort)
		g.mu.Lock()
		thread.ticket, thread.turn = ticket, ""
		g.threads[id] = thread
		g.mu.Unlock()
	default:
		return nil, true, errors.New("Gemini requires a separate turn. Wait for the current turn to finish")
	}
	g.track(key, rpc)
	return geminiMessage(msg, params), true, nil
}

func geminiMessage(msg, params cloudMessage) []byte {
	updated := cloudHarnessClone(msg)
	updated["params"] = cloudHarnessRaw(params)
	return append(cloudHarnessRaw(updated), '\n')
}

func geminiEffort(params cloudMessage) string {
	mode := cloudHarnessObject(params["collaborationMode"])
	if e := cloudHarnessString(cloudHarnessObject(mode["settings"]), "reasoning_effort"); e != "" {
		return e
	}
	if e := cloudHarnessString(params, "effort"); e != "" {
		return e
	}
	return cloudHarnessString(cloudHarnessObject(params["config"]), "model_reasoning_effort")
}

func (g *geminiDesktop) track(key string, rpc geminiRPC) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.pending == nil {
		g.pending = make(map[string]geminiRPC)
	}
	g.pending[key] = rpc
}

// observe handles only replies to the exact local RPC and native turn ends.
// Normal Codex traffic retains its original bytes.
func (g *geminiDesktop) observe(raw []byte) []byte {
	if g == nil {
		return raw
	}
	g.mu.Lock()
	var msg cloudMessage
	defer g.mu.Unlock()
	if len(g.pending) == 0 && (len(g.threads) == 0 ||
		!bytes.Contains(raw, []byte("item/completed")) && !bytes.Contains(raw, []byte("sendInput")) && !bytes.Contains(raw, []byte("thread/settings/updated")) && !bytes.Contains(raw, []byte("turn/started")) && !bytes.Contains(raw, []byte("turn/completed")) && !bytes.Contains(raw, []byte("thread/closed"))) {
		return raw
	}
	if msg == nil && json.Unmarshal(raw, &msg) != nil {
		return raw
	}
	method := msg.method()
	if (method == "item/completed" || method == "item/started") && g.display != nil {
		g.observeChild(cloudHarnessObject(msg["params"]), method == "item/started")
	}
	if method == "thread/settings/updated" {
		id := cloudThreadID(msg["params"])
		if t, ok := g.threads[id]; ok {
			actual := cloudHarnessObject(cloudHarnessObject(msg["params"])["threadSettings"])
			t.scope = t.scope.updated(actual)
			t.scope.revision++
			g.threads[id] = t
		}
	}
	if method == "turn/started" {
		id := cloudThreadID(msg["params"])
		g.startTurn(id, cloudHarnessString(cloudHarnessObject(cloudHarnessObject(msg["params"])["turn"]), "id"))
	}
	if method == "turn/completed" || method == "thread/closed" {
		id := cloudThreadID(msg["params"])
		completed := cloudHarnessString(cloudHarnessObject(cloudHarnessObject(msg["params"])["turn"]), "id")
		if method == "thread/closed" || completed == g.earlyChildren[id].turn {
			delete(g.earlyChildren, id)
		}
		if current, ok := g.threads[id]; ok {
			if method == "turn/completed" {
				if completed != "" && current.turn != "" && current.turn != completed {
					return raw
				}
			}
			if current.parent != "" {
				g.display.forgetChild(id)
				current.turn, current.assignment = "", ""
				g.threads[id] = current
			}
			if current.ticket != "" {
				g.display.discard(current.ticket)
				current.ticket = ""
				g.threads[id] = current
			}
			if method == "thread/closed" {
				delete(g.threads, id)
			}
		}
	}
	if method != "" || len(msg["id"]) == 0 {
		return raw
	}
	key := cloudHarnessID(msg["id"])
	rpc, ok := g.pending[key]
	if !ok {
		return raw
	}
	delete(g.pending, key)
	if rpc.steer != nil {
		rpc.steer.ack(msg)
		return raw
	}
	if rpc.catalogueReply != nil {
		rpc.catalogueReply <- raw
		return nil
	}
	if len(msg["error"]) != 0 {
		if rpc.ticket != "" {
			g.display.discard(rpc.ticket)
			t := g.threads[rpc.thread]
			t.ticket = ""
			g.threads[rpc.thread] = t
		}
		return raw
	}
	result := cloudHarnessObject(msg["result"])
	id := rpc.thread
	if rpc.method == "thread/start" || rpc.method == "thread/resume" {
		id = cloudThreadID(msg["result"])
		actual := cloudHarnessString(result, "model")
		if id == "" || cloudHarnessString(result, "modelProvider") != geminiProvider ||
			actual != "" && actual != rpc.model || rpc.method == "thread/resume" && id != rpc.thread {
			return cloudHarnessRaw(map[string]any{"id": msg["id"], "error": map[string]any{"code": -32000, "message": "Codex did not select the local Gemini agent"}})
		}
	}
	if g.threads == nil {
		g.threads = make(map[string]geminiThread)
	}
	t := g.threads[id]
	if (rpc.method == "turn/start" || rpc.method == "thread/settings/update") && t.scope.revision == rpc.scope.revision {
		// A native settings event takes precedence over a stale request.
		t.scope = rpc.scope
	}
	if rpc.method == "thread/start" || rpc.method == "thread/resume" {
		t.scope = geminiNativeScope(result)
		t.scope.plan = rpc.scope.plan || t.scope.plan
	}
	if rpc.method == "turn/start" && t.ticket == rpc.ticket {
		t.turn = cloudHarnessString(cloudHarnessObject(result["turn"]), "id")
		if rpc.accepted != nil {
			defer close(rpc.accepted)
		}
	}
	g.threads[id] = t
	if t.model != rpc.model || t.effort != rpc.effort {
		t.model, t.effort = rpc.model, rpc.effort
		g.threads[id] = t
		if err := g.saveSelection(id, rpc.model, rpc.effort); err != nil {
			if rpc.ticket != "" {
				g.display.discard(rpc.ticket)
			}
			return cloudHarnessRaw(map[string]any{"id": msg["id"], "error": map[string]any{"code": -32000, "message": "Could not save Gemini selection"}})
		}
	}
	return raw
}

// If the stock catalogue itself is rate-limited the signed-in Google agent
// can still handle tasks. Preserve other errors, including policy failures.
func (g *geminiDesktop) pickerReply(raw []byte, provider string, available bool) []byte {
	var msg cloudMessage
	if json.Unmarshal(raw, &msg) != nil {
		return raw
	}
	result := cloudHarnessObject(msg["result"])
	var data []json.RawMessage
	if failure := msg["error"]; len(failure) != 0 {
		if !available {
			return raw
		}
		// Desktop refreshes the active provider separately. Codex only
		// knows our provider inside this thread, not in global config.
		var rpcErr struct {
			Code int
			Data struct{ Type, ModelProvider string }
		}
		if json.Unmarshal(failure, &rpcErr) != nil {
			return raw
		}
		localOnly := provider == geminiProvider && rpcErr.Code == -32600 &&
			rpcErr.Data.Type == "modelProviderNotConfigured" && rpcErr.Data.ModelProvider == geminiProvider
		if rpcErr.Code != 429 && !localOnly {
			return raw
		}
		delete(msg, "error")
		result = cloudMessage{"nextCursor": cloudHarnessRaw(nil)}
	} else if json.Unmarshal(result["data"], &data) != nil {
		return raw
	}
	if provider == geminiProvider {
		if !available {
			return raw
		}
		data = nil
		result["nextCursor"] = cloudHarnessRaw(nil)
	}
	if available {
		for _, e := range g.entries {
			data = append(data, cloudHarnessRaw(e.picker()))
		}
	}
	if provider != geminiProvider {
		orderPicker(data, userdirs.Roots{Config: g.config, Cache: g.cache})
	}
	result["data"] = cloudHarnessRaw(data)
	msg["result"] = cloudHarnessRaw(result)
	return cloudHarnessRaw(msg)
}

// Desktop also writes the selection to the shared Codex configuration. The
// CLI cannot use a per-process ACP display, so keep this choice per thread.
// Let the native server handle version checks and issue the real write result
// even when the remaining batch is empty.
func geminiConfigWrite(msg cloudMessage, raw []byte) []byte {
	params := cloudHarnessObject(msg["params"])
	var edits []cloudMessage
	single := msg.method() == "config/value/write"
	if single {
		edits = []cloudMessage{params}
	} else if json.Unmarshal(params["edits"], &edits) != nil {
		return raw
	}
	if !slices.ContainsFunc(edits, func(edit cloudMessage) bool {
		return cloudHarnessString(edit, "keyPath") == "model" && strings.HasPrefix(cloudHarnessString(edit, "value"), geminiPrefix)
	}) {
		return raw
	}
	if single {
		delete(params, "keyPath")
		delete(params, "value")
		delete(params, "mergeStrategy")
		edits = []cloudMessage{}
	} else {
		edits = slices.DeleteFunc(edits, func(edit cloudMessage) bool {
			key := cloudHarnessString(edit, "keyPath")
			return key == "model" || key == "model_reasoning_effort"
		})
	}
	params["edits"] = cloudHarnessRaw(edits)
	updated := cloudHarnessClone(msg)
	updated["method"] = cloudHarnessRaw("config/batchWrite")
	return geminiMessage(updated, params)
}
