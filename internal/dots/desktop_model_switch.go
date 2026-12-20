package dots

import (
	"errors"
	"path/filepath"
	"strings"

	"github.com/jacobcxdev/cq/internal/antigravity"
	"github.com/jacobcxdev/cq/internal/userdirs"
)

var errDesktopSwitch = errors.New("could not verify this chat’s model selection. Reopen the chat and try again")

// Every local picker choice passes here after Dot ownership checks. The
// existing proxy decides the upstream for Responses models. Only the ACP
// transport needs an extra task ticket and a separate continuity cursor.
func (b *cloudBridge) prepareDesktopModel(g *geminiDesktop, msg cloudMessage, raw []byte) ([]byte, bool, error) {
	method := msg.method()
	switch method {
	case "config/value/write", "config/batchWrite":
		return geminiConfigWrite(msg, raw), false, nil
	case "model/list", "thread/list", "thread/start", "thread/resume", "thread/settings/update", "thread/fork", "turn/start", "turn/steer", "thread/queue/add", "thread/queue/start", "thread/compact/start":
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
		if selected || provider == geminiProvider {
			return nil, true, antigravity.ErrUnavailable
		}
		return raw, false, nil
	}
	id := cloudThreadID(msg["params"])
	key := cloudHarnessID(msg["id"])
	rpc := geminiRPC{method: method, thread: id, model: model, effort: geminiEffort(params)}
	if method == "model/list" || method == "thread/list" {
		return g.preparePicker(b, msg, params, raw)
	}
	thread, known, err := g.desktopThread(method, id)
	if err != nil {
		return nil, true, err
	}
	// Steering belongs to the in-flight turn, even if the next model has
	// already been selected in the picker.
	if method == "turn/steer" {
		if thread.ticket != "" {
			return g.prepareSteer(b, id, thread, msg, params)
		}
		if !selected {
			return raw, false, nil
		}
		return nil, true, errDesktopSwitch
	}
	origin, bound, chosen := b.harness.desktopBinding(id)
	if rpc.model == "" {
		if known {
			rpc.model = thread.model
		} else {
			rpc.model = chosen
		}
	}
	acp := desktopUsesACP(rpc.model)
	if method == "thread/fork" {
		if !acp && !desktopUsesACP(bound) && provider != geminiProvider {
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
		if !known || bound != rpc.model || origin != thread.provider || thread.model != rpc.model {
			return nil, true, errDesktopSwitch
		}
	}
	tracked := known || acp || provider == geminiProvider
	if !tracked {
		// Ordinary native requests keep their exact bytes. Only a change
		// on a CQ-routed thread can require a fresh Responses socket.
		if method != "turn/start" || origin != "openai" || bound == "" || rpc.model == bound || environmentValue(b.deps.environment, "OPENAI_BASE_URL") == "" {
			return raw, false, nil
		}
	}
	if key == "" || key == "null" || rpc.model == "" {
		return nil, true, errDesktopSwitch
	}
	rpc.provider = thread.provider
	if rpc.provider == "" {
		rpc.provider = origin
		if method == "thread/start" && acp || known && origin == "" {
			rpc.provider = geminiProvider
		}
	}
	if rpc.provider != geminiProvider && rpc.provider != "openai" {
		return nil, true, errDesktopSwitch
	}
	if !known && (method == "thread/resume" || !acp && provider == geminiProvider) {
		return nil, true, errDesktopSwitch
	}
	if thread.parent != "" && model != "" && model != thread.model {
		return nil, true, errDesktopSwitch
	}
	if rpc.effort == "" && rpc.model == thread.model {
		rpc.effort = thread.effort
	}
	rpc.lastTurn = thread.lastTurn
	if rpc.model == thread.model {
		rpc.usage = thread.usage
	}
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
		route, err := g.route(b, rpc.provider, acp)
		if err != nil {
			return nil, true, err
		}
		route.apply(params)
		params["model"] = cloudHarnessRaw(rpc.model)
		if method == "thread/start" {
			params["allowProviderModelFallback"] = cloudHarnessRaw(false)
		}
		if rpc.effort != "" {
			config := cloudHarnessObject(params["config"])
			config["model_reasoning_effort"] = cloudHarnessRaw(rpc.effort)
			params["config"] = cloudHarnessRaw(config)
		}
	case "thread/compact/start":
		return g.prepareCompact(b, key, raw, thread, rpc, variant)
	case "thread/settings/update":
		// Native settings apply to the next turn. Never detach an active one.
	case "turn/start":
		if thread.ticket != "" {
			return nil, true, errors.New("wait for the current Gemini turn to finish")
		}
		rebind := desktopNeedsRebind(bound, rpc.model, userdirs.Roots{Config: g.config, Cache: g.cache})
		if rebind && (acp || desktopUsesACP(bound)) {
			if err := b.harness.prepareFirstDesktopSwitch(id, rpc.provider); err != nil {
				return nil, true, err
			}
		}
		var task geminiTask
		if acp {
			task, err = geminiTurnInput(params)
			if err != nil {
				return nil, true, err
			}
			if rpc.needsHistory {
				if origin != rpc.provider {
					return nil, true, errDesktopSwitch
				}
				prefix, err := geminiHistory(b.ctx, b.harness, id, rpc.lastTurn)
				if err != nil {
					return nil, true, err
				}
				task.Prompt = prefix + task.Prompt
			}
		}
		if rebind {
			route, err := g.route(b, rpc.provider, acp)
			if err != nil {
				return nil, true, err
			}
			scope, err := b.harness.switchDesktopRoute(id, rpc.model, rpc.effort, route)
			if err != nil {
				return nil, true, err
			}
			thread.scope = scope
			rpc.scope = scope.updated(params)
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
		return g.prepareAgentTurn(msg, params, thread, rpc, variant, task, b)
	default:
		if !acp && !desktopUsesACP(bound) {
			return raw, false, nil
		}
		return nil, true, errors.New("Gemini requires a separate turn. Wait for the current turn to finish")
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

// The native provider is fixed for the lifetime of a Codex thread. The
// selected model can move freely between CQ's Responses router and local ACP.
// Only the latter needs a ticket. Never choose a substitute on failure.
type desktopRoute struct {
	provider, base, catalogue string
	acp                       bool
}

func (g *geminiDesktop) route(b *cloudBridge, provider string, acp bool) (desktopRoute, error) {
	route := desktopRoute{provider: provider, acp: acp, catalogue: filepath.Join(g.root, "models.json")}
	if provider != "openai" && provider != geminiProvider {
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

func (route desktopRoute) apply(params cloudMessage) {
	params["modelProvider"] = cloudHarnessRaw(route.provider)
	config := cloudHarnessObject(params["config"])
	if route.provider == "openai" {
		config["openai_base_url"] = cloudHarnessRaw(route.base)
	} else {
		servers := cloudHarnessObject(config["model_providers"])
		servers[geminiProvider] = cloudHarnessRaw(map[string]any{
			"name": "CQ Antigravity", "base_url": route.base, "wire_api": "responses", "requires_openai_auth": false,
			"request_max_retries": 0, "stream_max_retries": 0, "stream_idle_timeout_ms": 60000,
		})
		config["model_providers"] = cloudHarnessRaw(servers)
	}
	if route.acp {
		config["model_catalog_json"] = cloudHarnessRaw(route.catalogue)
		config["features.memories"] = cloudHarnessRaw(false)
		// ACP owns its context window. The native request is only a local
		// display/tool envelope, including when the old transcript is very long.
		config["model_auto_compact_token_limit"] = cloudHarnessRaw(1 << 30)
		config["features.enable_request_compression"] = cloudHarnessRaw(false)
	} else if cloudHarnessString(config, "model_catalog_json") == route.catalogue {
		for _, k := range []string{"model_catalog_json", "model_reasoning_effort", "features.memories", "model_auto_compact_token_limit", "features.enable_request_compression"} {
			delete(config, k)
		}
	}
	params["config"] = cloudHarnessRaw(config)
}

// Only admit a switch for an existing local Desktop subscription, never a
// guessed thread ID, a remote-only thread, or a provider we don't own.
func (h *cloudHarness) desktopBinding(id string) (provider, bound, selected string) {
	if h == nil || id == "" {
		return "", "", ""
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	t := h.threads[id]
	if t == nil || !t.owned || !t.subscriptions["stdio"] || t.ephemeral {
		return "", "", ""
	}
	return cloudHarnessString(t.settings, "modelProvider"), t.boundModel, t.selectedModel
}

func (t *cloudHarnessThread) canSwitchDesktopRoute(provider string) bool {
	return t != nil && t.owned && t.subscriptions["stdio"] && !t.ephemeral && !t.active &&
		t.pendingTurns == 0 && t.pendingSettings == 0 && !t.goalMutationPending && t.goalHold == nil &&
		cloudHarnessString(t.settings, "modelProvider") == provider
}

// Codex defers writing a new chat until its first message. Detaching before
// that loses the thread. An explicit read with turns materialises the empty
// rollout. Confirm it is addressable before allowing the ordinary switch.
func (h *cloudHarness) prepareFirstDesktopSwitch(id, provider string) error {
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
	if !t.canSwitchDesktopRoute(provider) || t.activeTurnID != "" || t.completedTurnID != "" {
		h.mu.Unlock()
		return errDesktopSwitch
	}
	revision, epoch := t.activityRevision, t.sourceEpoch
	h.mu.Unlock()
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
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.threads[id] != t || t.activityRevision != revision || t.sourceEpoch != epoch || !t.canSwitchDesktopRoute(provider) {
		return errDesktopSwitch
	}
	t.awaitingRollout = false
	return nil
}

// A settings update selects the next model. Wait for its turn boundary
// before changing transport, so edits during generation never kill a stream.
func (h *cloudHarness) switchDesktopRoute(id, model, effort string, route desktopRoute) (geminiScope, error) {
	var empty geminiScope
	if h == nil {
		return empty, errDesktopSwitch
	}
	h.op.Lock()
	defer h.op.Unlock()
	// Codex may acknowledge a settings update before sending the matching
	// notification. Retry an invalidated read, never a submitted turn.
	var snapshot cloudHarnessThread
	var t *cloudHarnessThread
	for attempt := 0; ; attempt++ {
		h.mu.Lock()
		t = h.threads[id]
		if !t.canSwitchDesktopRoute(route.provider) || t.awaitingRollout {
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
		ready := status == "idle" || status == "systemError" && ended
		if err != nil || cloudThreadID(cloudHarnessRaw(live)) != id || cloudHarnessString(info, "modelProvider") != route.provider || !ready {
			return empty, errDesktopSwitch
		}
		h.mu.Lock()
		if h.threads[id] == t && revision == t.activityRevision {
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
		result, err := h.call("thread/resume", params)
		if err != nil || cloudThreadID(cloudHarnessRaw(result)) != id || cloudHarnessString(result, "modelProvider") != route.provider || cloudHarnessString(result, "model") != target {
			return empty, errDesktopSwitch
		}
		if _, err = h.call("thread/settings/update", replay); err != nil {
			return empty, err
		}
		return geminiNativeScope(result).updated(replay), nil
	}
	primary, restore, err := h.suspendSubscriptions(id)
	if err != nil {
		return empty, err
	}
	if primary != "stdio" {
		_ = restore("")
		return empty, errDesktopSwitch
	}
	scope, err := resume(&route, model, effort)
	resumed := err == nil
	if resumed {
		err = restore(primary)
	}
	if err != nil {
		// If some subscribers resumed before another failed, every one
		// must release the attempted endpoint before the old model returns.
		// Otherwise only stdio could have acquired it (including a lost ACK).
		var rollback error
		if resumed {
			_, _, rollback = h.suspendSubscriptions(id)
		} else {
			_, rollback = h.call("thread/unsubscribe", map[string]string{"threadId": id})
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
	t.route = &route
	t.activityRevision++
	t.model, t.boundModel, t.selectedModel = model, model, model
	t.refresh = true
	h.mu.Unlock()
	return scope, nil
}

func desktopUsesACP(model string) bool { return strings.HasPrefix(model, geminiPrefix) }
