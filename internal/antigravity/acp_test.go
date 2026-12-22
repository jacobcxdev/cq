package antigravity

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

const testModel = "gemini-4-neon-low"
const testPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="

func projectServer() []map[string]any {
	return []map[string]any{{"type": "http", "name": "cq", "url": "http://127.0.0.1:10987/test", "headers": []any{}}}
}

func TestMain(m *testing.M) {
	if RunOrchestratorHook(os.Args[1:], os.Stdin, os.Stdout) {
		os.Exit(0)
	}
	if len(os.Args) > 1 && os.Args[1] == "--no-server" {
		if !fakeOrchestrator() {
			os.Exit(2)
		}
		os.Exit(0)
	}
	if len(os.Args) > 1 && os.Args[1] == "acp" {
		if !fakeAgent() {
			os.Exit(2)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// Run this test executable as the stdio agent, avoiding shell scripts or
// reliance on an installed CLI, credentials, or network.
func fakeAgent() bool {
	const base = "acp --disable-telemetry --include-default-customizations=false --sandbox"
	args := strings.Join(os.Args[1:], " ")
	profile := args == base+" --agent cq-codex"
	if os.Getenv("OPENAI_API_KEY") != "" || os.Getenv("GEMINI_API_KEY") != "" || os.Getenv("CQ_FIXTURE") != "" ||
		!profile && args != base {
		return false
	}
	dec := json.NewDecoder(os.Stdin)
	send := func(format string, args ...any) { fmt.Printf(format+"\n", args...) }
	var mode, model, project bool
	var active int
	for {
		var msg struct {
			ID     int
			Method string
			Params struct {
				CWD, SessionID, ModelID, ModeID string
				ProtocolVersion                 int
				Meta                            struct {
					Antigravity struct{ SystemPrompt struct{ Append string } }
				} `json:"_meta"`
				MCPServers []map[string]any
				Prompt     []struct{ Type, Text, Data, MIMEType string }
			}
		}
		if dec.Decode(&msg) != nil {
			return true
		}
		reply := func(s string) { send(`{"jsonrpc":"2.0","id":%d,"result":%s}`, msg.ID, s) }
		update := func(sid, typ, text string) {
			send(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":%q,"update":{"sessionUpdate":%q,"content":{"type":"text","text":%q}}}}`, sid, typ, text)
		}
		switch msg.Method {
		case "initialize":
			if msg.Params.ProtocolVersion != 1 {
				return false
			}
			if _, err := os.Stat("legacy"); err == nil {
				reply(`{"protocolVersion":1,"agentCapabilities":{"loadSession":true}}`)
			} else {
				reply(`{"protocolVersion":1,"agentCapabilities":{"loadSession":true,"mcpCapabilities":{"http":true},"promptCapabilities":{"image":true},"_meta":{"antigravity":{"systemPrompt":{"append":true}}}}}`)
			}
		case "session/new", "session/load":
			project = reflect.DeepEqual(msg.Params.MCPServers, projectServer())
			if project && msg.Params.Meta.Antigravity.SystemPrompt.Append != "follow project rules" {
				return false
			}
			if !filepath.IsAbs(msg.Params.CWD) || msg.Params.MCPServers == nil || len(msg.Params.MCPServers) != 0 && !project {
				return false
			}
			if _, err := os.Stat("legacy"); err == nil {
				_ = os.WriteFile("unexpected", nil, 0o600)
				return false
			}
			if msg.Method == "session/load" {
				if msg.Params.SessionID != "active" {
					send(`{"jsonrpc":"2.0","id":%d,"error":{"code":-1,"message":"PRIVATE"}}`, msg.ID)
					continue
				}
				update("active", "agent_message_chunk", "old text")
				send(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"active","update":{"sessionUpdate":"tool_call","toolCallId":"abc","title":"replayed","kind":"read"}}}`)
				if project {
					// A single replayed image can exceed the normal 4 MiB
					// scanner bound even when the attachment is within budget.
					send(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"active","update":{"sessionUpdate":"user_message_chunk","content":{"type":"image","data":"%s","mimeType":"image/png"}}}}`, strings.Repeat("A", 4<<20))
				}
			} else if msg.Params.SessionID != "" {
				return false
			}
			reply(`{"sessionId":"active","modes":{"currentModeId":"auto"},"models":{"availableModels":[{"modelId":"gemini-4-neon-low","name":"Gemini Neon (Low)"},{"modelId":"claude","name":"Claude"},{"modelId":"gemini-pro-orchestrator","name":"Orchestrator (Carbon)"},{"modelId":"gemini-4-neon-low","name":"Duplicate"},{"modelId":"gemini-a b","name":"Gemini Test"},{"modelId":"gemini-4-carbon-low","name":"Gemini Carbon (Low)"}]}}`)
		case "session/set_mode":
			mode = msg.Params.SessionID == "active" && msg.Params.ModeID == "default"
			reply("{}")
		case "session/set_model":
			if msg.Params.ModelID == "gemini-4-carbon-low" {
				reply("false")
				model = true
				continue
			}
			model = msg.Params.SessionID == "active" && msg.Params.ModelID == testModel
			reply("{}")
		case "session/prompt":
			if !mode || !model || msg.Params.SessionID != "active" || len(msg.Params.Prompt) == 0 || msg.Params.Prompt[0].Type != "text" {
				return false
			}
			switch msg.Params.Prompt[0].Text {
			case "messages":
				for _, part := range []struct{ session, kind, id, text string }{
					{"active", "agent_message_chunk", "first", "The "},
					{"active", "agent_thought_chunk", "thought", "private"},
					{"foreign", "agent_message_chunk", "other", "foreign"},
					{"active", "agent_message_chunk", "first", "result."},
					{"active", "agent_message_chunk", "next", ""},
					{"active", "agent_message_chunk", "second", "Answer."},
				} {
					send(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":%q,"update":{"sessionUpdate":%q,"messageId":%q,"content":{"type":"text","text":%q}}}}`, part.session, part.kind, part.id, part.text)
				}
				reply(`{"stopReason":"end_turn"}`)
			case "profile":
				if !profile || !project {
					return false
				}
				update("active", "agent_message_chunk", "profile active")
				reply(`{"stopReason":"end_turn"}`)
			case "usage":
				send(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"foreign","update":{"sessionUpdate":"usage_update","used":4,"size":5}}}`)
				for _, used := range []string{"null", "-1", "1001", "0", "900", "250"} {
					send(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"active","update":{"sessionUpdate":"usage_update","used":%s,"size":1000}}}`, used)
				}
				update("active", "agent_message_chunk", "OK")
				reply(`{"stopReason":"end_turn","usage":{"inputTokens":980,"outputTokens":20,"cachedReadTokens":140,"thoughtTokens":13,"totalTokens":1000}}`)
			case "steer-start":
				active = msg.ID
				update("active", "agent_message_chunk", "before")
			case "queued-thought", "queued-tool", "queued-stop":
				active = msg.ID
				update("foreign", "agent_message_chunk", "foreign")
				update("active", "user_message_chunk", "echo")
				send(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"active","update":{"sessionUpdate":"usage_update","used":0,"size":100}}}`)
				if msg.Params.Prompt[0].Text == "queued-stop" {
					continue
				}
				// A request/response barrier proves no second prompt was
				// written while only passive notifications had arrived.
				send(`{"jsonrpc":"2.0","method":"fixture/barrier","id":"gate","params":{}}`)
				var barrier struct{ ID string }
				if dec.Decode(&barrier) != nil || barrier.ID != "gate" {
					return false
				}
				if msg.Params.Prompt[0].Text == "queued-tool" {
					send(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"active","update":{"sessionUpdate":"tool_call","toolCallId":"abc","status":"pending"}}}`)
				} else {
					update("active", "agent_thought_chunk", "private")
				}
			case "steer":
				if active == 0 || msg.ID != active+1 || len(msg.Params.Prompt) != 2 || msg.Params.Prompt[1].Data != testPNG {
					return false
				}
				send(`{"jsonrpc":"2.0","id":%d,"result":{"stopReason":"end_turn"}}`, active)
				update("active", "agent_message_chunk", "after")
				reply(`{"stopReason":"end_turn"}`)
			case "project":
				if !project || len(msg.Params.Prompt) != 2 {
					return false
				}
				img := msg.Params.Prompt[1]
				if img.Type != "image" || img.MIMEType != "image/png" || img.Data != testPNG {
					return false
				}
				send(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"foreign","update":{"sessionUpdate":"tool_call","toolCallId":"abc","title":"foreign"}}}`)
				send(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"active","update":{"sessionUpdate":"tool_call","toolCallId":"abc","title":"MCP Tool read_test","kind":"execute","status":"pending","locations":[{"path":"a.go"}],"rawInput":{"ServerName":"cq","ToolName":"read_test","Arguments":{}}}}}`)
				send(`{"jsonrpc":"2.0","method":"session/request_permission","id":"req","params":{"sessionId":"active","toolCall":{"toolCallId":"abc"},"options":[{"optionId":"always","kind":"allow_always"},{"optionId":"run","kind":"allow_once"},{"optionId":"deny","kind":"reject_once"}]}}`)
				var response struct {
					ID     string
					Result struct {
						Outcome struct{ Outcome, OptionID string }
					}
				}
				if dec.Decode(&response) != nil || response.ID != "req" || response.Result.Outcome.Outcome != "selected" || response.Result.Outcome.OptionID != "run" {
					return false
				}
				send(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"active","update":{"sessionUpdate":"tool_call_update","toolCallId":"abc","status":"completed","rawOutput":"secret"}}}`)
				update("active", "agent_message_chunk", "ok")
				reply(`{"stopReason":"end_turn"}`)
			case "deny":
				send(`{"jsonrpc":"2.0","method":"session/request_permission","id":"req","params":{"sessionId":"active","options":[{"optionId":"allow","kind":"allow_once"}]}}`)
				var response struct {
					ID     string
					Result struct{ Outcome struct{ Outcome string } }
				}
				if dec.Decode(&response) != nil || response.ID != "req" || response.Result.Outcome.Outcome != "cancelled" {
					return false
				}
				return os.WriteFile("denied", nil, 0o600) == nil
			case "error":
				send(`{"jsonrpc":"2.0","id":%d,"error":{"code":-1,"message":"PRIVATE"}}`, msg.ID)
			case "mismatch":
				send(`{"jsonrpc":"2.0","id":999,"result":{"stopReason":"end_turn"}}`)
			case "unknown":
				send(`{"jsonrpc":"2.0","method":"fs/read_text_file","id":"read","params":{"path":"fixture"}}`)
				var response struct {
					ID    string
					Error struct{ Code int }
				}
				if dec.Decode(&response) != nil || response.ID != "read" || response.Error.Code != -32601 {
					return false
				}
				update("active", "agent_message_chunk", "unavailable")
				reply(`{"stopReason":"end_turn"}`)
			case "cancel":
				update("active", "agent_message_chunk", "waiting")
			case "partial":
				update("active", "agent_message_chunk", "partial")
				reply(`{"stopReason":"max_tokens"}`)
			case "empty":
				reply(`{"stopReason":"end_turn"}`)
			case "ready":
				send(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"active","update":{"sessionUpdate":"tool_call","content":[{"type":"content","content":{"type":"text","text":"tool output"}}]}}}`)
				update("active", "agent_thought_chunk", "private thought")
				update("foreign", "agent_message_chunk", "foreign")
				update("active", "agent_message_chunk", "hello ")
				update("active", "agent_message_chunk", "world")
				reply(`{"stopReason":"end_turn"}`)
			default:
				return false
			}
		case "session/cancel":
			return msg.Params.SessionID == "active" && os.WriteFile("cancelled", nil, 0o600) == nil
		default:
			return false
		}
	}
}

func TestPublicMessageBoundaries(t *testing.T) {
	var events []string
	req := Request{Dir: t.TempDir(), Model: testModel, Prompt: "messages",
		OnMessageBoundary: func() { events = append(events, "boundary") },
	}
	_, err := Run(t.Context(), os.Args[0], req, func(text string) error {
		events = append(events, text)
		return nil
	})
	if err != nil || !reflect.DeepEqual(events, []string{"The ", "result.", "boundary", "Answer."}) {
		t.Fatalf("unexpected public message events %q, %v", events, err)
	}
}

func TestCatalogueAndContinuation(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "fixture")
	t.Setenv("GEMINI_API_KEY", "fixture")
	t.Setenv("CQ_FIXTURE", "fixture")
	dir := t.TempDir()
	got, err := Models(t.Context(), os.Args[0], dir)
	want := []Model{{ID: testModel, Name: "Gemini Neon (Low)"}, {ID: "claude", Name: "Claude"}, {ID: "gemini-pro-orchestrator", Name: "Orchestrator (Carbon)"}, {ID: "gemini-4-carbon-low", Name: "Gemini Carbon (Low)"}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("models %v, %v", got, err)
	}
	for _, id := range []string{"", "active"} {
		var parts []string
		sid, err := Run(t.Context(), os.Args[0], Request{Dir: dir, SessionID: id, Model: testModel, Prompt: "ready"}, func(s string) error { parts = append(parts, s); return nil })
		if err != nil || sid != "active" || !reflect.DeepEqual(parts, []string{"hello ", "world"}) {
			t.Fatalf("session %q, parts %q, error %v", sid, parts, err)
		}
	}
}

func TestFailure(t *testing.T) {
	for _, tc := range []struct {
		prompt, model, id string
		want              error
	}{
		{"ready", "gemini-missing", "", ErrModelUnavailable},
		{"ready", "gemini-4-carbon-low", "", errProtocol},
		{"ready", "unknown-provider-model", "", ErrModelUnavailable},
		{"ready", testModel, "absent", ErrSessionUnavailable},
		{"error", testModel, "", nil},
		{"mismatch", testModel, "", nil},
		{"empty", testModel, "", nil},
		{"partial", testModel, "", nil},
		{"deny", testModel, "", ErrPermissionDenied},
	} {
		t.Run(tc.prompt, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			sid, err := Run(ctx, os.Args[0], Request{Dir: dir, SessionID: tc.id, Model: tc.model, Prompt: tc.prompt}, func(string) error { return nil })
			if sid != "" || err == nil || ctx.Err() != nil || strings.Contains(err.Error(), "PRIVATE") || tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("session %q, error %v", sid, err)
			}
			if tc.prompt == "deny" {
				if _, err := os.Stat(filepath.Join(dir, "denied")); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestCancellation(t *testing.T) {
	for _, explicit := range []bool{true, false} {
		t.Run(fmt.Sprint(explicit), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			want := errors.New("client gone")
			if explicit {
				want = context.Canceled
			}
			_, err := Run(ctx, os.Args[0], Request{Dir: dir, Model: testModel, Prompt: "cancel"}, func(string) error {
				if explicit {
					cancel()
					return nil
				}
				return want
			})
			if !errors.Is(err, want) {
				t.Fatalf("error %v", err)
			}
			if _, err := os.Stat(filepath.Join(dir, "cancelled")); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestUnexpectedClientRequest(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	var result string
	_, err := Run(ctx, os.Args[0], Request{Dir: dir, Model: testModel, Prompt: "unknown"}, func(s string) error { result += s; return nil })
	if err != nil || result != "unavailable" {
		t.Fatalf("unexpected response %q, %v", result, err)
	}
}

func TestUnavailable(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing")
	if _, err := Models(t.Context(), missing, dir); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("missing executable: %v", err)
	}
	if _, err := Models(t.Context(), os.Args[0], "."); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("relative workspace: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Models(ctx, os.Args[0], dir); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %v", err)
	}
}

func TestProjectTurn(t *testing.T) {
	for _, id := range []string{"", "active"} {
		t.Run("session_"+id, func(t *testing.T) {
			t.Parallel()
			var events []ToolUpdate
			var approvals []Permission
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			r := Request{
				Dir: t.TempDir(), SessionID: id, Model: testModel, Prompt: "project",
				Instructions: "follow project rules", MCPServers: projectServer(), Images: []Image{{testPNG, "image/png"}},
				OnTool:     func(u ToolUpdate) { events = append(events, u) },
				Permission: func(ctx context.Context, p Permission) bool { approvals = append(approvals, p); return true },
			}
			var reply string
			sid, err := Run(ctx, os.Args[0], r, func(s string) error { reply += s; return nil })
			if err != nil || sid != "active" || reply != "ok" {
				t.Fatalf("session %q, response %q, error %v", sid, reply, err)
			}
			want := []ToolUpdate{{"abc", "MCP Tool read_test", "execute", "pending"}, {"abc", "MCP Tool read_test", "execute", "completed"}}
			if !reflect.DeepEqual(events, want) {
				t.Errorf("tool events %v", events)
			}
			if !reflect.DeepEqual(approvals, []Permission{{"abc", "MCP Tool read_test", "execute", `{"ServerName":"cq","ToolName":"read_test","Arguments":{}}`, []string{"a.go"}}}) {
				t.Errorf("permission %v", approvals)
			}
		})
	}
}

func TestMissingCapabilities(t *testing.T) {
	for _, req := range []Request{{MCPServers: projectServer()}, {Images: []Image{{testPNG, "image/png"}}}, {Instructions: "follow project rules"}} {
		req.Dir = t.TempDir()
		req.Model, req.Prompt = testModel, "ready"
		if err := os.WriteFile(filepath.Join(req.Dir, "legacy"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := Run(t.Context(), os.Args[0], req, func(string) error { return nil })
		if !errors.Is(err, ErrIncompatible) {
			t.Errorf("unsupported capability: %v", err)
		}
		if _, err := os.Stat(filepath.Join(req.Dir, "unexpected")); !errors.Is(err, os.ErrNotExist) {
			t.Error("created session before checking capabilities")
		}
	}
}

func TestInvalidImagesRejectedBeforeLaunch(t *testing.T) {
	png, err := base64.StdEncoding.DecodeString(testPNG)
	if err != nil {
		t.Fatal(err)
	}
	padded := make([]byte, 2<<20)
	copy(padded, png)
	img := Image{base64.StdEncoding.EncodeToString(padded), "image/png"}
	batch := []Image{img, img, img, img, img}
	if !validImages(batch) {
		t.Fatal("valid total at limit rejected")
	}
	var many []Image
	for range 9 {
		many = append(many, Image{testPNG, "image/png"})
	}
	if !validImages(many) {
		t.Fatal("small images within the total budget were rejected")
	}
	for name, imgs := range map[string][]Image{
		"invalid base64": {{"@invalid", "image/png"}},
		"non image":      {{testPNG, "text/plain"}},
		"wrong mime":     {{testPNG, "image/jpeg"}},
		"empty":          {{"", "image/png"}},
		"combined size":  append(batch, Image{testPNG, "image/png"}),
	} {
		r := Request{Model: testModel, Prompt: "ready", Images: imgs}
		if _, err := Run(t.Context(), "missing", r, func(string) error { return nil }); !errors.Is(err, errTurn) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestRejectedMCPServers(t *testing.T) {
	for _, s := range []map[string]any{
		{"name": "cq", "command": "arbitrary"},
		{"name": "cq", "type": "http", "url": "https://example.invalid/tool"},
		{"name": "cq", "type": "http", "url": "http://127.0.0.1:1234@example.invalid/tool"},
	} {
		r := Request{Dir: t.TempDir(), Model: testModel, Prompt: "ready", MCPServers: []map[string]any{s}}
		if _, err := Run(t.Context(), os.Args[0], r, func(string) error { return nil }); !errors.Is(err, ErrUnavailable) {
			t.Errorf("unexpected MCP accepted: %v", err)
		}
	}
}

type replyBuffer struct{ bytes.Buffer }

func (*replyBuffer) Close() error { return nil }

func TestPermissionDecisions(t *testing.T) {
	const allow = `{"optionId":"run","kind":"allow_once"}`
	for _, tc := range []struct {
		name, options string
		ask, approved bool
	}{
		{"approved", allow, true, true},
		{"rejected", allow, true, false},
		{"cancelled", allow, true, false},
		{"foreign", allow, false, false},
		{"during load", allow, false, false},
		{"no callback", allow, false, false},
		{"no id", allow, false, false},
		{"different operation", allow, false, false},
		{"missing", `{"optionId":"always","kind":"allow_always"}`, false, false},
		{"ambiguous", allow + `,{"optionId":"run2","kind":"allow_once"}`, false, false},
		{"duplicate", allow + `,{"optionId":"run","kind":"allow_always"}`, false, false},
		{"blank", `{"optionId":"","kind":"allow_once"}`, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var msg message
			if err := json.Unmarshal([]byte(`{"id":4,"method":"session/request_permission","params":{"sessionId":"active","toolCall":{"toolCallId":"abc","title":"Run","kind":"execute","rawInput":{"command":"true"}},"options":[`+tc.options+`]}}`), &msg); err != nil {
				t.Fatal(err)
			}
			if tc.name == "no id" {
				msg.Params.ToolCall.ToolCallID = ""
			}
			if tc.name == "foreign" {
				msg.Params.SessionID = "other"
			}
			var buf replyBuffer
			asked := false
			c := client{ctx: ctx, id: "active", in: &buf, emit: func(string) error { return nil }}
			if tc.name == "different operation" {
				c.tools = map[string]toolCall{"abc": msg.Params.ToolCall}
				msg.Params.ToolCall = toolCall{ToolCallID: "abc", Title: "Another tool", Kind: "execute"}
			}
			c.prompting.Store(tc.name != "during load")
			if tc.name != "no callback" {
				c.permission = func(ctx context.Context, p Permission) bool {
					asked = true
					if p.ID != "abc" || p.Title != "Run" || p.Kind != "execute" || p.RawInput != `{"command":"true"}` {
						t.Errorf("permission input %+v", p)
					}
					if tc.name == "cancelled" {
						cancel()
					}
					return tc.name != "rejected"
				}
			}
			err := c.receive(msg)
			if asked != tc.ask || (err == nil) != tc.approved || strings.Contains(buf.String(), `"outcome":"selected"`) != tc.approved {
				t.Errorf("callback %v, error %v, response %s", asked, err, buf.String())
			}
		})
	}
}

func TestPromptUsageDistinguishesCompactionAndTotals(t *testing.T) {
	var got []Usage
	req := Request{Dir: t.TempDir(), Model: testModel, Prompt: "usage", OnUsage: func(u Usage) { got = append(got, u) }}
	_, err := Run(t.Context(), os.Args[0], req, func(string) error { return nil })
	want := []Usage{{0, 1000, nil}, {900, 1000, nil}, {250, 1000, nil}, {250, 1000, &TurnUsage{InputTokens: 980, OutputTokens: 20, CachedReadTokens: 140, ThoughtTokens: 13, TotalTokens: 1000}}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("usage=%+v err=%v", got, err)
	}
}
