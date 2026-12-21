package codexdesktop

import (
	"context"
	_ "embed"
	"encoding/json"
	"path/filepath"
	"strings"
	"time"

	"github.com/jacobcxdev/cq/internal/modelregistry"
	"github.com/jacobcxdev/cq/internal/userdirs"
)

//go:embed native_model_picker.js
var nativeModelPickerJS string

// Ignore the attach/detach notifications caused by our own evaluations.
// Renderer reloads can keep the same target ID and URL.
func pickerWindowChanged(attached map[string]bool, event map[string]any) bool {
	params, _ := event["params"].(map[string]any)
	switch event["method"] {
	case "Target.targetDestroyed":
		id, _ := params["targetId"].(string)
		delete(attached, id)
	case "Target.targetCreated", "Target.targetInfoChanged":
		info, _ := params["targetInfo"].(map[string]any)
		id, _ := info["targetId"].(string)
		if id == "" || info["type"] != "page" || !nativeRendererURL(info["url"]) {
			delete(attached, id)
			return false
		}
		current, _ := info["attached"].(bool)
		previous, known := attached[id]
		attached[id] = current
		return !known || current == previous
	}
	return false
}

// Install as soon as each native window appears, before the relay or
// catalogue is ready. Recheck the exact app URLs on the owned pipe.
func (p *nativePipe) watchNativeWindows(ctx context.Context, roots userdirs.Roots, s *Settings) {
	defer func() { _ = recover() }()
	setup, cancel := context.WithTimeout(ctx, 2*time.Second)
	// A slow launch can deliver the acknowledgement after our deadline.
	// Release the command queue promptly but still handle late notifications.
	_, _ = p.call(setup, "Target.setDiscoverTargets", map[string]any{
		"discover": true, "filter": []map[string]string{{"type": "page"}},
	}, "")
	cancel()
	var retry <-chan time.Time
	var until time.Time
	var picker, sidebar string
	if nativeDotHubSupported(s) {
		sidebar = nativeRoomCacheScript(s, true)
	}
	var ready map[string]bool
	for {
		select {
		case <-ctx.Done():
			return
		case <-p.done:
			return
		case <-p.windowChanged:
			picker = desktopWindowScript(s, modelPickerScript(pickerWindowEntries(roots)))
			ready = make(map[string]bool)
			until = time.Now().Add(30 * time.Second)
		case <-retry:
		}
		retry = nil
		refresh, cancel := context.WithTimeout(ctx, 2*time.Second)
		pending := p.refreshWindows(refresh, picker, sidebar, ready)
		cancel()
		// Most windows mount in the first few seconds. Keep the interval
		// short during startup, then hand persistent failures to the relay.
		if pending && time.Now().Before(until) {
			delay := 250 * time.Millisecond
			if time.Until(until) < 20*time.Second {
				delay = time.Second
			}
			retry = time.After(delay)
		}
	}
}

// Install observers before touching the sidebar, even for a single window.
// A ready entry means the picker installed. Its value tracks the later
// React sidebar mount, so neither step repeats after it has succeeded.
func (p *nativePipe) refreshWindows(ctx context.Context, picker, sidebar string, ready map[string]bool) bool {
	targets, err := p.rendererTargets(ctx)
	if err != nil {
		return true
	}
	pending := false
	for _, id := range targets {
		if _, installed := ready[id]; installed {
			continue
		}
		if _, err := p.evaluateTarget(ctx, id, picker); err != nil {
			pending = true
			continue
		}
		ready[id] = sidebar == ""
	}
	// The normal startup sequence installs the primary sidebar once the
	// catalogue is ready. A new window has no such startup sequence.
	if len(targets) == 1 {
		return pending
	}
	for _, id := range targets {
		if mounted, installed := ready[id]; !installed || mounted {
			continue
		}
		value, err := p.evaluateTarget(ctx, id, sidebar)
		row, _ := value.(map[string]any)
		if err == nil && row["hubEnabled"] == true {
			ready[id] = true
		} else {
			pending = true
		}
	}
	return pending
}

// Keep the existing worker refresh for metadata updates and recovery.
func installModelPickerHeadings(ctx context.Context, evaluator NativeEvaluator) {
	roots, err := userdirs.Default()
	if err != nil {
		return
	}
	entries := pickerWindowEntries(roots)
	if len(entries) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_, _ = evaluator.EvaluateAll(ctx, modelPickerScript(entries))
}

// Antigravity's public labels include Claude and Orchestrator. Use its
// existing Desktop projection when React doesn't expose a stable row key.
func pickerWindowEntries(roots userdirs.Roots) []modelregistry.Entry {
	entries, _ := pickerCatalogue(roots)
	if roots.State == "" {
		return entries
	}
	var models []struct {
		Slug string
		Name string `json:"display_name"`
	}
	raw := geminiCachedModels(filepath.Join(roots.State, "gemini-acp", "models.json"))
	if len(raw) > 0 && json.Unmarshal(raw, &models) == nil {
		for _, model := range models {
			if desktopUsesACP(model.Slug) {
				entries = append(entries, modelregistry.Entry{ID: model.Slug, DisplayName: model.Name})
			}
		}
	}
	return entries
}

// Send only public IDs, labels and provider names to the renderer.
func modelPickerScript(entries []modelregistry.Entry) string {
	providers := map[modelregistry.Provider]string{
		modelregistry.ProviderCodex:      "OpenAI",
		modelregistry.ProviderZAI:        "Z.ai",
		modelregistry.ProviderGrok:       "xAI",
		modelregistry.ProviderOpenCodeGo: "OpenCode Go",
	}
	var labels [][2]string
	for _, entry := range entries {
		name := providers[entry.Provider]
		if desktopUsesACP(entry.ID) {
			name = "Google"
		}
		if name == "" || entry.ID == "" {
			continue
		}
		labels = append(labels, [2]string{entry.ID, name})
		if entry.DisplayName != "" && entry.DisplayName != entry.ID {
			labels = append(labels, [2]string{entry.DisplayName, name})
		}
	}
	return strings.Replace(nativeModelPickerJS, "MODEL_LABELS", nativeJSON(labels), 1)
}
