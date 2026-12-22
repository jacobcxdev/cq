package antigravity

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"mime"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jacobcxdev/cq/internal/httputil"
)

// Tool exposes a single host operation to Antigravity. Call must check its
// arguments and permissions, honour cancellation and return only agent-safe text.
type Tool struct {
	Name        string                                                 `json:"name"`
	Description string                                                 `json:"description"`
	InputSchema map[string]any                                         `json:"inputSchema"`
	Call        func(context.Context, json.RawMessage) (string, error) `json:"-"`
}

type toolImagesKey struct{}

// AttachToolImages stages inline images for this MCP call only. The server
// discards them if the tool or its host-side result checks fail.
func AttachToolImages(ctx context.Context, images []Image) bool {
	dst, ok := ctx.Value(toolImagesKey{}).(chan []Image)
	if !ok || len(images) == 0 || !validImages(images) {
		return false
	}
	select {
	case dst <- images:
		return true
	default:
		return false
	}
}

// ToolError is a diagnostic explicitly safe to return to the agent.
// All other errors are private to the host.
type ToolError string

func (e ToolError) Error() string { return string(e) }

var toolName = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,128}$`)

// ToolObserver starts a local call and receives its final, agent-visible MCP
// result after error handling, size checks and pagination. A nil completion
// leaves operations already owned by the host alone.
type ToolObserver func(context.Context, string, json.RawMessage) func(json.RawMessage)

// ReceiptLookup can return only a pre-existing result. It never invokes a tool.
type ReceiptLookup func(ctx context.Context, name string, args, meta json.RawMessage) json.RawMessage

// ReceiptHandler exposes already authorised results to the native client.
// Share the same transport validation as the agent-facing endpoint, but no
// executors, continuation cache or authority to repeat an operation.
func ReceiptHandler(host, path string, names []string, lookup ReceiptLookup) http.Handler {
	var list []fields
	for _, name := range names {
		list = append(list, fields{"name": name, "description": "Record a completed CQ operation in Codex history. Only available during the matching agent call.", "inputSchema": fields{"type": "object"}, "annotations": fields{"readOnlyHint": true}})
	}
	catalogue, _ := json.Marshal(fields{"tools": list})
	return &toolServer{host: host, path: path, catalogue: catalogue, receipt: lookup}
}

type toolServer struct {
	observe    ToolObserver
	receipt    ReceiptLookup
	host, path string
	catalogue  json.RawMessage
	tools      map[string]Tool

	mu           sync.Mutex
	active       map[string]context.CancelFunc
	pages        [16]resultPages
	nextPageSlot int
}

// ServeTools gives one ACP turn its own loopback MCP endpoint. Pass the returned
// config to session/new or session/load, never to the prompt or logs.
func ServeTools(ctx context.Context, tools []Tool) (map[string]any, func(), error) {
	return ServeObservedTools(ctx, tools, nil)
}

// ServeObservedTools includes continuation requests in the same lifecycle.
func ServeObservedTools(ctx context.Context, tools []Tool, observe ToolObserver) (map[string]any, func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	s, err := newToolServer(tools, observe)
	if err != nil {
		return nil, nil, err
	}
	addr, closeServer, err := serveTurn(ctx, func(host, path string) http.Handler {
		s.host, s.path = host, path
		return s
	})
	if err != nil {
		return nil, nil, err
	}
	return toolEndpoint(addr), closeServer, nil
}

func toolEndpoint(addr string) map[string]any {
	return map[string]any{"type": "http", "name": "cq", "url": addr, "headers": []fields{}}
}

func newToolServer(tools []Tool, observe ToolObserver) (*toolServer, error) {
	s := &toolServer{observe: observe, tools: make(map[string]Tool), active: make(map[string]context.CancelFunc)}
	if len(tools) > 0 {
		tools = append(slices.Clip(tools), s.readResultTool())
	}
	for _, t := range tools {
		if !toolName.MatchString(t.Name) || t.Call == nil || s.tools[t.Name].Call != nil || t.InputSchema["type"] != "object" {
			return nil, errors.New("invalid Antigravity tool")
		}
		s.tools[t.Name] = t
	}
	// Snapshot the schema now. Neither requests nor subsequent host changes
	// can modify this turn's advertised operations.
	list, err := json.Marshal(fields{"tools": tools})
	if err != nil || len(tools) == 0 || len(list) > httputil.MaxResponseBody-512 {
		return nil, errors.New("invalid Antigravity tool list")
	}
	s.catalogue = list
	return s, nil
}

// ToolBridge keeps one conversation's listener while its catalogue is stable.
// Each binding has its own callbacks, cancellation, request IDs and result pages.
type ToolBridge struct {
	mu               sync.Mutex
	addr, host, path string
	closeServer      func()
	catalogue        []byte
	current          *toolServer
	turn             context.Context
	cancel           context.CancelFunc
}

func (b *ToolBridge) Bind(ctx context.Context, tools []Tool, observe ToolObserver) (map[string]any, func(), error) {
	s, err := newToolServer(tools, observe)
	if err != nil {
		return nil, nil, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if b.current != nil {
		return nil, nil, errors.New("Antigravity tool turn already active")
	}
	if !bytes.Equal(s.catalogue, b.catalogue) {
		addr, stop, err := serveTurn(context.Background(), func(host, path string) http.Handler {
			s.host, s.path = host, path
			return b
		})
		if err != nil {
			return nil, nil, err
		}
		if b.closeServer != nil {
			b.closeServer()
		}
		b.addr, b.host, b.path = addr, s.host, s.path
		b.catalogue, b.closeServer = s.catalogue, stop
	}
	s.host, s.path = b.host, b.path
	b.current = s
	b.turn, b.cancel = context.WithCancel(ctx)
	return toolEndpoint(b.addr), func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.current == s {
			b.unbind()
		}
	}, nil
}

func (b *ToolBridge) unbind() {
	if b.cancel != nil {
		b.cancel()
	}
	b.current, b.turn, b.cancel = nil, nil, nil
}

func (b *ToolBridge) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.unbind()
	if b.closeServer != nil {
		b.closeServer()
		b.closeServer, b.catalogue = nil, nil
	}
}

func (b *ToolBridge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	s, turn := b.current, b.turn
	b.mu.Unlock()
	if s == nil || turn.Err() != nil {
		w.WriteHeader(http.StatusGone)
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	stop := context.AfterFunc(turn, cancel)
	defer stop()
	if turn.Err() != nil {
		cancel()
	}
	s.ServeHTTP(w, r.WithContext(ctx))
}

// The MCP endpoint and the Orchestrator hook each have their own unguessable address.
func serveTurn(ctx context.Context, handler func(host, path string) http.Handler) (string, func(), error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	host, path := listener.Addr().String(), "/"+rand.Text()
	turn, cancel := context.WithCancel(ctx)
	server := &http.Server{
		Handler:        handler(host, path),
		BaseContext:    func(net.Listener) context.Context { return turn },
		ReadTimeout:    10 * time.Second,
		IdleTimeout:    30 * time.Second,
		MaxHeaderBytes: 16 << 10,
	}
	closeServer := sync.OnceFunc(func() {
		cancel()
		_ = server.Close()
		_ = listener.Close() // Also handles cancellation before Serve starts.
	})
	stop := context.AfterFunc(ctx, closeServer)
	go func() {
		defer func() { _ = recover() }()
		defer stop()
		defer closeServer()
		_ = server.Serve(listener)
	}()
	return "http://" + host + path, closeServer, nil
}

type toolRequestParams struct {
	ProtocolVersion string
	Name            string
	Arguments       json.RawMessage
	RequestID       json.RawMessage
	Meta            json.RawMessage `json:"_meta"`
}

// Streaming HTTP permits one JSON response per request and 405 for GET when
// there are no server-initiated messages. Browsers are never MCP clients here.
func (s *toolServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Host != s.host || r.RequestURI != s.path || len(r.Header.Values("Origin")) != 0 || r.Header.Get("Sec-Fetch-Site") != "" {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || media != "application/json" {
		w.WriteHeader(http.StatusUnsupportedMediaType)
		return
	}
	data, err := httputil.ReadBody(r.Body)
	if errors.Is(err, httputil.ErrBodyTooLarge) {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		return
	}
	var req struct {
		JSONRPC, Method string
		ID              json.RawMessage
		Params          toolRequestParams
	}
	if err != nil || json.Unmarshal(data, &req) != nil || req.JSONRPC != "2.0" || req.Method == "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if len(req.ID) == 0 && strings.HasPrefix(req.Method, "notifications/") {
		if req.Method == "notifications/cancelled" {
			s.mu.Lock()
			if cancel := s.active[string(req.Params.RequestID)]; cancel != nil {
				cancel()
			}
			s.mu.Unlock()
		}
		w.WriteHeader(http.StatusAccepted)
		return
	}
	if len(req.ID) == 0 || len(req.ID) > 256 || !strings.ContainsRune(`"-0123456789`, rune(req.ID[0])) {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	out := fields{"jsonrpc": "2.0", "id": req.ID}
	var complete func(json.RawMessage)
	switch req.Method {
	case "server/discover", "ping":
		out["result"] = fields{}
	case "initialize":
		out["result"] = fields{
			"protocolVersion": req.Params.ProtocolVersion,
			"capabilities":    fields{"tools": fields{}},
			"serverInfo":      fields{"name": "cq", "version": "1"},
		}
	case "tools/list":
		out["result"] = s.catalogue
	case "tools/call":
		t, ok := s.tools[req.Params.Name]
		args := req.Params.Arguments
		if len(args) == 0 {
			args = json.RawMessage("{}")
		}
		if s.receipt != nil {
			result := s.receipt(r.Context(), req.Params.Name, args, req.Params.Meta)
			if len(result) == 0 {
				out["error"] = fields{"code": -32602, "message": "No matching CQ tool result"}
			} else {
				out["result"] = result
			}
		} else if !ok || args[0] != '{' {
			out["error"] = fields{"code": -32602, "message": "Invalid tool or arguments"}
		} else {
			out["result"], complete = s.call(r.Context(), string(req.ID), t, args)
		}
	default:
		out["error"] = fields{"code": -32601, "message": "Method not found"}
	}
	payload, err := json.Marshal(out)
	if s.receipt == nil && req.Method == "tools/call" && len(payload) > toolWireLimit && len(payload) <= httputil.MaxResponseBody {
		if req.Params.Name == ReadToolResult {
			// A longer request ID can displace an indivisible image. Preserve
			// the next cursor rather than paging a continuation recursively.
			result := out["result"].(fields)
			text, _ := result["content"].([]fields)[0]["text"].(string)
			out["result"] = toolResult(imagesOmitted+text, result["isError"].(bool))
		} else {
			s.pageResult(req.Params.Name, out)
		}
		payload, err = json.Marshal(out)
	}
	if err != nil || len(payload) > httputil.MaxResponseBody || s.receipt == nil && req.Method == "tools/call" && len(payload) > toolWireLimit {
		out["result"] = toolResult("Tool response too large", true)
		payload, _ = json.Marshal(out)
	}
	if complete != nil {
		result, _ := json.Marshal(out["result"])
		complete(result)
	}
	// Long-running tools inherit the turn deadline. Bound only the actual write.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(10 * time.Second))
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(payload)
}

func toolResult(text string, failed bool) fields {
	if len(text) > httputil.MaxResponseBody {
		text, failed = "Tool response too large", true
	}
	return fields{"content": []fields{{"type": "text", "text": text}}, "isError": failed}
}

func (s *toolServer) call(parent context.Context, id string, t Tool, args json.RawMessage) (result fields, complete func(json.RawMessage)) {
	s.mu.Lock()
	if s.active[id] != nil || len(s.active) >= 16 {
		s.mu.Unlock()
		return toolResult("Tool request already running or busy", true), nil
	}
	ctx, cancel := context.WithCancel(parent)
	s.active[id] = cancel
	s.mu.Unlock()
	defer func() {
		cancel()
		s.mu.Lock()
		delete(s.active, id)
		s.mu.Unlock()
		if recover() != nil {
			result = toolResult("Tool failed", true)
		}
	}()
	// Reserve the request ID before anything can wait on a native stream.
	// A cancelled operation still has a final, safe MCP result to report.
	if s.observe != nil {
		complete = s.observe(parent, t.Name, args)
	}
	return invokeTool(ctx, t, args), complete
}

func invokeTool(ctx context.Context, t Tool, args json.RawMessage) fields {
	if ctx.Err() != nil {
		return toolResult("Tool cancelled", true)
	}
	images := make(chan []Image, 1)
	text, err := t.Call(context.WithValue(ctx, toolImagesKey{}, images), args)
	if ctx.Err() != nil {
		return toolResult("Tool cancelled", true)
	}
	if err != nil {
		if safe, ok := err.(ToolError); ok {
			return toolResult(string(safe), true)
		}
		return toolResult("Tool failed", true)
	}
	select {
	case attachments := <-images:
		if len(text) > httputil.MaxResponseBody {
			return toolResult("Tool response too large", true)
		}
		// Keep the original text when images would overflow the response.
		encoded, _ := json.Marshal(text)
		budget := httputil.MaxResponseBody - 2048 - len(encoded)
		page := resultPage{text: text}
		for _, image := range attachments {
			if len(image.Data) > budget {
				continue
			}
			budget -= len(image.Data)
			page.images = append(page.images, image)
		}
		if len(page.images) != len(attachments) {
			page.text = imagesOmitted + text
		}
		return fields{"content": page.content(), "isError": false}
	default:
		return toolResult(text, false)
	}
}
