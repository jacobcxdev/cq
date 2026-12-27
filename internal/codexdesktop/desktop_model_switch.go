package codexdesktop

import (
	"errors"
	"path/filepath"
	"strings"
	"time"

	"github.com/jacobcxdev/cq/internal/antigravity"
	"github.com/jacobcxdev/cq/internal/userdirs"
)

var errDesktopSwitch = errors.New("could not verify this chat’s model selection. Reopen the chat and try again")

// Both local and remote picker choices use the same model and task routing. The
// existing proxy decides the upstream for Responses models. Only the ACP
// transport needs an extra task ticket and a separate continuity cursor.
func (b *cloudBridge) prepareDesktopModel(source string, g *geminiDesktop, msg cloudMessage, raw []byte) ([]byte, bool, error) {
	method := msg.method()
	switch method {
	case "config/value/write", "config/batchWrite":
		if source != "stdio" {
			return raw, false, nil
		}
		return geminiConfigWrite(msg, raw), false, nil
	case "model/list", "thread/start", "thread/resume", "thread/settings/update", "thread/fork", "turn/start", "turn/steer", "thread/queue/add", "thread/queue/start", "thread/compact/start":
	default:
		return raw, false, nil
	}
	params := cloudHarnessObject(msg["params"])
	model := cloudHarnessRequestedModel(params)
	provider := cloudHarnessString(params, "modelProvider")
	selected := desktopUsesACP(model)
	if direct := cloudHarnessModel(params); direct != model && (selected || desktopUsesACP(direct)) {
		return nil, true, errDesktopSwitch
	}
	if g == nil {
		if selected {
			return nil, true, antigravity.ErrUnavailable
		}
		return raw, false, nil
	}
	id := cloudThreadID(msg["params"])
	key := cloudHarnessRequestKey(source, msg["id"])
	if source != "stdio" && len(msg["id"]) == 0 {
		return raw, false, nil
	}
	rpc := geminiRPC{method: method, thread: id, model: model, effort: geminiEffort(params)}
	if method == "model/list" {
		if source != "stdio" {
			// Keep the reply on the requesting gateway stream. Discovery must
			// never block the native output reader or write to local stdio.
			if (provider == "" || provider == "openai") && cloudHarnessString(params, "cursor") == "" && g.discover(b.ctx) == nil {
				g.track(key, rpc)
			}
			return raw, false, nil
		}
		return g.preparePicker(b, msg, params, raw)
	}
	thread, known, err := g.desktopThread(method, id)
	if err != nil {
		return nil, true, err
	}
	origin, bound, chosen := b.harness.desktopBinding(source, id)
	if source != "stdio" {
		// Native-only gateway traffic already goes through gatewayParent.
		// A remote turn needs its own confirmed subscription, even when
		// Desktop happens to have the same conversation open.
		if !selected && !desktopUsesACP(thread.model) && !desktopUsesACP(bound) && !desktopUsesACP(chosen) && thread.ticket == "" {
			return raw, false, nil
		}
		if method != "thread/start" && method != "thread/resume" && origin == "" {
			return nil, true, errDesktopSwitch
		}
	}
	// Steering belongs to the in-flight turn, even if the next model has
	// already been selected in the picker.
	if method == "turn/steer" {
		if thread.ticket != "" {
			return g.prepareSteer(b, key, id, thread, msg, params)
		}
		if !selected {
			return raw, false, nil
		}
		return nil, true, errDesktopSwitch
	}

	if rpc.model == "" {
		if known {
			rpc.model = thread.model
		} else {
			rpc.model = chosen
		}
	}
	acp := desktopUsesACP(rpc.model)
	queued := method == "thread/queue/add" || method == "thread/queue/start"
	if queued && (thread.ticket != "" || bound == rpc.model) {
		return raw, false, nil
	}
	// A native chat can lose its Desktop MCP before any model switch.
	// Keep CQ-routed subscriptions recoverable even without Antigravity.
	opening := method == "thread/start" || method == "thread/resume" || method == "thread/fork"
	if opening && !known && !acp && !desktopUsesACP(bound) && (provider == "" || provider == "openai") &&
		environmentValue(b.deps.environment, "OPENAI_BASE_URL") != "" {
		config := cloudHarnessObject(params["config"])
		config["thread_unload_delay_secs"] = cloudHarnessRaw(desktopUnloadSeconds)
		if key != "" && key != "null" && g.prepareNativeParent(b, &rpc, params) {
			g.track(key, rpc)
			return geminiMessage(msg, params), true, nil
		}
		params["config"] = cloudHarnessRaw(config)
		return geminiMessage(msg, params), true, nil
	}
	if method == "thread/fork" {
		if !acp && !desktopUsesACP(bound) {
			return raw, false, nil
		}
		// A rollout path overrides threadId. Only fork the selected, local
		// subscription by ID, with Codex deciding the retained range.
		if !acp || !known || thread.parent != "" || bound != thread.model || !desktopUsesACP(bound) ||
			origin == "" || origin != thread.provider || provider != "" && provider != origin ||
			len(params["path"]) != 0 && string(params["path"]) != "null" || string(params["ephemeral"]) == "true" {
			return nil, true, errDesktopSwitch
		}
	}
	if method == "thread/compact/start" {
		if !acp && !desktopUsesACP(bound) {
			return raw, false, nil
		}
		if !known || !acp || bound == "" || origin != thread.provider || thread.model != rpc.model {
			return nil, true, errDesktopSwitch
		}
	}
	tracked := known || acp
	if !tracked {
		if method == "turn/start" && key != "" && key != "null" && (bound == "" || rpc.model == bound) {
			g.mu.Lock()
			p, ok := g.nativeParents[id]
			g.mu.Unlock()
			if ok {
				rpc.nativeParent = true
				rpc.scope = p.scope.updated(params)
				g.track(key, rpc)
				return raw, false, nil
			}
		}
		// Only changes on a CQ-routed thread can require a fresh Responses socket.
		if method != "turn/start" || origin != "openai" || bound == "" || rpc.model == bound || environmentValue(b.deps.environment, "OPENAI_BASE_URL") == "" {
			return raw, false, nil
		}
	}
	if key == "" || key == "null" || rpc.model == "" {
		return nil, true, errDesktopSwitch
	}
	// Codex pins the provider. Only the local Responses endpoint
	// changes when switching between ACP and native models.
	if !known && method != "thread/start" && (origin == "" || method == "thread/resume") {
		return nil, true, errDesktopSwitch
	}
	if provider != "" && provider != "openai" || origin != "" && origin != "openai" {
		return nil, true, errDesktopSwitch
	}
	rpc.provider = "openai"
	if thread.parent != "" && (rpc.model != thread.model || bound != "" && bound != rpc.model) {
		if !acp && !g.nativeChildModel(rpc.model) ||
			!b.harness.confirmIdleChild(source, rpc, thread, params) {
			return nil, true, errDesktopSwitch
		}
	}
	if rpc.effort == "" && rpc.model == thread.model {
		rpc.effort = thread.effort
	}
	rpc.lastTurn = thread.lastTurn
	rpc.usage = thread.selectionUsage(rpc.model, rpc.effort)
	rpc.needsHistory = thread.needsHistory || acp && method != "thread/start" && !desktopUsesACP(thread.model)
	var variant string
	if acp {
		entry, err := g.entry(b.ctx, rpc.model)
		if err != nil {
			return nil, true, err
		}
		if rpc.effort == "" {
			rpc.effort = entry.Default
		}
		variant = entry.variants[rpc.effort]
		if variant == "" {
			return nil, true, errors.New("choose an available Gemini reasoning effort")
		}
	}
	rpc.scope = thread.scope.updated(params)
	switch method {
	case "thread/start", "thread/resume", "thread/fork":
		if method == "thread/fork" {
			// The parent ACP session may contain turns the fork discards.
			// Import visible history only from the new native child.
			rpc.lastTurn, rpc.usage, rpc.needsHistory = "", nil, true
			if rpc.scope.cwd != "" {
				params["cwd"] = cloudHarnessRaw(rpc.scope.cwd)
			}
		}
		route, err := g.modelRoute(b, rpc.provider, rpc.model)
		if err != nil {
			return nil, true, err
		}
		route.apply(params)
		rpc.children = route.children
		params["model"] = cloudHarnessRaw(rpc.model)
		if method == "thread/start" {
			params["allowProviderModelFallback"] = cloudHarnessRaw(false)
		}
		if rpc.effort != "" {
			config := cloudHarnessObject(params["config"])
			config["model_reasoning_effort"] = cloudHarnessRaw(rpc.effort)
			params["config"] = cloudHarnessRaw(config)
		}
	case "thread/settings/update":
		// Native settings apply to the next turn. Never detach an active one.
	case "turn/start", "thread/queue/add", "thread/queue/start", "thread/compact/start":
		compact := method == "thread/compact/start"
		if thread.ticket != "" {
			// Codex can attach a second turn/start to the running turn.
			// Keep its native acknowledgement and reserve only the new
			// input for ACP, without replacing the active task.
			if method == "turn/start" && thread.matchesGeminiSelection(rpc.model, rpc.effort) {
				return g.prepareSteer(b, key, id, thread, msg, params)
			}
			return nil, true, errors.New("wait for the current Gemini turn to finish")
		}
		rebind := desktopNeedsRebind(bound, rpc.model, userdirs.Roots{Config: g.config, Cache: g.cache})
		// Codex rejects direct settings updates for path-based children.
		// Detaching first would also prevent restoring the original route.
		if rebind && thread.parent != "" && thread.path != "" {
			return nil, true, errors.New("send work to multi-agent v2 sub-agents through their parent")
		}
		if rebind && (acp || desktopUsesACP(bound)) {
			if err := b.harness.prepareFirstDesktopSwitch(source, id, rpc.provider); err != nil {
				return nil, true, err
			}
		}
		var task geminiTask
		if acp && !queued && !compact {
			task, err = geminiTurnInput(params)
			if err != nil {
				return nil, true, err
			}
			// Interrupted turns do not advance the confirmed ACP cursor.
			// Include the unfinished request even after a bridge restart.
			if rpc.needsHistory || task.resume {
				if origin != rpc.provider {
					return nil, true, errDesktopSwitch
				}
				prefix, err := geminiHistoryForTurn(b.ctx, b.harness, id, rpc.lastTurn, &task)
				if err != nil {
					return nil, true, err
				}
				task.history = prefix
			}
		}
		if rebind {
			route, err := g.modelRoute(b, rpc.provider, rpc.model)
			if err != nil {
				return nil, true, err
			}
			scope, err := b.harness.switchDesktopRoute(source, id, rpc.model, rpc.effort, route)
			if err != nil {
				return nil, true, err
			}
			thread.scope = scope
			rpc.scope = scope.updated(params)
			g.mu.Lock()
			if route.children {
				g.rememberParent(id, rpc.provider, rpc.model, rpc.scope)
			} else {
				delete(g.nativeParents, id)
			}
			g.mu.Unlock()
		}
		if compact {
			return g.prepareCompact(b, key, raw, thread, rpc, variant)
		}
		if queued {
			g.mu.Lock()
			if t, ok := g.threads[id]; ok {
				t.scope = rpc.scope
				t.needsHistory = rpc.needsHistory
				g.threads[id] = t
			}
			g.mu.Unlock()
			return raw, false, nil
		}
		if !acp {
			if tracked {
				g.track(key, rpc)
			}
			return raw, tracked, nil
		}
		if g.display == nil || b.harness != nil && (origin != rpc.provider || bound == "") {
			return nil, true, errDesktopSwitch
		}
		return g.prepareAgentTurn(key, msg, params, thread, rpc, variant, task, b)
	default:
		return raw, false, nil
	}
	g.track(key, rpc)
	return geminiMessage(msg, params), true, nil
}

func validDesktopFork(result cloudMessage, parent, child, provider, model string) bool {
	info := cloudHarnessObject(result["thread"])
	return parent != "" && child != "" && child != parent && cloudHarnessString(info, "id") == child &&
		cloudHarnessString(info, "forkedFromId") == parent && string(info["ephemeral"]) == "false" &&
		cloudHarnessString(info, "modelProvider") == provider && cloudHarnessString(result, "modelProvider") == provider &&
		cloudHarnessString(result, "model") == model
}

// Spawned threads inherit their parent's provider. Confirm the original
// Codex ancestry before changing either the selected model or its binding.
func (h *cloudHarness) confirmIdleChild(source string, rpc geminiRPC, child geminiThread, params cloudMessage) bool {
	if h == nil || rpc.thread == "" || rpc.thread == child.parent || child.turn != "" ||
		child.ticket != "" || child.assignment != "" || child.compact != nil {
		return false
	}
	if rpc.method == "thread/resume" {
		if len(params["path"]) != 0 && string(params["path"]) != "null" ||
			len(params["history"]) != 0 && string(params["history"]) != "null" {
			return false
		}
	} else {
		h.mu.Lock()
		ok := h.threads[rpc.thread].canSwitchDesktopRoute(source, rpc.provider)
		h.mu.Unlock()
		if !ok {
			return false
		}
	}
	result, err := h.call("thread/read", map[string]any{"threadId": rpc.thread, "includeTurns": false})
	info := cloudHarnessObject(result["thread"])
	parent, path, spawned := desktopChildSource(info)
	return err == nil && cloudHarnessString(info, "id") == rpc.thread && string(info["ephemeral"]) == "false" &&
		cloudHarnessString(info, "modelProvider") == rpc.provider && cloudHarnessString(cloudHarnessObject(info["status"]), "type") == "idle" &&
		spawned && parent == child.parent && path == child.path
}

// The native provider is fixed for the lifetime of a Codex thread. The
// selected model can move freely between CQ's Responses router and local ACP.
// Only the latter needs a ticket. Never choose a substitute on failure.
type desktopRoute struct {
	provider, base, catalogue string
	acp, children             bool
}

func (g *geminiDesktop) modelRoute(b *cloudBridge, provider, model string) (desktopRoute, error) {
	acp := desktopUsesACP(model)
	if !acp && provider == "openai" {
		if route, ok := g.nativeParentRoute(b, model); ok {
			route.provider = provider
			return route, nil
		}
	}
	return g.route(b, provider, acp)
}

func (g *geminiDesktop) route(b *cloudBridge, provider string, acp bool) (desktopRoute, error) {
	route := desktopRoute{provider: provider, acp: acp, catalogue: filepath.Join(g.root, "models.json")}
	if provider != "openai" {
		return route, errDesktopSwitch
	}
	if acp {
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.display == nil {
			d, err := newGeminiDisplay(b.ctx)
			if err != nil {
				return route, errors.New("could not start the local Gemini display")
			}
			g.display = d
		}
		g.display.bindBridge(b)
		route.base = g.display.baseURL()
	} else {
		route.base = environmentValue(b.deps.environment, "OPENAI_BASE_URL")
		if _, err := nativeCloudArguments(nil, []string{"OPENAI_BASE_URL=" + route.base}); err != nil {
			return route, err
		}
	}
	return route, nil
}

// Allow ordinary immediate resumes to rejoin before idle eviction. A
// systemError thread must first unload to accept a different endpoint.
const desktopUnloadSeconds = 1

func (route desktopRoute) apply(params cloudMessage) {
	params["modelProvider"] = cloudHarnessRaw(route.provider)
	config := cloudHarnessObject(params["config"])
	config["thread_unload_delay_secs"] = cloudHarnessRaw(desktopUnloadSeconds)
	config["openai_base_url"] = cloudHarnessRaw(route.base)
	// A native parent can also start an ACP child on the same display.
	if route.acp || route.children {
		config[receiptConfig] = cloudHarnessRaw(strings.TrimSuffix(route.base, "/native") + receiptPath)
	} else {
		delete(config, receiptConfig)
	}
	if route.acp {
		config["model_catalog_json"] = cloudHarnessRaw(route.catalogue)
		// ACP owns its context window. The native request is only a local
		// display/tool envelope, including when the old transcript is very long.
		config["model_auto_compact_token_limit"] = cloudHarnessRaw(1 << 30)
		config["features.enable_request_compression"] = cloudHarnessRaw(false)
	} else if cloudHarnessString(config, "model_catalog_json") == route.catalogue {
		for _, k := range []string{"model_catalog_json", "model_reasoning_effort", "model_auto_compact_token_limit", "features.enable_request_compression"} {
			delete(config, k)
		}
	}
	if route.children {
		config["model_catalog_json"] = cloudHarnessRaw(route.catalogue)
	}
	params["config"] = cloudHarnessRaw(config)
}

// A subscription on one client cannot authorise a switch on another.
func (h *cloudHarness) desktopBinding(source, id string) (provider, bound, selected string) {
	if h == nil || id == "" {
		return "", "", ""
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	t := h.threads[id]
	if t == nil || !t.owned || !t.subscriptions[source] || t.ephemeral {
		return "", "", ""
	}
	return cloudHarnessString(t.settings, "modelProvider"), t.boundModel, t.selectedModel
}

func (t *cloudHarnessThread) canSwitchDesktopRoute(source, provider string) bool {
	return t != nil && t.owned && t.subscriptions[source] && !t.ephemeral && !t.active &&
		t.pendingTurns == 0 && t.pendingSettings == 0 && !t.goalMutationPending && t.goalHold == nil &&
		cloudHarnessString(t.settings, "modelProvider") == provider
}

// Codex defers writing a new chat until its first message. Detaching before
// that loses the thread. An explicit read with turns materialises the empty
// rollout. Confirm it is addressable before allowing the ordinary switch.
func (h *cloudHarness) prepareFirstDesktopSwitch(source, id, provider string) error {
	if h == nil {
		return errDesktopSwitch
	}
	h.op.Lock()
	defer h.op.Unlock()
	h.mu.Lock()
	t := h.threads[id]
	if t == nil || !t.awaitingRollout {
		h.mu.Unlock()
		return nil
	}
	epoch := t.sourceEpoch
	eligible := func() bool {
		return h.threads[id] == t && t.sourceEpoch == epoch && t.awaitingRollout && t.canSwitchDesktopRoute(source, provider) && t.activeTurnID == "" && t.completedTurnID == ""
	}
	// A settings acknowledgement can precede its notification. Retry only
	// these two reads, and only while the very same chat is still idle.
	if !eligible() {
		h.mu.Unlock()
		return errDesktopSwitch
	}
	for range 3 {
		revision := t.activityRevision
		h.mu.Unlock()
		if err := h.verifyEmptyDesktopRollout(id, provider); err != nil {
			return err
		}
		h.mu.Lock()
		if !eligible() {
			break
		}
		if t.activityRevision == revision {
			t.awaitingRollout = false
			h.mu.Unlock()
			return nil
		}
	}
	h.mu.Unlock()
	return errDesktopSwitch
}

func (h *cloudHarness) verifyEmptyDesktopRollout(id, provider string) error {
	live, err := h.call("thread/read", map[string]any{"threadId": id, "includeTurns": true})
	info := cloudHarnessObject(live["thread"])
	if err != nil || cloudHarnessString(info, "id") != id || cloudHarnessString(info, "modelProvider") != provider ||
		cloudHarnessString(cloudHarnessObject(info["status"]), "type") != "idle" || string(info["turns"]) != "[]" {
		return errDesktopSwitch
	}
	page, err := h.call("thread/turns/list", map[string]any{"threadId": id, "limit": 1, "itemsView": "summary", "deferImages": true})
	if err != nil || string(page["data"]) != "[]" || len(page["nextCursor"]) > 0 && string(page["nextCursor"]) != "null" {
		return errDesktopSwitch
	}
	return nil
}

// A settings update selects the next model. Wait for its turn boundary
// before changing transport, so edits during generation never kill a stream.
func (h *cloudHarness) switchDesktopRoute(source, id, model, effort string, route desktopRoute) (geminiScope, error) {
	if h == nil {
		return geminiScope{}, errDesktopSwitch
	}
	h.op.Lock()
	defer h.op.Unlock()
	return h.reopenDesktop(source, id, model, effort, route.provider, &route, false)
}

// Callers hold h.op. A cold reopen also releases the failed MCP assembly.
func (h *cloudHarness) reopenDesktop(source, id, model, effort, provider string, route *desktopRoute, recoverTools bool) (geminiScope, error) {
	var empty geminiScope
	// Codex may acknowledge a settings update before sending the matching
	// notification. Retry an invalidated read, never a submitted turn.
	var snapshot cloudHarnessThread
	var closed chan struct{}
	var t *cloudHarnessThread
	for attempt := 0; ; attempt++ {
		h.mu.Lock()
		t = h.threads[id]
		if !t.canSwitchDesktopRoute(source, provider) || t.awaitingRollout || recoverTools && !t.canRecoverAppTools() {
			h.mu.Unlock()
			return empty, errors.New("wait for the current turn to finish before switching model")
		}
		revision := t.activityRevision
		ended := t.completedTurnID != "" && t.activeTurnID == ""
		h.mu.Unlock()
		live, err := h.call("thread/read", map[string]any{"threadId": id, "includeTurns": false})
		info := cloudHarnessObject(live["thread"])
		// A failed turn (including a quota rejection) can leave Codex in
		// systemError. Require an observed completion before moving it.
		status := cloudHarnessString(cloudHarnessObject(info["status"]), "type")
		ready := status == "idle" || status == "systemError" && ended && !recoverTools
		if err != nil || cloudThreadID(cloudHarnessRaw(live)) != id || cloudHarnessString(info, "modelProvider") != provider || !ready {
			return empty, errDesktopSwitch
		}
		h.mu.Lock()
		if h.threads[id] == t && revision == t.activityRevision {
			if recoverTools {
				if !t.canRecoverAppTools() || t.boundModel != model || t.route != route {
					h.mu.Unlock()
					return empty, errDesktopSwitch
				}
				t.appToolsTimedOut, t.appToolsRetried = false, true
			}
			if recoverTools || status == "systemError" && desktopUsesACP(t.boundModel) != route.acp {
				closed = make(chan struct{})
				t.switchClosed = closed
				defer func() {
					h.mu.Lock()
					t.switchClosed = nil
					h.mu.Unlock()
				}()
			}
			snapshot = *t
			snapshot.baseline = cloudHarnessClone(t.baseline)
			snapshot.settings = cloudHarnessClone(t.settings)
			if t.pluginsKnown {
				snapshot.baseline["disabledPluginIds"] = cloudHarnessRaw(t.plugins)
			}
			h.mu.Unlock()
			break
		}
		h.mu.Unlock()
		if attempt == 2 {
			return empty, errDesktopSwitch
		}
	}

	primary, restore, err := h.suspendSubscriptions(id)
	if err != nil {
		return empty, err
	}
	resume := func(dest *desktopRoute, target, level string) (geminiScope, error) {
		params := cloudHarnessResumeParams(snapshot, target, snapshot.cwd)
		if snapshot.runtimeConfig != nil {
			params["config"] = cloudHarnessRaw(snapshot.runtimeConfig)
		}
		if dest != nil {
			dest.apply(params)
		}
		replay := cloudHarnessReplaySettings(snapshot, target, snapshot.cwd)
		if level != "" {
			replay["effort"] = cloudHarnessRaw(level)
			if mode := cloudHarnessObject(replay["collaborationMode"]); len(mode) != 0 {
				settings := cloudHarnessObject(mode["settings"])
				settings["reasoning_effort"] = cloudHarnessRaw(level)
				mode["settings"] = cloudHarnessRaw(settings)
				replay["collaborationMode"] = cloudHarnessRaw(mode)
			}
		}
		result, err := h.callOn(primary, "thread/resume", params)
		if err != nil || cloudThreadID(cloudHarnessRaw(result)) != id || cloudHarnessString(result, "modelProvider") != provider || cloudHarnessString(result, "model") != target {
			return empty, errDesktopSwitch
		}
		if _, err = h.call("thread/settings/update", replay); err != nil {
			return empty, err
		}
		return geminiNativeScope(result).updated(replay), nil
	}
	// A live systemError thread acknowledges the model but ignores
	// endpoint overrides. Only resume after the app-server confirms
	// teardown. Never submit the new turn to an unverified endpoint.
	if closed != nil {
		timeout := h.b.deps.harnessTimeout
		if timeout <= 0 {
			timeout = 5 * time.Second
		}
		select {
		case <-closed:
		case <-h.b.ctx.Done():
			err = h.b.ctx.Err()
		case <-time.After(timeout):
			err = errDesktopSwitch
		}
	}
	var scope geminiScope
	if err == nil {
		scope, err = resume(route, model, effort)
	}
	resumed := err == nil
	if resumed {
		err = restore(primary)
	}
	if err != nil {
		// If some subscribers resumed before another failed, every one
		// must release the attempted endpoint before the old model returns.
		// Otherwise only the primary could have acquired it (including a lost ACK).
		var rollback error
		if resumed {
			_, _, rollback = h.suspendSubscriptions(id)
		} else {
			_, rollback = h.callOn(primary, "thread/unsubscribe", map[string]string{"threadId": id})
		}
		if rollback == nil {
			_, rollback = resume(snapshot.route, snapshot.boundModel, cloudHarnessString(snapshot.settings, "effort"))
		}
		if restore(primary) != nil || rollback != nil {
			h.mu.Lock()
			t.owned = false
			t.routeUnverified = true
			h.mu.Unlock()
			return empty, errors.New("could not restore the previous model. Reopen this chat")
		}
		return empty, errDesktopSwitch
	}
	h.mu.Lock()
	t.route = route
	t.activityRevision++
	t.model, t.boundModel, t.selectedModel = model, model, model
	t.refresh = true
	h.mu.Unlock()
	return scope, nil
}

func desktopUsesACP(model string) bool { return strings.HasPrefix(model, geminiPrefix) }
