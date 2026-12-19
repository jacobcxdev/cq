package dots

import (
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
