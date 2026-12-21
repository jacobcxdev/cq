package codexdesktop

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"

	cqhttp "github.com/jacobcxdev/cq/internal/httputil"
	"github.com/jacobcxdev/cq/internal/proxy"
)

// Installing a combined catalogue changes the app server's implicit
// default. Ask Codex for the original selection before applying it.
func (h *cloudHarness) nativeOpeningModel(method, id string, params cloudMessage) string {
	switch method {
	case "thread/resume", "thread/fork":
		if id == "" || len(params["history"]) != 0 && string(params["history"]) != "null" {
			return ""
		}
		result, err := h.call("thread/read", map[string]any{"threadId": id, "includeTurns": false})
		record := cloudHarnessObject(result["thread"])
		if err != nil || cloudHarnessString(record, "id") != id || cloudHarnessString(record, "modelProvider") != "openai" {
			return ""
		}
		// Desktop sends the saved rollout path alongside the ID. A path
		// takes precedence in Codex, so only use the ID's model when the
		// native record confirms the same rollout.
		if raw := params["path"]; len(raw) != 0 && string(raw) != "null" {
			if path := cloudHarnessString(params, "path"); path == "" || path != cloudHarnessString(record, "path") {
				return ""
			}
		}
		return cloudHarnessString(record, "model")
	case "thread/start":
		if model := cloudHarnessString(cloudHarnessObject(params["config"]), "model"); model != "" {
			return model
		}
		current, err := h.config(cloudHarnessString(params, "cwd"))
		if err != nil {
			return ""
		}
		config := cloudHarnessObject(current["config"])
		if provider := cloudHarnessString(config, "model_provider"); provider != "" && provider != "openai" {
			return ""
		}
		if model := cloudHarnessString(config, "model"); model != "" {
			return model
		}
		result, err := h.call("model/list", map[string]any{"modelProvider": "openai"})
		var rows []cloudMessage
		if err == nil && json.Unmarshal(result["data"], &rows) == nil {
			for _, row := range rows {
				if string(row["isDefault"]) == "true" {
					return cloudHarnessString(row, "model")
				}
			}
		}
	}
	return ""
}

// The first subscription establishes the catalogue for the loaded thread.
// A later Desktop resume cannot correct an earlier remote-control opening.
func (g *geminiDesktop) prepareNativeParent(b *cloudBridge, rpc *geminiRPC, params cloudMessage) bool {
	if !g.enabled() || g.modelCache == "" {
		return false
	}
	var config cloudMessage
	if raw := params["config"]; len(raw) != 0 && json.Unmarshal(raw, &config) != nil {
		return false
	}
	if len(config["model_catalog_json"]) != 0 || len(config["openai_base_url"]) != 0 {
		return false
	}
	if rpc.model == "" && b.harness != nil {
		rpc.model = b.harness.nativeOpeningModel(rpc.method, rpc.thread, params)
	}
	route, ok := g.nativeParentRoute(b, rpc.model)
	if !ok {
		return false
	}
	params["model"] = cloudHarnessRaw(rpc.model)
	rpc.scope = rpc.scope.updated(params)
	route.apply(params)
	rpc.nativeParent = true
	return true
}

// Caller holds g.mu. Match the server response to the original request
// before admitting a native parent's child events on either transport.
func (g *geminiDesktop) acceptNativeParent(rpc geminiRPC, raw json.RawMessage) {
	result := cloudHarnessObject(raw)
	if rpc.method == "turn/start" {
		if p, ok := g.nativeParents[rpc.thread]; ok && p.scope.revision == rpc.scope.revision {
			p.scope = rpc.scope
			g.nativeParents[rpc.thread] = p
		}
		return
	}
	actual := cloudHarnessString(result, "model")
	id := cloudThreadID(raw)
	if id != "" && cloudHarnessString(result, "modelProvider") == "openai" && (rpc.model == "" || actual == rpc.model) && g.nativeChildModel(actual) && (rpc.method != "thread/resume" || id == rpc.thread) {
		scope := geminiNativeScope(result)
		scope.plan = scope.plan || rpc.scope.plan
		g.rememberParent(id, "openai", actual, scope)
	}
}

// Codex validates explicit child overrides against its parent's model list
// and always inherits that parent's provider URL. Keep the normal Responses
// route for native requests, including WebSocket upgrades. Only an observed
// ACP child can claim a local turn.
func (g *geminiDesktop) nativeParentRoute(b *cloudBridge, model string) (desktopRoute, bool) {
	if model == "" || !g.enabled() || g.modelCache == "" {
		return desktopRoute{}, false
	}
	// A cold resume can precede the picker, and carry only a thread ID.
	// Do not wait on discovery in a home without a native catalogue.
	if len(g.modelEntries()) == 0 && len(geminiCachedModels(g.modelCache)) == 0 {
		return desktopRoute{}, false
	}
	if g.discover(b.ctx) != nil || !g.nativeChildModel(model) {
		return desktopRoute{}, false
	}
	base := environmentValue(b.deps.environment, "OPENAI_BASE_URL")
	if base == "" {
		return desktopRoute{}, false
	}
	if _, err := nativeCloudArguments(nil, []string{"OPENAI_BASE_URL=" + base}); err != nil {
		return desktopRoute{}, false
	}
	route, err := g.route(b, "openai", true)
	if err != nil {
		return desktopRoute{}, false
	}
	route.acp = false
	route.children = true
	route.base += "/native"
	return route, true
}

func (d *geminiDisplay) serveParent(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, d.path+"/native")
	if r.Host != d.host || len(r.Header.Values("Origin")) != 0 || r.URL.RawPath != "" ||
		(path != "/responses" && path != "/responses/compact" && path != "/models") || (r.Method != "GET" && r.Method != "POST") {
		http.NotFound(w, r)
		return
	}
	meta := cloudHarnessObject([]byte(r.Header.Get("X-Codex-Turn-Metadata")))
	if desktopUsesACP(cloudHarnessString(meta, "model")) {
		parent := r.Header.Get("X-Codex-Parent-Thread-Id")
		if parent == "" || len(r.Header.Values("X-Codex-Parent-Thread-Id")) != 1 || len(r.Header.Values("X-Codex-Turn-Metadata")) != 1 ||
			cloudHarnessString(meta, "parent_thread_id") != parent || cloudHarnessString(meta, "subagent_kind") != "thread_spawn" ||
			cloudHarnessString(meta, "thread_id") != r.Header.Get("Thread-Id") || path != "/responses" || r.URL.RawQuery != "" {
			http.NotFound(w, r)
			return
		}
		if r.Method == "GET" {
			w.WriteHeader(http.StatusUpgradeRequired)
			return
		}
		r.URL.Path = d.path + path
		r.RequestURI = r.URL.Path
		// Never forward the native route's authentication to the agent.
		r.Header.Del("Authorization")
		r.Header.Del("Cookie")
		body, err := cqhttp.ReadBodyLimit(r.Body, 64<<20)
		if err == nil && len(r.Header.Values("Content-Encoding")) != 0 {
			decoded, decodeErr := proxy.DecodeCodexRequest(body, strings.Join(r.Header.Values("Content-Encoding"), ","), proxy.CodexZstdLimits{MaxEncodedBytes: 64 << 20, MaxDecodedBytes: 64 << 20})
			err = decodeErr
			body = decoded.Decoded()
			r.Header.Del("Content-Encoding")
			r.ContentLength = int64(len(body))
		}
		var request struct{ Model string }
		if err != nil || json.Unmarshal(body, &request) != nil || request.Model != cloudHarnessString(meta, "model") {
			http.Error(w, "Invalid child model", 400)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		d.serve(w, r)
		return
	}
	d.mu.Lock()
	b := d.children.bridge
	d.mu.Unlock()
	if b == nil {
		http.NotFound(w, r)
		return
	}
	base := environmentValue(b.deps.environment, "OPENAI_BASE_URL")
	if base == "" {
		http.NotFound(w, r)
		return
	}
	if _, err := nativeCloudArguments(nil, []string{"OPENAI_BASE_URL=" + base}); err != nil {
		http.NotFound(w, r)
		return
	}
	target, _ := url.Parse(strings.TrimSuffix(base, "/") + path)
	target.RawQuery = r.URL.RawQuery
	relay := httputil.ReverseProxy{
		Rewrite:       func(p *httputil.ProxyRequest) { p.Out.URL = target; p.Out.Host = target.Host },
		FlushInterval: -1, ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			http.Error(w, "Local Codex route unavailable", 502)
		},
	}
	relay.ServeHTTP(w, r)
}

// Native parents have no ACP display ticket. Confirm the real server's
// child event before binding an assignment, including out-of-order starts.
func (g *geminiDesktop) observeNativeParent(id string, p geminiThread, item cloudMessage, started bool) {
	kind := cloudHarnessString(item, "type")
	if kind == "collabAgentToolCall" && g.display.childSteer(id, item, started) {
		return
	}
	if started || cloudHarnessString(item, "id") == "" {
		return
	}
	model := cloudHarnessString(item, "model")
	var child, path string
	switch kind {
	case "collabAgentToolCall":
		var ids []string
		if cloudHarnessString(item, "tool") != "spawnAgent" || cloudHarnessString(item, "senderThreadId") != id || cloudHarnessString(item, "status") != "completed" ||
			json.Unmarshal(item["receiverThreadIds"], &ids) != nil || len(ids) != 1 {
			return
		}
		child = ids[0]
	case "subAgentActivity":
		child, path = cloudHarnessString(item, "agentThreadId"), cloudHarnessString(item, "agentPath")
		if cloudHarnessString(item, "kind") != "started" || path == "" {
			return
		}
	default:
		return
	}
	if _, known := g.threads[child]; known || child == "" || child == id || !desktopUsesACP(model) || !g.enabled() {
		return
	}
	if g.threads == nil {
		g.threads = make(map[string]geminiThread)
	}
	g.assignChild(child, geminiThread{model: model, effort: cloudHarnessString(item, "reasoningEffort"), parent: id, scope: p.scope, path: path, nativeAssignment: path != ""})
}

// The path-based API has no child userMessage event. Only the final
// addressed assignment belongs to this turn. Never search the transcript
// for a fallback, or feed older messages to the agent on follow-up.
func nativeChildAssignment(input json.RawMessage, path string) string {
	i := strings.LastIndexByte(path, '/')
	if i <= 0 || i == len(path)-1 {
		return ""
	}
	var items []json.RawMessage
	if json.Unmarshal(input, &items) != nil || len(items) == 0 {
		return ""
	}
	return proxy.CodexChildAssignment(items[len(items)-1], path[:i], path)
}

// Caller holds g.mu. Native parents need no saved selection or ACP session.
func (g *geminiDesktop) rememberParent(id, provider, model string, scope geminiScope) {
	if g.nativeParents == nil {
		g.nativeParents = make(map[string]geminiThread)
	}
	g.nativeParents[id] = geminiThread{model: model, provider: provider, scope: scope, turn: g.nativeParents[id].turn}
}

// Keep remote requests in the harness's per-connection ID space. A gateway
// subscription can open a native parent, but cannot rebind a Desktop thread.
func (h *cloudHarness) gatewayParent(method, id string, params cloudMessage) *geminiRPC {
	g := h.b.deps.gemini
	rpc := geminiRPC{method: method, thread: id, model: cloudHarnessRequestedModel(params)}
	switch method {
	case "thread/start", "thread/resume":
		provider := cloudHarnessString(params, "modelProvider")
		if provider != "" && provider != "openai" || desktopUsesACP(rpc.model) ||
			desktopUsesACP(cloudHarnessModel(params)) || environmentValue(h.b.deps.environment, "OPENAI_BASE_URL") == "" {
			return nil
		}
		if g.prepareNativeParent(h.b, &rpc, params) {
			return &rpc
		}
	case "turn/start":
		g.mu.Lock()
		parent, ok := g.nativeParents[id]
		g.mu.Unlock()
		if ok && (rpc.model == "" || rpc.model == parent.model) {
			rpc.scope = parent.scope.updated(params)
			return &rpc
		}
	}
	return nil
}
