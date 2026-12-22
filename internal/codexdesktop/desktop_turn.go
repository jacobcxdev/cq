package codexdesktop

import (
	"context"
	_ "embed"
)

//go:embed desktop_turn.js
var desktopTurnJS string

// Called under h.mu for gateway-only turns. Order background reads per chat
// so a short turn cannot finish refreshing before its start has loaded.
func (h *cloudHarness) refreshDesktopTurn(thread *cloudHarnessThread, id, turn string, started bool) {
	b := h.b
	if b == nil || b.cfg == nil || b.cfg.IntegrationMode != "native" || !boardThreadPattern.MatchString(id) || turn == "" {
		return
	}
	script := desktopManagerScript(b.cfg, desktopTurnJS, nativeJSON(map[string]any{"id": id, "turn": turn, "started": started}))
	if script == "" {
		return
	}
	prev, done := thread.desktopRefresh, make(chan struct{})
	thread.desktopRefresh = done
	go b.guard("local", func() {
		defer close(done)
		if prev != nil {
			select {
			case <-prev:
			case <-b.ctx.Done():
				return
			}
		}
		ctx, cancel := context.WithTimeout(b.ctx, nativeTimeout)
		defer cancel()
		if _, err := nativeOne(ctx, NewNativeEvaluator(b.cfg), script); err != nil {
			b.event(map[string]any{"desktop_turn_refresh_failed": true})
		}
	})
}
