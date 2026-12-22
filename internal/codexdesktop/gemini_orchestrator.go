package codexdesktop

import (
	"slices"
	"strings"

	"github.com/jacobcxdev/cq/internal/antigravity"
)

// Only project pairs discovered for this account. The ordinary ACP models
// supply the effort order, but are not themselves proof of role eligibility.
func geminiOrchestratorEntries(models []antigravity.Model, pairs []antigravity.OrchestratorVariant) []*geminiEntry {
	entries := geminiEntries(models)
	if len(pairs) == 0 {
		return entries
	}
	byPlanner := make(map[string]antigravity.OrchestratorVariant)
	for _, pair := range pairs {
		if pair.Planner != pair.Executor && slices.ContainsFunc(models, func(m antigravity.Model) bool { return m.ID == pair.Executor && m.ID != "" }) {
			byPlanner[pair.Planner] = pair
		}
	}
	const base = geminiPrefix + "gemini-pro-orchestrator"
	pos := 0
	for i, e := range entries {
		if e.Slug == base || strings.HasPrefix(e.Slug, base+"-") {
			pos = i + 1
		}
	}
	// Retain the two existing ACP IDs, including Carbon's unsuffixed ID,
	// so saved selections and old provider-default sessions still resolve.
	for _, f := range []struct{ family, slug, label string }{
		{"gemini-4-neon", base + "-neon", "Neon"},
		{"gemini-4-carbon", base, "Carbon"},
		{"claude-opus-5-5", base + "-opus", "Opus"},
	} {
		var planner, entry *geminiEntry
		for _, e := range entries {
			switch e.Slug {
			case geminiPrefix + f.family:
				planner = e
			case f.slug:
				entry = e
			}
		}
		if planner == nil {
			continue
		}
		if entry == nil {
			entry = &geminiEntry{Slug: f.slug, Name: "Orchestrator (" + f.label + ")", variants: map[string]string{}}
		}
		for _, level := range planner.Efforts {
			pair, ok := byPlanner[planner.variants[level]]
			if !ok || level == "default" || entry.variants[level] != "" {
				continue
			}
			if entry.roles == nil {
				entry.roles = make(map[string]antigravity.OrchestratorVariant)
				// Keep the default addressable for existing sessions, out of the effort picker.
				entry.Efforts = slices.DeleteFunc(entry.Efforts, func(s string) bool { return s == "default" })
			}
			id := strings.TrimPrefix(entry.Slug, geminiPrefix) + "-" + level
			entry.variants[level] = id
			entry.roles[id] = pair
			entry.Efforts = append(entry.Efforts, level)
		}
		if len(entry.roles) == 0 {
			continue
		}
		entry.Default = entry.Efforts[len(entry.Efforts)-1]
		if slices.Contains(entry.Efforts, "high") {
			entry.Default = "high"
		}
		if !slices.Contains(entries, entry) {
			entries = slices.Insert(entries, pos, entry)
			pos++
		}
	}
	return entries
}
