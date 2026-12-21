package codexdesktop

import (
	"context"
	"net/http"
	"time"
)

// A native queue entry can be edited, removed, or restored before Codex
// starts it. Bind only the final user item confirmed by the app server.
// Never copy pending input into a parallel queue, or resubmit it ourselves.
func (g *geminiDesktop) observeQueued(params cloudMessage) {
	id, turn := cloudHarnessString(params, "threadId"), cloudHarnessString(params, "turnId")
	t, ok := g.threads[id]
	if !ok || t.parent != "" || t.ticket != "" || !desktopUsesACP(t.model) || turn == "" || t.turn != turn {
		return
	}
	item := cloudHarnessObject(params["item"])
	if cloudHarnessString(item, "type") != "userMessage" || cloudHarnessString(item, "clientId") == "" {
		return
	}
	d := g.display
	d.mu.Lock()
	b := d.children.bridge
	d.mu.Unlock()
	if b == nil || !g.enabled() {
		return
	}
	for _, entry := range g.modelEntries() {
		if entry.Slug != t.model {
			continue
		}
		variant := entry.variants[t.effort]
		if variant == "" {
			return
		}
		ticket, err := d.register(id, func(ctx context.Context, emit func(string) error, n geminiNative) error {
			task, err := geminiInput(item["content"])
			if err != nil {
				return err
			}
			if t.needsHistory {
				task.history, err = geminiHistory(ctx, b.harness, id, t.lastTurn)
				if err != nil {
					return err
				}
			}
			return g.runTask(ctx, b, id, variant, t.scope, task, emit, n)
		})
		if err != nil {
			return
		}
		t.ticket = ticket
		g.threads[id] = t
		d.mu.Lock()
		if task := d.tasks[ticket]; task != nil {
			task.queuedTurn, task.queuedModel = turn, entry.Slug
			close(d.children.changed)
			d.children.changed = make(chan struct{})
		}
		d.mu.Unlock()
		return
	}
}

// Like compact, a queued turn has no per-turn metadata patch. HTTP can
// arrive before the stdio event. Require the exact observed identities.
func (d *geminiDisplay) queuedTicket(r *http.Request, id, turn, model string) string {
	if id == "" || turn == "" || !desktopUsesACP(model) || r.Header.Get("Thread-Id") != id || len(r.Header.Values("X-Codex-Parent-Thread-Id")) != 0 {
		return ""
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	for {
		d.mu.Lock()
		for key, task := range d.tasks {
			if task.thread == id && task.queuedTurn == turn && task.queuedModel == model {
				d.mu.Unlock()
				return key
			}
		}
		changed := d.children.changed
		d.mu.Unlock()
		if changed == nil {
			return ""
		}
		select {
		case <-ctx.Done():
			return ""
		case <-changed:
		}
	}
}
