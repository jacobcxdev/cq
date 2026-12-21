package codexdesktop

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/modelregistry"
	"github.com/jacobcxdev/cq/internal/proxy"
	"github.com/jacobcxdev/cq/internal/userdirs"
)

// Codex reuses the current WebSocket across model settings updates. CQ
// binds that socket to one provider, or one model for shared subscriptions.
func desktopNeedsRebind(old, next string, roots userdirs.Roots) bool {
	old = proxy.ParseModel(strings.TrimSpace(old))
	next = proxy.ParseModel(strings.TrimSpace(next))
	if old == "" || next == "" || strings.EqualFold(old, next) {
		return false
	}
	if desktopUsesACP(old) || desktopUsesACP(next) {
		return desktopUsesACP(old) != desktopUsesACP(next)
	}

	// A first-party picker row can hide an exact-model subscription route.
	// Read the full snapshot once, then load just the picker overlays.
	snap, _, _ := modelregistry.LoadCodexRegistrySnapshot(fsutil.OSFileSystem{}, roots)
	if len(snap.SharedBudgetModels[strings.ToLower(old)]) != 0 || len(snap.SharedBudgetModels[strings.ToLower(next)]) != 0 {
		return true
	}
	overlays, _ := pickerCatalogue(userdirs.Roots{Config: roots.Config})
	snap.Entries = append(snap.Entries, overlays...)
	catalogue := modelregistry.NewCatalog(snap)
	switch from := proxy.RouteModelWithCatalog(old, catalogue); from {
	case proxy.ProviderSharedBudget, proxy.ProviderClaude:
		// Claude is also the router's default for unrecognised IDs.
		return true
	default:
		return from != proxy.RouteModelWithCatalog(next, catalogue)
	}
}

// Codex omits deferred dynamic tools when a model cannot use tool_search.
// Keep the Desktop namespace directly callable on these routes. Codex
// still chooses the registered functions and enforces its approval policy.
func (h *cloudHarness) directDesktopTools(params cloudMessage) bool {
	if h == nil || h.b == nil || environmentValue(h.b.deps.environment, "OPENAI_BASE_URL") == "" {
		return false
	}
	switch cloudHarnessString(params, "modelProvider") {
	case "", "openai", geminiProvider:
	default:
		return false
	}
	model := cloudHarnessRequestedModel(params)
	if model == "" {
		// Cold resumes and forks may supply only the saved chat ID.
		// Use its verified model for tool visibility without overriding
		// Codex's own model selection or relying on the picker cache.
		model = h.nativeOpeningModel("thread/resume", cloudHarnessString(params, "threadId"), params)
	}
	if model == "" || desktopUsesACP(model) || proxy.RouteModel(model) == proxy.ProviderCodex {
		return false
	}
	var config cloudMessage
	if raw := params["config"]; len(raw) > 0 && json.Unmarshal(raw, &config) != nil {
		return false
	}
	if config == nil {
		config = make(cloudMessage)
	}
	const full = "features.code_mode.direct_only_tool_namespaces"
	const field = "direct_only_tool_namespaces"
	// Keep any caller-supplied list and the existing code mode switch.
	target, key := config, full
	parent, modeKey := config, "features.code_mode"
	if config[full] == nil && (config["features"] != nil || config["features.code_mode"] != nil) {
		if config[modeKey] == nil {
			parent = nil
			if json.Unmarshal(config["features"], &parent) != nil || parent == nil {
				return false
			}
			modeKey = "code_mode"
		}
		target, key = make(cloudMessage), field
		if value := parent[modeKey]; len(value) != 0 {
			if string(value) == "false" || string(value) == "true" {
				target["enabled"] = value
			} else if json.Unmarshal(value, &target) != nil || target == nil {
				return false
			}
		}
	}
	value := target[key]
	if value == nil {
		current, err := h.config(cloudHarnessString(params, "cwd"))
		if err != nil {
			return false
		}
		value = cloudHarnessConfigValue(cloudHarnessObject(current["config"]), []string{"features", "code_mode", field})
	}
	var names []string
	if (value != nil && json.Unmarshal(value, &names) != nil) || slices.Contains(names, "codex_app") {
		return false
	}
	target[key] = cloudHarnessRaw(append(names, "codex_app"))
	if key == field {
		parent[modeKey] = cloudHarnessRaw(target)
		if modeKey == "code_mode" {
			config["features"] = cloudHarnessRaw(parent)
		}
	}
	params["config"] = cloudHarnessRaw(config)
	return true
}
