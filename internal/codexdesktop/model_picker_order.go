package codexdesktop

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/modelregistry"
	"github.com/jacobcxdev/cq/internal/userdirs"
)

// Picker metadata is advisory. A missing cache or unreadable preference
// must never prevent the other source or the native picker from working.
func pickerCatalogue(roots userdirs.Roots) ([]modelregistry.Entry, []string) {
	fs := fsutil.OSFileSystem{}
	native, _, _ := modelregistry.LoadCodexRegistryCache(fs, roots)
	if roots.Config == "" {
		return native, nil
	}
	overlays, err := modelregistry.LoadOverlays(fs, modelregistry.OverlayPath(roots))
	if err != nil {
		return native, nil
	}
	overlays.Models = slices.DeleteFunc(overlays.Models, func(e modelregistry.Entry) bool { return e.Validate() != nil })
	var preferred []string
	if len(overlays.ModelPickerProviderOrder) != 0 && json.Unmarshal(overlays.ModelPickerProviderOrder, &preferred) != nil {
		preferred = nil
	}
	return modelregistry.Merge(native, overlays.Models).Active, preferred
}

// Only reorder rows Codex has already returned. Keep each provider's native
// ordering, IDs, defaults, and any fields added by newer Desktop versions.
func orderPicker(data []json.RawMessage, roots userdirs.Roots) {
	entries, preferred := pickerCatalogue(roots)
	providers := make(map[string]string, len(entries))
	for _, entry := range entries {
		id := strings.ToLower(entry.ID)
		if providers[id] == "" {
			providers[id] = string(entry.Provider)
		}
	}
	for i, name := range preferred {
		preferred[i] = strings.ToLower(strings.TrimSpace(name))
		if preferred[i] == "opencode" {
			preferred[i] = "opencode-go"
		}
	}
	order := append(preferred, "codex", "gemini", "zai", "grok", "opencode-go")
	groups := make(map[string][]json.RawMessage)
	for _, raw := range data {
		var row struct{ Model, ID string }
		if json.Unmarshal(raw, &row) != nil {
			return
		}
		if row.Model == "" {
			row.Model = row.ID
		}
		provider := providers[strings.ToLower(row.Model)]
		if strings.HasPrefix(row.Model, geminiPrefix) {
			provider = "gemini"
		} else if provider == "" {
			// The native catalogue can be newer than the local registry.
			provider = "codex"
		}
		if groups[provider] == nil {
			order = append(order, provider)
		}
		groups[provider] = append(groups[provider], raw)
	}
	offset := 0
	for _, provider := range order {
		offset += copy(data[offset:], groups[provider])
		delete(groups, provider)
	}
}
