package codexdesktop

import (
	"context"
	"os"
	"path/filepath"
	"time"

	"github.com/jacobcxdev/cq/internal/antigravity"
)

type geminiRuntime interface {
	Prewarm(context.Context, string, antigravity.Request) error
	Run(context.Context, string, antigravity.Request, func(string) error) (string, error)
	Close() error
}

// One runtime and loopback address per Codex conversation. g.mu protects the
// lifetime, never the provider calls. Prewarming sends no user input.
type geminiSession struct {
	runtime geminiRuntime
	bridge  antigravity.ToolBridge
	model   string
	account os.FileInfo
	cancel  context.CancelFunc
	ready   chan struct{}
	idle    *time.Timer
}

func (g *geminiDesktop) prepareSession(id string, t geminiThread) {
	if g.newRuntime == nil || g.closed {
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
		g.sessionForModel(id, variant, entry.roles[variant])
		return
	}
	if !desktopUsesACP(t.model) {
		g.retire(id)
	}
}

func (g *geminiDesktop) sessionForModel(id, variant string, pair antigravity.OrchestratorVariant) *geminiSession {
	account, ok := g.accountSetting()
	if s := g.warm[id]; s != nil {
		if ok && s.model == variant && sameGeminiSetting(account, s.account) {
			return s
		}
		g.retire(id)
	}
	if !ok {
		return nil
	}
	if g.warm == nil {
		g.warm = make(map[string]*geminiSession)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &geminiSession{runtime: g.newRuntime(), model: variant, account: account, cancel: cancel, ready: make(chan struct{})}
	g.warm[id] = s
	g.expireSession(id, s)
	go func() {
		defer close(s.ready)
		defer func() { _ = recover() }()
		dir := filepath.Join(g.threadDir(id), "workspace")
		if ctx.Err() == nil && PrivateDirectory(dir) == nil {
			// An unsuccessful warmup leaves Run responsible for a normal cold start.
			_ = s.runtime.Prewarm(ctx, g.binary, antigravity.Request{Dir: dir, CodexProfile: true, Model: variant, Orchestrator: pair})
		}
	}()
	return s
}

func (g *geminiDesktop) acquireSession(id, variant string) *geminiSession {
	if g.newRuntime == nil || g.closed {
		return nil
	}
	var pair antigravity.OrchestratorVariant
	for _, entry := range g.modelEntries() {
		if p, ok := entry.roles[variant]; ok {
			pair = p
			break
		}
	}
	s := g.sessionForModel(id, variant, pair)
	if s != nil && s.idle != nil {
		s.idle.Stop()
		s.idle = nil
	}
	return s
}

func (g *geminiDesktop) releaseSession(id string, s *geminiSession) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.warm[id] != s {
		return
	}
	g.expireSession(id, s)
}

func (g *geminiDesktop) expireSession(id string, s *geminiSession) {
	var timer *time.Timer
	timer = time.AfterFunc(5*time.Minute, func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.warm[id] == s && s.idle == timer {
			g.retire(id)
		}
	})
	s.idle = timer
}

// Do not block the stdio reader on a process exit. Closing can finish a
// usage callback that needs g.mu, so it runs outside the critical section.
func (g *geminiDesktop) retire(id string) {
	s := g.warm[id]
	if s == nil {
		return
	}
	delete(g.warm, id)
	if s.idle != nil {
		s.idle.Stop()
	}
	s.cancel()
	g.stopping.Add(1)
	go func() {
		defer g.stopping.Done()
		defer func() { _ = recover() }()
		<-s.ready
		s.bridge.Close()
		_ = s.runtime.Close()
	}()
}
