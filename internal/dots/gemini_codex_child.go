package dots

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"

	cqhttp "github.com/jacobcxdev/cq/internal/httputil"
)

const geminiAstra = "gpt-6.3-astra"

// Native child requests inherit the original turn's metadata patch. Match
// their own identities to independent desktop events, never to the parent
// ticket alone. Like tasks, the registry is protected by geminiDisplay.mu.
type geminiChildRegistry struct {
	bridge  *cloudBridge
	active  map[string]geminiChildBinding
	changed chan struct{}
}

type geminiChildBinding struct {
	parent, turn, model, ticket string
	steerCall                   string
}

func (d *geminiDisplay) bindBridge(b *cloudBridge) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.children.bridge == nil {
		d.children = geminiChildRegistry{bridge: b, active: make(map[string]geminiChildBinding), changed: make(chan struct{})}
	}
}

func (d *geminiDisplay) forgetChild(id string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.children.active, id)
}

// The child's first turn can precede the parent's spawn result. Keep early
// events separate from authorised threads. Nothing can claim them until the
// app server confirms the exact child ID, model and parent.
type geminiEarlyChild struct {
	turn, prompt string
}

func (g *geminiDesktop) startTurn(id, turn string) {
	if id == "" || turn == "" {
		return
	}
	if t, ok := g.threads[id]; ok {
		if t.parent != "" && (t.turn == "" || t.turn == turn) {
			t.turn = turn
			g.assignChild(id, t)
		} else if t.parent == "" && t.ticket != "" {
			if c := t.compact; c != nil {
				if c.turn != "" {
					return
				}
				c.turn = turn
				close(c.ready)
			}
			t.turn = turn
			g.threads[id] = t
		}
		return
	}
	if g.display == nil || len(g.earlyChildren) >= 128 {
		return
	}
	d := g.display
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, task := range d.tasks {
		spawning := task.waiting != nil && task.waiting.name == "spawn_agent"
		for _, a := range task.assignments {
			spawning = spawning || a.name == "spawn_agent"
		}
		if !spawning {
			continue
		}
		if g.earlyChildren == nil {
			g.earlyChildren = make(map[string]geminiEarlyChild)
		}
		if g.earlyChildren[id].turn != turn {
			g.earlyChildren[id] = geminiEarlyChild{turn: turn}
		}
		return
	}
}

func (g *geminiDesktop) assignChild(id string, t geminiThread) {
	if early, ok := g.earlyChildren[id]; ok {
		delete(g.earlyChildren, id)
		t.turn = early.turn
		if t.path == "" {
			t.assignment = early.prompt
		}
	}
	g.threads[id] = t
	if t.turn != "" && t.assignment != "" {
		g.bindChild(id, t, geminiTask{Prompt: t.assignment})
	}
}

// Never open local paths supplied in a child event.
func geminiChildPrompt(raw json.RawMessage) string {
	var parts []struct{ Type, Text string }
	if json.Unmarshal(raw, &parts) != nil {
		return ""
	}
	var text []string
	for _, part := range parts {
		if part.Type != "text" {
			return ""
		}
		text = append(text, part.Text)
	}
	prompt := strings.Join(text, "\n")
	if strings.TrimSpace(prompt) == "" {
		return ""
	}
	return prompt
}

// Called with g.mu held. Only trusted app-server events establish ancestry,
// the assigned model, and the new user input. The HTTP transcript is private.
func (g *geminiDesktop) observeChild(params cloudMessage, started bool) {
	id, turn := cloudHarnessString(params, "threadId"), cloudHarnessString(params, "turnId")
	t, ok := g.threads[id]
	if turn == "" || ok && t.parent == "" && t.ticket == "" || !ok && g.earlyChildren[id].turn != turn {
		return
	}
	item := cloudHarnessObject(params["item"])
	d := g.display
	kind := cloudHarnessString(item, "type")
	if !ok {
		if early := g.earlyChildren[id]; !started && kind == "userMessage" && early.prompt == "" && len(item["content"]) <= 1<<20 {
			early.prompt = geminiChildPrompt(item["content"])
			g.earlyChildren[id] = early
		}
		return
	}
	if started {
		if turn == t.turn && kind == "collabAgentToolCall" {
			d.childSteer(id, item, true)
		}
		return
	}
	// The child turn can start before Codex publishes its parent’s spawn
	// result. Bind only an initial user message on a confirmed child.
	if t.parent != "" && t.path == "" && t.turn == "" && t.ticket == "" && kind == "userMessage" {
		t.turn = turn
		g.threads[id] = t
	}
	if turn != t.turn {
		return
	}
	d.observeToolResult(t.ticket, id, item)
	switch kind {
	case "subAgentActivity":
		g.collaboration(id, t, item)
	case "collabAgentToolCall":
		if d.childSteer(id, item, false) {
			return
		}
		if cloudHarnessString(item, "tool") != "spawnAgent" || cloudHarnessString(item, "senderThreadId") != id || cloudHarnessString(item, "status") != "completed" {
			return
		}
		var ids []string
		if json.Unmarshal(item["receiverThreadIds"], &ids) != nil || len(ids) != 1 || ids[0] == "" {
			return
		}
		child := ids[0]
		if _, known := g.threads[child]; known {
			return
		}
		model, effort := cloudHarnessString(item, "model"), cloudHarnessString(item, "reasoningEffort")
		if model != geminiAstra && !strings.HasPrefix(model, geminiPrefix) {
			return
		}
		g.assignChild(child, geminiThread{parent: id, model: model, effort: effort, scope: t.scope})
	case "userMessage":
		if t.parent != "" && t.path == "" && t.ticket == "" {
			t.assignment = geminiChildPrompt(item["content"])
			g.assignChild(id, t)
		}
	}
}

// Multi-agent v2 sends a native activity instead of a userMessage.
// Match the server's call ID and resolved model to the original assignment.
// Never extract a prompt from the child's inherited conversation.
func (g *geminiDesktop) collaboration(id string, t geminiThread, item cloudMessage) {
	child, path := cloudHarnessString(item, "agentThreadId"), cloudHarnessString(item, "agentPath")
	call := cloudHarnessString(item, "id")
	kind := cloudHarnessString(item, "kind")
	if child == "" || child == id || path == "" || call == "" || (kind != "started" && kind != "interacted") {
		return
	}
	d := g.display
	d.mu.Lock()
	parent := d.tasks[t.ticket]
	if parent == nil || parent.thread != id {
		d.mu.Unlock()
		return
	}
	a := parent.assignments[call]
	delete(parent.assignments, call)
	d.mu.Unlock()
	if a == nil {
		return
	}
	msg := cloudHarnessString(cloudHarnessObject([]byte(a.args)), "message")
	if strings.TrimSpace(msg) == "" {
		return
	}
	current, known := g.threads[child]
	if kind == "started" {
		model, effort := cloudHarnessString(item, "model"), cloudHarnessString(item, "reasoningEffort")
		if known || a.name != "spawn_agent" || (model != geminiAstra && !strings.HasPrefix(model, geminiPrefix)) {
			return
		}
		current = geminiThread{parent: id, model: model, effort: effort, scope: t.scope, path: path}
	} else {
		if !known || current.parent != id || current.path != path || a.name == "spawn_agent" {
			return
		}
		if current.ticket != "" {
			d.mu.Lock()
			d.acceptChildInput(child, call, msg)
			d.mu.Unlock()
			return
		}
		if a.name != "followup_task" {
			return
		}
	}
	current.assignment = msg
	g.assignChild(child, current)
}

func (g *geminiDesktop) bindChild(id string, t geminiThread, task geminiTask) {
	d := g.display
	t.assignment = ""
	g.threads[id] = t
	d.mu.Lock()
	b := d.children.bridge
	_, active := d.children.active[id]
	d.mu.Unlock()
	if b == nil || active {
		return
	}
	if t.model != geminiAstra {
		var variant string
		for _, entry := range g.modelEntries() {
			if entry.Slug == t.model {
				variant = entry.variants[t.effort]
			}
		}
		if variant == "" {
			return
		}
		if g.saveSelection(id, t.model, t.effort) != nil {
			return
		}
		ticket, err := d.register(id, func(ctx context.Context, emit func(string) error, n geminiNative) error {
			return g.runTask(ctx, b, id, variant, t.scope, task, emit, n)
		})
		if err != nil {
			return
		}
		t.ticket = ticket
		g.threads[id] = t
	}
	d.mu.Lock()
	if live := d.tasks[t.ticket]; live != nil {
		live.path = t.path
	}
	d.children.active[id] = geminiChildBinding{parent: t.parent, turn: t.turn, model: t.model, ticket: t.ticket}
	close(d.children.changed)
	d.children.changed = make(chan struct{})
	d.mu.Unlock()
}

// The app-server writes stdio events and HTTP requests concurrently. Allow
// those events to catch up, without admitting an unobserved child.
func (d *geminiDisplay) childBinding(r *http.Request) (geminiChildBinding, bool) {
	id := r.Header.Get("Thread-Id")
	parent := r.Header.Get("X-Codex-Parent-Thread-Id")
	if id == "" || parent == "" || len(r.Header.Values("X-Codex-Parent-Thread-Id")) != 1 {
		return geminiChildBinding{}, false
	}
	meta := cloudHarnessObject([]byte(r.Header.Get("X-Codex-Turn-Metadata")))
	turn := cloudHarnessString(meta, "turn_id")
	if cloudHarnessString(meta, "thread_id") != id || turn == "" || cloudHarnessString(meta, "subagent_kind") != "thread_spawn" {
		return geminiChildBinding{}, false
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	for {
		d.mu.Lock()
		binding, found := d.children.active[id]
		changed := d.children.changed
		d.mu.Unlock()
		if found {
			return binding, binding.parent == parent && binding.turn == turn && binding.model == cloudHarnessString(meta, "model")
		}
		if changed == nil {
			return geminiChildBinding{}, false
		}
		select {
		case <-ctx.Done():
			return geminiChildBinding{}, false
		case <-changed:
		}
	}
}

func (d *geminiDisplay) claimChild(r *http.Request) string {
	child, ok := d.childBinding(r)
	if !ok {
		return ""
	}
	return child.ticket
}

// Codex keeps the parent's provider even when spawn_agent selects Astra.
// Relay only a confirmed native Astra child to the existing local CQ route.
// No credentials, browser cookies, or Google requests cross this boundary.
func (d *geminiDisplay) serveAstra(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get("X-Codex-Parent-Thread-Id") == "" || cloudHarnessString(cloudHarnessObject([]byte(r.Header.Get("X-Codex-Turn-Metadata"))), "model") != geminiAstra {
		return false
	}
	if r.Method != "POST" || r.Host != d.host || r.RequestURI != d.path+"/responses" || len(r.Header.Values("Origin")) != 0 || len(r.Header.Values("Thread-Id")) != 1 || len(r.Header.Values("X-Codex-Turn-Metadata")) != 1 {
		http.NotFound(w, r)
		return true
	}
	binding, ok := d.childBinding(r)
	if !ok || binding.model != geminiAstra {
		http.NotFound(w, r)
		return true
	}
	d.mu.Lock()
	base := environmentValue(d.children.bridge.deps.environment, "OPENAI_BASE_URL")
	d.mu.Unlock()
	if _, err := nativeCloudArguments(nil, []string{"OPENAI_BASE_URL=" + base}); err != nil {
		http.Error(w, "Local Codex route unavailable", http.StatusServiceUnavailable)
		return true
	}
	target, _ := url.Parse(strings.TrimSuffix(base, "/") + "/responses")
	body, err := cqhttp.ReadBodyLimit(r.Body, 64<<20)
	var req struct{ Model string }
	if err != nil || json.Unmarshal(body, &req) != nil || req.Model != geminiAstra {
		http.Error(w, "Invalid child model", 400)
		return true
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	proxy := httputil.ReverseProxy{Rewrite: func(p *httputil.ProxyRequest) {
		p.Out.URL = target
		p.Out.Host = target.Host
		p.Out.Header.Del("Authorization")
		p.Out.Header.Del("Cookie")
	}, FlushInterval: -1, ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) { http.Error(w, "Codex child unavailable", 502) }}
	proxy.ServeHTTP(w, r)
	return true
}
