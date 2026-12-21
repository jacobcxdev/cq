package codexdesktop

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

func desktopChildSource(info cloudMessage) (parent, path string, spawned bool) {
	source := cloudHarnessObject(info["source"])
	raw, ok := cloudHarnessObject(source["subAgent"])["thread_spawn"]
	spawn := cloudHarnessObject(raw)
	return cloudHarnessString(spawn, "parent_thread_id"), cloudHarnessString(spawn, "agent_path"), ok
}

func (g *geminiDesktop) desktopThread(method, id string) (geminiThread, bool, error) {
	g.mu.Lock()
	thread, known := g.threads[id]
	g.mu.Unlock()
	if method == "thread/resume" && !known && id != "" {
		path := filepath.Join(g.threadDir(id), "selection.json")
		data, err := ReadOwned(path, g.threadDir(id))
		if err == nil {
			var saved desktopSelection
			if json.Unmarshal(data, &saved) != nil || saved.Model == "" ||
				saved.Provider == "" && !desktopUsesACP(saved.Model) ||
				saved.Provider != "" && saved.Provider != geminiProvider && saved.Provider != "openai" {
				return geminiThread{}, false, antigravity.ErrSessionUnavailable
			}
			if saved.Provider == "" {
				saved.Provider = geminiProvider
			}
			thread = geminiThread{usage: saved.Usage, model: saved.Model, effort: saved.Effort, provider: saved.Provider, lastTurn: saved.LastTurn, needsHistory: saved.NeedsHistory}
			known = true
		} else if !errors.Is(err, os.ErrNotExist) {
			return geminiThread{}, false, antigravity.ErrSessionUnavailable
		}
	}
	return thread, known, nil
}

func (g *geminiDesktop) preparePicker(b *cloudBridge, msg, params cloudMessage, raw []byte) ([]byte, bool, error) {
	key := cloudHarnessID(msg["id"])
	provider := cloudHarnessString(params, "modelProvider")
	switch msg.method() {
	case "model/list":
		if key == "" || provider != "" && provider != "openai" && provider != geminiProvider {
			return raw, false, nil
		}
		// Desktop asks for the current thread's provider. Antigravity only
		// exists inside the thread, so fetch the same native catalogue and
		// continuation pages as an OpenAI chat, even when agy is offline.
		if provider == geminiProvider {
			params["modelProvider"] = cloudHarnessRaw("openai")
			raw = geminiMessage(msg, params)
		}
		if cloudHarnessString(params, "cursor") != "" {
			return raw, false, nil
		}
		// Discover alongside the native list. Only this reply waits for agy.
		// Other threads, including interrupts, continue in both directions.
		rpc := geminiRPC{method: msg.method(), model: provider}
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
	default:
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

}

func (g *geminiDesktop) prepareAgentTurn(msg, params cloudMessage, thread geminiThread, rpc geminiRPC, variant string, task geminiTask, b *cloudBridge) ([]byte, bool, error) {
	id := rpc.thread
	// A full replay has no trusted ACP cursor. If a previous reset stopped
	// after saving the selection, never append retained history to its old
	// session. Missing or unreadable state still fails closed.
	if thread.needsHistory && thread.lastTurn == "" {
		session, err := g.session(id)
		if err != nil || session != "" && SaveJSON(filepath.Join(g.threadDir(id), "session.json"), geminiFirstUse) != nil {
			return nil, true, antigravity.ErrSessionUnavailable
		}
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
	if thread.parent != "" {
		// The child may be switching models. Its confirmed selection
		// remains unchanged until Codex acknowledges this request.
		d := g.display
		d.mu.Lock()
		if live := d.tasks[ticket]; live != nil {
			live.directChildModel = rpc.model
		}
		d.mu.Unlock()
	}
	metadata := cloudHarnessObject(params["responsesapiClientMetadataPatch"])
	metadata["cq_acp_task"] = cloudHarnessRaw(ticket)
	params["responsesapiClientMetadataPatch"] = cloudHarnessRaw(metadata)
	params["model"] = cloudHarnessRaw(rpc.model)
	params["effort"] = cloudHarnessRaw(rpc.effort)
	g.mu.Lock()
	if g.threads == nil {
		g.threads = make(map[string]geminiThread)
	}
	thread.ticket, thread.turn = ticket, ""
	g.threads[id] = thread
	g.mu.Unlock()
	g.track(cloudHarnessID(msg["id"]), rpc)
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
	if len(g.pending) == 0 && (len(g.threads) == 0 && len(g.nativeParents) == 0 ||
		!bytes.Contains(raw, []byte("thread/reverted")) && !bytes.Contains(raw, []byte("thread/tokenUsage/updated")) && !bytes.Contains(raw, []byte("item/completed")) && !bytes.Contains(raw, []byte("sendInput")) && !bytes.Contains(raw, []byte("thread/settings/updated")) && !bytes.Contains(raw, []byte("turn/started")) && !bytes.Contains(raw, []byte("turn/completed")) && !bytes.Contains(raw, []byte("thread/closed"))) {
		return raw
	}
	if msg == nil && json.Unmarshal(raw, &msg) != nil {
		return raw
	}
	method := msg.method()
	if method == "thread/reverted" {
		id := cloudThreadID(msg["params"])
		if t, ok := g.threads[id]; ok && t.ticket == "" {
			// ACP cannot undo a prompt. Drop the old session and replay only
			// the retained, visible native history on the next Gemini turn.
			t.lastTurn, t.turn, t.usage, t.needsHistory = "", "", nil, true
			g.threads[id] = t
			// Write the replay requirement first. If either write fails the
			// other still prevents reusing the discarded session on resume.
			_ = g.saveDesktopSelection(id, t.selection())
			_ = SaveJSON(filepath.Join(g.threadDir(id), "session.json"), geminiFirstUse)
		}
		return raw
	}
	if method == "thread/tokenUsage/updated" {
		// Local envelope estimates have no provider window and include the
		// display transcript. ACP readings go directly to the Desktop client.
		if t := g.threads[cloudThreadID(msg["params"])]; desktopUsesACP(t.model) || t.ticket != "" {
			return nil
		}
		return raw
	}
	if (method == "item/completed" || method == "item/started") && g.display != nil {
		params := cloudHarnessObject(msg["params"])
		if method == "item/completed" {
			g.observeQueued(params)
		}
		g.observeChild(params, method == "item/started")
	}
	if method == "thread/settings/updated" {
		id := cloudThreadID(msg["params"])
		actual := cloudHarnessObject(cloudHarnessObject(msg["params"])["threadSettings"])
		if p, ok := g.nativeParents[id]; ok {
			p.scope = p.scope.updated(actual)
			p.scope.revision++
			g.nativeParents[id] = p
		}
		if t, ok := g.threads[id]; ok {
			t.scope = t.scope.updated(actual)
			t.scope.revision++
			g.threads[id] = t
		}
	}
	if method == "turn/started" {
		id := cloudThreadID(msg["params"])
		turn := cloudHarnessString(cloudHarnessObject(cloudHarnessObject(msg["params"])["turn"]), "id")
		if p, ok := g.nativeParents[id]; ok {
			p.turn = turn
			g.nativeParents[id] = p
		} else {
			g.startTurn(id, turn)
		}
	}
	if method == "turn/completed" || method == "thread/closed" {
		id := cloudThreadID(msg["params"])
		completed := cloudHarnessString(cloudHarnessObject(cloudHarnessObject(msg["params"])["turn"]), "id")
		if method == "thread/closed" || completed == g.earlyChildren[id].turn {
			delete(g.earlyChildren, id)
		}
		if p, ok := g.nativeParents[id]; ok {
			if method == "thread/closed" {
				delete(g.nativeParents, id)
			} else if p.turn == completed {
				p.turn = ""
				g.nativeParents[id] = p
			}
		}
		if current, ok := g.threads[id]; ok {
			if method == "turn/completed" {
				if completed != "" && current.turn != "" && current.turn != completed {
					return raw
				}
			}
			if current.parent != "" {
				g.display.forgetChild(id)
				// Only a completed ACP ticket advances the history cursor. A
				// native follow-up must still be imported on the next switch.
				current.turn, current.assignment = "", ""
				g.threads[id] = current
			}
			if current.ticket != "" {
				g.display.discard(current.ticket)
				current.ticket = ""
				compact := current.compact
				current.compact = nil
				status := cloudHarnessString(cloudHarnessObject(cloudHarnessObject(msg["params"])["turn"]), "status")
				if status == "interrupted" && compact == nil && current.usage != nil {
					// Stop retains the chat, but a partial reading cannot drive the next compact.
					current.usage = &geminiUsage{Total: current.usage.Total}
					_ = g.saveDesktopSelection(id, current.selection())
				}
				if method == "turn/completed" && completed != "" && status == "completed" {
					prior := current
					current.lastTurn, current.needsHistory = completed, false
					matchingCompact := compact != nil && current.matchesGeminiSelection(compact.model, compact.effort)
					if matchingCompact {
						current.usage = compact.usage
					}
					if compact != nil && g.saveCheckpoint(id, compact.next, prior.selection(), current.selection()) != nil {
						g.threads[id] = prior
						params := cloudHarnessObject(msg["params"])
						turn := cloudHarnessObject(params["turn"])
						turn["status"] = cloudHarnessRaw("failed")
						turn["error"] = cloudHarnessRaw(map[string]any{"message": "Could not save the Gemini checkpoint. The previous conversation remains active."})
						params["turn"] = cloudHarnessRaw(turn)
						return geminiMessage(msg, params)
					}
					if compact == nil {
						// A later switch can replay a larger prefix if persistence fails.
						_ = g.saveDesktopSelection(id, current.selection())
					} else if matchingCompact && current.usage != nil && current.usage.Window > 0 {
						raw = bytes.Join([][]byte{cloudHarnessRaw(current.usage.notification(id, completed)), raw}, []byte("\n"))
					}
				}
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
	if failure := msg["error"]; len(failure) != 0 && !bytes.Equal(bytes.TrimSpace(failure), []byte("null")) {
		if rpc.ticket != "" {
			g.display.discard(rpc.ticket)
			if t := g.threads[rpc.thread]; t.ticket == rpc.ticket {
				if t.model == "" {
					// A direct first turn held only a provisional ticket. On
					// retry recover the verified selection from the binding.
					delete(g.threads, rpc.thread)
				} else {
					t.ticket = ""
					t.compact = nil
					g.threads[rpc.thread] = t
				}
			}
		}
		return raw
	}
	if rpc.method == "thread/compact/start" {
		return raw
	}
	if rpc.nativeParent {
		g.acceptNativeParent(rpc, msg["result"])
		return raw
	}
	result := cloudHarnessObject(msg["result"])
	id := rpc.thread
	opening := rpc.method == "thread/start" || rpc.method == "thread/resume" || rpc.method == "thread/fork"
	if opening {
		id = cloudThreadID(msg["result"])
		if rpc.method == "thread/fork" {
			_, known := g.threads[id]
			if _, err := os.Lstat(g.threadDir(id)); known || !errors.Is(err, os.ErrNotExist) ||
				!validDesktopFork(result, rpc.thread, id, rpc.provider, rpc.model) {
				return cloudHarnessRaw(map[string]any{"id": msg["id"], "error": map[string]any{"code": -32000, "message": "Could not verify the new Gemini branch"}})
			}
		}
		actual := cloudHarnessString(result, "model")
		if id == "" || cloudHarnessString(result, "modelProvider") != rpc.provider ||
			actual != "" && actual != rpc.model || rpc.method == "thread/resume" && id != rpc.thread {
			return cloudHarnessRaw(map[string]any{"id": msg["id"], "error": map[string]any{"code": -32000, "message": "Codex did not select the requested model"}})
		}
	}
	if g.threads == nil {
		g.threads = make(map[string]geminiThread)
	}
	t := g.threads[id]
	if rpc.method == "thread/resume" {
		// Re-establish the parent from Codex, including chats created before
		// CQ recorded a selection. A path supplied by a client is not proof.
		info := cloudHarnessObject(result["thread"])
		if parent, path, spawned := desktopChildSource(info); spawned {
			if parent == "" || parent == id || t.parent != "" && (parent != t.parent || path != t.path) {
				return cloudHarnessRaw(map[string]any{"id": msg["id"], "error": map[string]any{"code": -32000, "message": "Could not verify the resumed child’s parent"}})
			}
			t.parent, t.path = parent, path
		}
	}
	if (rpc.method == "turn/start" || rpc.method == "thread/settings/update") && t.scope.revision == rpc.scope.revision {
		// A native settings event takes precedence over a stale request.
		t.scope = rpc.scope
	}
	if opening {
		t.scope = geminiNativeScope(result)
		t.scope.plan = rpc.scope.plan || t.scope.plan
		if rpc.children {
			g.rememberParent(id, rpc.provider, rpc.model, t.scope)
		} else {
			delete(g.nativeParents, id)
		}
	}
	if rpc.method == "turn/start" && t.ticket == rpc.ticket {
		t.turn = cloudHarnessString(cloudHarnessObject(result["turn"]), "id")
		if rpc.accepted != nil {
			defer close(rpc.accepted)
		}
	}
	previous := t.selection()
	t.usage = t.selectionUsage(rpc.model, rpc.effort)
	t.model, t.effort, t.provider = rpc.model, rpc.effort, rpc.provider
	// A turn may have completed while this resume was in flight.
	if rpc.method == "thread/resume" && previous.Model == rpc.model {
		rpc.needsHistory = previous.NeedsHistory
	} else if opening {
		t.lastTurn = rpc.lastTurn
		t.usage = rpc.usage
	}
	t.needsHistory = rpc.needsHistory
	g.threads[id] = t
	if saved := t.selection(); previous != saved {
		if err := g.saveDesktopSelection(id, saved); err != nil {
			if rpc.ticket != "" {
				g.display.discard(rpc.ticket)
			}
			return cloudHarnessRaw(map[string]any{"id": msg["id"], "error": map[string]any{"code": -32000, "message": "Could not save model selection"}})
		}
	}
	// Restore the last measured window even before the next ACP request.
	if rpc.method == "thread/resume" && desktopUsesACP(t.model) && t.lastTurn != "" && t.usage != nil && t.usage.Window > 0 && t.usage.Last.Tokens >= 0 && t.usage.Last.Tokens <= t.usage.Window {
		return bytes.Join([][]byte{bytes.TrimRight(raw, "\n"), cloudHarnessRaw(t.usage.notification(id, t.lastTurn))}, []byte("\n"))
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
	if available {
		seen := make(map[string]bool)
		for _, row := range data {
			v := cloudHarnessObject(row)
			seen[cloudHarnessString(v, "model")] = true
			seen[cloudHarnessString(v, "id")] = true
		}
		for _, e := range g.modelEntries() {
			if !seen[e.Slug] {
				data = append(data, cloudHarnessRaw(e.picker()))
			}
		}
	}
	orderPicker(data, userdirs.Roots{Config: g.config, Cache: g.cache})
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
