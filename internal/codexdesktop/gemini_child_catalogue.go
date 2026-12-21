package codexdesktop

import (
	"cmp"
	"encoding/json"
	"slices"
	"strings"

	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/httputil"
)

// This optional client-owned cache can be absent or unusable offline.
// Inspect only the model catalogue, never credentials or chat transcripts.
func geminiCachedModels(path string) json.RawMessage {
	fsys, err := fsutil.NewPrivateDestinationFileSystem(path)
	if err != nil {
		return nil
	}
	file, err := fsys.OpenNoFollow(path)
	if err != nil {
		return nil
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || fsutil.ValidateExternalCacheFile(fsys, info) != nil {
		return nil
	}
	data, err := httputil.ReadBodyLimit(file, 4<<20)
	var catalogue struct{ Models json.RawMessage }
	if err != nil || json.Unmarshal(data, &catalogue) != nil {
		return nil
	}
	return catalogue.Models
}

// Codex validates a child against the parent's per-provider catalogue.
// Explicit spawn accepts hidden records even when list_agent_models omits
// them. Publish only listed native models and leave their metadata intact.
func appendGeminiChildModels(catalog, models []json.RawMessage) ([]json.RawMessage, map[string]bool) {
	children := make(map[string]bool, len(models))
	for _, raw := range models {
		var m struct {
			Slug, Visibility string
			Supported        bool   `json:"supported_in_api"`
			DisplayName      string `json:"display_name"`
			Shell            string `json:"shell_type"`
		}
		if json.Unmarshal(raw, &m) != nil || !m.Supported || m.Slug == "" || strings.TrimSpace(m.Slug) != m.Slug ||
			desktopUsesACP(m.Slug) || m.DisplayName == "" || m.Shell == "" || m.Visibility != "list" || children[m.Slug] {
			continue
		}
		children[m.Slug] = true
		catalog = append(catalog, raw)
	}
	return catalog, children
}

// Use the same snapshot as the app server. Never trigger discovery or take
// the thread/display locks from a child event.
func (g *geminiDesktop) nativeChildModel(model string) bool {
	g.catalogue.Lock()
	defer g.catalogue.Unlock()
	return g.nativeChildren[model]
}

// Codex 0.179 renders only the first 16 overrides by priority, without
// pagination. Exact selection works beyond that point. Describe those
// choices on one CQ-owned row in the private child catalogue. Keep the
// picker, native descriptions and executable model IDs unchanged.
func describeChildOverflow(catalog []json.RawMessage) {
	const visible = 16
	if len(catalog) <= visible {
		return
	}
	type option struct {
		Slug     string
		Priority int
		Levels   []struct{ Effort string } `json:"supported_reasoning_levels"`
	}
	rows := make([]option, len(catalog))
	for i, raw := range catalog {
		if json.Unmarshal(raw, &rows[i]) != nil {
			return
		}
	}
	if !desktopUsesACP(rows[0].Slug) {
		return
	}
	rows[0].Priority = 0
	slices.SortStableFunc(rows, func(a, b option) int { return cmp.Compare(a.Priority, b.Priority) })
	first := cloudHarnessObject(catalog[0])
	var alternatives []string
	for _, m := range rows[visible:] {
		if strings.ContainsAny(m.Slug, "`\r\n") {
			continue
		}
		label := "`" + m.Slug + "`"
		var levels []string
		for _, level := range m.Levels {
			if level.Effort != "" {
				levels = append(levels, level.Effort)
			}
		}
		if len(levels) > 0 {
			label += " (" + strings.Join(levels, ", ") + ")"
		}
		alternatives = append(alternatives, label)
	}
	first["priority"] = cloudHarnessRaw(0)
	first["description"] = cloudHarnessRaw(cloudHarnessString(first, "description") + ". Other selectable child models beyond the list limit: " + strings.Join(alternatives, "; ") + ". For " + cloudHarnessString(first, "slug") + ":")
	catalog[0] = cloudHarnessRaw(first)
}
