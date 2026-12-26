package codexdesktop

import (
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"strings"
)

// Only the native-to-backend reader uses this state. Segments and their ACKs
// travel unchanged. Bound the whole session to the native 100 MiB message limit.
type cloudGatewayChunks struct {
	parts map[string]*cloudGatewayAssembly
	size  int
}

type cloudGatewayAssembly struct {
	seq               uint64
	next, count, size int
	data              []byte
	stream            *cloudHarnessGatewayStream
}

func (c *cloudGatewayChunks) remove(source string) {
	if old := c.parts[source]; old != nil {
		c.size -= len(old.data)
		delete(c.parts, source)
	}
}

func (h *cloudHarness) pendingOpening(source string, id json.RawMessage) (geminiRPC, bool) {
	request := cloudHarnessRequestKey(source, id)
	matches := func(key string, method string) bool {
		return (method == "thread/start" || method == "thread/resume" || method == "thread/fork") &&
			((id == nil && strings.HasPrefix(key, source+"\x00")) || key == request)
	}
	d := h.b.deps.gemini
	if d != nil {
		d.mu.Lock()
		for key, rpc := range d.pending {
			if desktopUsesACP(rpc.model) && matches(key, rpc.method) {
				d.mu.Unlock()
				return rpc, true
			}
		}
		d.mu.Unlock()
	}
	// A native parent with the combined catalogue can switch to ACP later.
	h.mu.Lock()
	defer h.mu.Unlock()
	for key, req := range h.requests {
		if req.nativeParent != nil && matches(key, req.method) {
			return *req.nativeParent, true
		}
	}
	return geminiRPC{}, false
}

func (h *cloudHarness) chunkTurn(source, id, turn string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for key, t := range h.threads {
		if (id == "" || key == id && t.activeTurnID == turn) && t.active && t.subscriptions[source] && cloudHarnessActivitySource(t, source) {
			return true
		}
	}
	return false
}

// Large resumes include the initial page or the full rollout. Neither observer
// needs the history, so skip those arrays instead of copying them into state.
type cloudGatewayHistory struct{}

func (*cloudGatewayHistory) UnmarshalJSONFrom(d *jsontext.Decoder) error { return d.SkipValue() }

func (g *cloudHarnessGateway) observeChunk(session *cloudHarnessGatewaySession, raw []byte) {
	if g.h == nil || g.h.b == nil {
		return
	}
	var frame struct {
		Type   string          `json:"type"`
		Client string          `json:"client_id"`
		Stream string          `json:"stream_id"`
		Seq    uint64          `json:"seq_id"`
		Index  *int            `json:"segment_id"`
		Count  int             `json:"segment_count"`
		Size   int             `json:"message_size_bytes"`
		Chunk  json.RawMessage `json:"message_chunk_base64"`
	}
	if jsonv2.Unmarshal(raw, &frame) != nil || frame.Type != "server_message_chunk" ||
		!cloudGatewayIdentifier(frame.Client) || !cloudGatewayIdentifier(frame.Stream) ||
		frame.Seq == 0 || frame.Index == nil || frame.Count < 2 || frame.Count > frame.Size ||
		frame.Size <= cloudGatewayMaxEnvelopeBytes || frame.Size > 100<<20 || len(frame.Chunk) == 0 {
		return
	}
	source := cloudHarnessGatewaySource(frame.Client, frame.Stream)
	g.mu.Lock()
	stream := g.streams[source]
	current := stream != nil && stream.writer == session && frame.Seq > g.outputs[source]
	var opening bool
	if current && *frame.Index == 0 {
		for _, req := range stream.daybreak.pending {
			if req.method == "thread/resume" {
				opening = true
				break
			}
		}
	}
	g.mu.Unlock()
	if !current {
		return
	}
	desktop := g.h.b.deps.gemini
	c := &session.chunks
	if *frame.Index == 0 {
		c.remove(source)
		if _, pending := g.h.pendingOpening(source, nil); !pending && !opening && !g.h.chunkTurn(source, "", "") {
			return
		}
		if c.parts == nil {
			c.parts = make(map[string]*cloudGatewayAssembly)
		}
		c.parts[source] = &cloudGatewayAssembly{seq: frame.Seq, count: frame.Count, size: frame.Size, stream: stream}
	}
	part := c.parts[source]
	if part == nil || frame.Seq != part.seq {
		return
	}
	var chunk []byte
	if part.stream != stream || part.next != *frame.Index || part.count != frame.Count || part.size != frame.Size ||
		jsonv2.Unmarshal(frame.Chunk, &chunk) != nil || len(chunk) == 0 ||
		len(part.data)+len(chunk) > part.size || c.size+len(chunk) > 100<<20 {
		c.remove(source)
		return
	}
	part.data = append(part.data, chunk...)
	c.size += len(chunk)
	part.next++
	if part.next < part.count {
		return
	}
	c.remove(source)
	var reply cloudGatewayChunkRPC
	if len(part.data) != part.size || jsonv2.Unmarshal(part.data, &reply) != nil ||
		reply.Error != nil || reply.Version != nil && string(reply.Version) != `"2.0"` {
		return
	}
	var metadata []byte
	if reply.ID == nil {
		id, turn := reply.Params.ThreadID, reply.Params.Turn
		if string(reply.Method) != `"turn/completed"` || reply.Result != nil ||
			(turn.Status != "completed" && turn.Status != "failed" && turn.Status != "interrupted") ||
			!cloudGatewayIdentifier(id) || !cloudGatewayIdentifier(turn.ID) || !g.h.chunkTurn(source, id, turn.ID) {
			return
		}
		metadata = cloudHarnessRaw(cloudMessage{"method": reply.Method, "params": cloudHarnessRaw(reply.Params)})
	} else {
		if reply.Method != nil || reply.Result == nil {
			return
		}
		rpc, found := g.h.pendingOpening(source, reply.ID)
		result := reply.Result.Fields
		id := cloudHarnessString(reply.Result.Thread.Fields, "id")
		if !found {
			// Native-only clients can resume a large Daybreak thread even
			// without an ACP catalogue. Correlate by both RPC and thread.
			g.mu.Lock()
			req, ok := stream.daybreak.pending[cloudHarnessID(reply.ID)]
			g.mu.Unlock()
			if ok && req.method == "thread/resume" && req.thread == id && !desktopUsesACP(cloudHarnessString(result, "model")) {
				rpc = geminiRPC{method: req.method, thread: id, model: cloudHarnessString(result, "model")}
				found = rpc.model != ""
			}
		}
		if !found || !cloudGatewayIdentifier(id) || rpc.method == "thread/resume" && id != rpc.thread ||
			(result["threadId"] != nil && cloudHarnessString(result, "threadId") != id) ||
			cloudHarnessString(result, "modelProvider") != "openai" || cloudHarnessString(result, "model") != rpc.model {
			return
		}
		result["thread"] = cloudHarnessRaw(reply.Result.Thread.Fields)
		metadata = cloudHarnessRaw(cloudMessage{"id": reply.ID, "result": cloudHarnessRaw(result)})
	}
	g.mu.Lock()
	if g.streams[source] != stream || stream.writer != session || frame.Seq <= g.outputs[source] {
		g.mu.Unlock()
		return
	}
	g.outputs[source] = frame.Seq
	g.mu.Unlock()
	g.completePrepared(source, reply.ID)
	g.h.observeFrom(source, metadata)
	if reply.ID != nil {
		if desktop != nil {
			desktop.observeFrom(source, metadata)
		}
		g.daybreakReply(source, reply.ID, metadata)
	}
}

type cloudGatewayChunkRPC struct {
	ID      json.RawMessage `json:"id"`
	Method  json.RawMessage `json:"method"`
	Error   json.RawMessage `json:"error"`
	Version json.RawMessage `json:"jsonrpc"`
	Params  struct {
		ThreadID string `json:"threadId"`
		Turn     struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		} `json:"turn"`
	} `json:"params"`
	Result *struct {
		Thread struct {
			Turns  cloudGatewayHistory `json:"turns"`
			Fields cloudMessage        `json:",embed"`
		} `json:"thread"`
		Page   cloudGatewayHistory `json:"initialTurnsPage"`
		Fields cloudMessage        `json:",embed"`
	} `json:"result"`
}
