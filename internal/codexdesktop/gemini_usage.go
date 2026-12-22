package codexdesktop

import (
	"sync"

	"github.com/jacobcxdev/cq/internal/antigravity"
)

type geminiTokenCounts struct {
	Input     int64 `json:"inputTokens"`
	Output    int64 `json:"outputTokens"`
	Cached    int64 `json:"cachedInputTokens"`
	Written   int64 `json:"cacheWriteInputTokens"`
	Reasoning int64 `json:"reasoningOutputTokens"`
	Tokens    int64 `json:"totalTokens"`
}

type geminiUsage struct {
	Window int64             `json:"modelContextWindow"`
	Last   geminiTokenCounts `json:"last"`
	Total  geminiTokenCounts `json:"total"`
}

func (u geminiUsage) notification(id, turn string) any {
	return map[string]any{"method": "thread/tokenUsage/updated", "params": map[string]any{"threadId": id, "turnId": turn, "tokenUsage": u}}
}

func (thread geminiThread) matchesGeminiSelection(model, effort string) bool {
	return thread.model == model && (thread.effort == "" || thread.effort == effort)
}

func (thread geminiThread) selectionUsage(model, effort string) *geminiUsage {
	if thread.model != model || thread.usage == nil {
		return nil
	}
	if !thread.matchesGeminiSelection(model, effort) {
		return &geminiUsage{Total: thread.usage.Total}
	}
	return thread.usage
}

// Resolve the actual ACP variant once. The picker may already select a
// different model for the next turn by the time the first update arrives.
func (t geminiTurn) usageFor(variant string) func(antigravity.Usage) {
	slug, effort := t.g.variantSelection(variant)
	return func(u antigravity.Usage) { t.usage(slug, effort, u) }
}

// Print mode can report occupancy after Codex has saved turn/completed.
// Keep only the owning conversation and turn alive until the reading arrives.
func (t geminiTurn) deferredUsageFor(variant string) func(antigravity.Usage) {
	model, effort := t.g.variantSelection(variant)
	var once sync.Once
	return func(u antigravity.Usage) {
		once.Do(func() { t.recordUsage(model, effort, u, true) })
	}
}

// Send the actual session size to Desktop,
// separately from the prompt totals. Feeding cumulative totals into the
// Responses shim would make Codex compact the wrong conversation.
func (t geminiTurn) usage(model, effort string, u antigravity.Usage) {
	t.recordUsage(model, effort, u, false)
}

func (t geminiTurn) recordUsage(model, effort string, u antigravity.Usage, deferred bool) {
	if t.turn == "" {
		return
	}
	t.g.mu.Lock()
	thread := t.g.threads[t.thread]
	active := thread.turn == t.turn && thread.ticket != ""
	if deferred && (t.warm == nil || t.g.warm[t.thread] != t.warm || t.g.closed || thread.compact != nil || thread.needsHistory || thread.lastTurn == t.turn && thread.ticket != "") {
		t.g.mu.Unlock()
		return
	}
	completed := deferred && thread.ticket == "" && thread.lastTurn == t.turn
	if !active && !completed || !thread.matchesGeminiSelection(model, effort) {
		t.g.mu.Unlock()
		return
	}
	prior := thread.usage
	if c := thread.compact; c != nil && c.usage != nil {
		prior = c.usage
	}
	report := prior.updated(u)
	// A failed or interrupted compact must not replace the visible meter.
	if c := thread.compact; c != nil {
		c.usage = report
		t.g.mu.Unlock()
		return
	}
	thread.usage = report
	if completed {
		_ = t.g.saveDesktopSelection(t.thread, thread.selection())
	}
	t.g.threads[t.thread] = thread
	t.g.mu.Unlock()
	t.b.emit(report.notification(t.thread, t.turn))
}

func (prior *geminiUsage) updated(u antigravity.Usage) *geminiUsage {
	report := geminiUsage{Window: u.Size, Last: geminiTokenCounts{Tokens: u.Used}}
	if prior != nil {
		report.Total = prior.Total
	}
	if p := u.Turn; p != nil {
		report.Total.Input += p.InputTokens
		report.Total.Output += p.OutputTokens
		report.Total.Cached += p.CachedReadTokens
		report.Total.Written += p.CachedWriteTokens
		report.Total.Reasoning += p.ThoughtTokens
		report.Total.Tokens += p.TotalTokens
		// A multi-step prompt may cover several context windows.
		if p.TotalTokens == u.Used {
			report.Last = geminiTokenCounts{Input: p.InputTokens, Output: p.OutputTokens, Cached: p.CachedReadTokens, Written: p.CachedWriteTokens, Reasoning: p.ThoughtTokens, Tokens: u.Used}
		}
	}
	return &report
}
