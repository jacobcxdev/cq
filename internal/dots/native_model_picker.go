package dots

import (
	"context"
	_ "embed"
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
func (p *nativePipe) watchModelPickerWindows(ctx context.Context, roots userdirs.Roots) {
	defer func() { _ = recover() }()
	setup, cancel := context.WithTimeout(ctx, 2*time.Second)
	// A slow launch can deliver the acknowledgement after our deadline.
	// Release the command queue promptly but still handle late notifications.
	_, _ = p.call(setup, "Target.setDiscoverTargets", map[string]any{
		"discover": true, "filter": []map[string]string{{"type": "page"}},
	}, "")
	cancel()
	for {
		select {
		case <-ctx.Done():
			return
		case <-p.done:
			return
		case <-p.windowChanged:
			entries, _ := pickerCatalogue(roots)
			install, cancel := context.WithTimeout(ctx, 2*time.Second)
			_, _ = p.evaluate(install, modelPickerScript(entries), true)
			cancel()
		}
	}
}

// Keep the existing worker refresh for metadata updates and recovery.
func installModelPickerHeadings(ctx context.Context, evaluator NativeEvaluator) {
	roots, err := userdirs.Default()
	if err != nil {
		return
	}
	entries, _ := pickerCatalogue(roots)
	if len(entries) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_, _ = evaluator.EvaluateAll(ctx, modelPickerScript(entries))
}

// The renderer exposes model labels, not IDs. Only pass public labels and
// provider names to the renderer. Never pass raw model metadata.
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
