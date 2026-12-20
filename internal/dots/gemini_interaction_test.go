package dots

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jacobcxdev/cq/internal/antigravity"
	"github.com/jacobcxdev/cq/internal/httputil"
)

// Native search can return related tools even for an exact query. A result
// that fits the native transport can outgrow the MCP envelope after escaping.
func TestGeminiDeferredCatalogueExactLookup(t *testing.T) {
	schema := cloudHarnessRaw(map[string]string{"type": "object", "description": strings.Repeat("東京\"\n", 7600)})
	var offers []geminiOffer
	for i := range 12 {
		offers = append(offers, geminiOffer{Type: "function", Name: fmt.Sprintf("probe_%02d", i), Parameters: schema})
	}
	if len(cloudHarnessRaw(offers)) > httputil.MaxResponseBody {
		t.Fatal("fixture larger than native search")
	}
	var searches atomic.Int32
	tools := geminiHostTools(nil, func(_ context.Context, ns, name string, raw json.RawMessage) (string, error) {
		return ns + name + string(raw), nil
	}, func(context.Context, string) ([]geminiOffer, error) { searches.Add(1); return offers, nil })
	var req antigravity.Request
	stop, err := geminiTools(t.Context(), &req, tools)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	found, err := geminiFixtureCall(t.Context(), req, "find_codex_tools", map[string]string{"query": "probe"})
	var index struct{ Tools []geminiHostEntry }
	if err != nil || json.Unmarshal([]byte(found), &index) != nil || len(index.Tools) != 12 || index.Tools[10].Tool != "probe_10" {
		t.Fatalf("lost catalogue names: %d, %v", len(index.Tools), err)
	}
	out, err := geminiFixtureCall(t.Context(), req, "find_codex_tools", map[string]string{"query": index.Tools[10].Tool})
	for pages := 0; err == nil; pages++ {
		prefix, hint, more := strings.Cut(out, "\n\n[More output: read_tool_result ")
		if !more {
			break
		}
		var args map[string]string
		if pages >= 24 || json.Unmarshal([]byte(strings.TrimSuffix(hint, "]")), &args) != nil || args["tool"] != "find_codex_tools" {
			t.Fatal("wrong continuation")
		}
		var next string
		next, err = geminiFixtureCall(t.Context(), req, antigravity.ReadToolResult, args)
		out = prefix + next
	}
	var hits []geminiHostEntry
	if err != nil || json.Unmarshal([]byte(out), &hits) != nil || len(hits) != 1 || hits[0].Tool != "probe_10" || !slices.Equal(hits[0].InputSchema, schema) || searches.Load() != 2 {
		t.Fatalf("lost schema or repeated search: %d bytes, %d searches, %v", len(out), searches.Load(), err)
	}
	got, err := geminiFixtureCall(t.Context(), req, "call_codex_tool", map[string]any{"server": hits[0].Server, "tool": hits[0].Tool, "arguments": map[string]string{}})
	if err != nil || got != "probe_10{}" {
		t.Fatalf("could not invoke discovered tool: %s %v", got, err)
	}
}

func TestGeminiDeferredCatalogueAmbiguity(t *testing.T) {
	schema := cloudHarnessRaw(map[string]string{"type": "object", "description": strings.Repeat("\n", 200000)})
	probe := geminiOffer{Type: "function", Name: "probe", Parameters: schema}
	c := geminiHostCatalogue{entries: geminiHostEntries([]geminiOffer{
		{Type: "namespace", Name: "first", Tools: []geminiOffer{probe}},
		{Type: "namespace", Name: "second", Tools: []geminiOffer{probe}},
	})}
	found, err := c.find(t.Context(), json.RawMessage(`{"query":"probe"}`))
	var index struct{ Tools []geminiHostEntry }
	if err != nil || json.Unmarshal([]byte(found), &index) != nil || len(index.Tools) != 2 {
		t.Fatalf("ambiguous lookup omitted a server: %d bytes, %v", len(found), err)
	}
	found, err = c.find(t.Context(), json.RawMessage(`{"query":"second probe"}`))
	var hits []geminiHostEntry
	if err != nil || json.Unmarshal([]byte(found), &hits) != nil || len(hits) != 1 || hits[0].Server != "second" || !slices.Equal(hits[0].InputSchema, schema) {
		t.Fatalf("qualified lookup failed: %d bytes, %v", len(found), err)
	}
	probe.Parameters = cloudHarnessRaw(map[string]string{"type": "object", "description": strings.Repeat("\n", 360000)})
	c.entries = geminiHostEntries([]geminiOffer{probe})
	if found, err = c.find(t.Context(), json.RawMessage(`{"query":"probe"}`)); err == nil || found != "" {
		t.Fatal("single schema beyond transport limit returned as a usable result")
	}
}

func TestGeminiPlanNativeToolBoundary(t *testing.T) {
	question := geminiOffer{Type: "function", Name: "request_user_input_async", Parameters: cloudHarnessRaw(map[string]string{"type": "object"})}
	update := question
	update.Name = "update_plan"
	send := question
	send.Name = "send_message_to_user_async"
	offers := []geminiOffer{question, update,
		{Type: "namespace", Name: "message_user", Tools: []geminiOffer{send, question}},
		{Type: "namespace", Name: "mcp__message_user", Tools: []geminiOffer{question}},
	}
	var calls []string
	tools := geminiHostTools(geminiPlanOffers(offers), func(_ context.Context, ns, name string, raw json.RawMessage) (string, error) {
		calls = append(calls, ns+"."+name)
		return string(raw), nil
	}, nil)
	for _, tc := range []struct {
		server, tool string
		allowed      bool
	}{
		{"message_user", question.Name, true}, {"message_user", send.Name, false}, {"codex", question.Name, true}, {"codex", update.Name, true}, {"codex", "get_goal", false},
	} {
		args := map[string]string{"id": "one"}
		result, err := tools[1].Call(t.Context(), cloudHarnessRaw(map[string]any{"server": tc.server, "tool": tc.tool, "arguments": args}))
		if tc.allowed && (err != nil || result != string(cloudHarnessRaw(args))) || !tc.allowed && (err != geminiHostUnavailable || result != "") {
			t.Fatalf("wrong Plan boundary for %s.%s: %q %v", tc.server, tc.tool, result, err)
		}
	}
	if !slices.Equal(calls, []string{"message_user.request_user_input_async", ".request_user_input_async", ".update_plan"}) || offers[2].Tools[0].Name != send.Name {
		t.Fatalf("wrong dispatch or mutated offers: %v", calls)
	}
}

func TestGeminiRegistrationWaitsForNativeOffers(t *testing.T) {
	for _, tc := range []struct {
		name string
		want error
	}{{"slow", nil}, {"timeout", context.DeadlineExceeded}, {"cancel", context.Canceled}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				if tc.want == context.Canceled {
					time.AfterFunc(time.Second, cancel)
				}
				wait := 15 * time.Second
				if tc.want == nil {
					wait = 5 * time.Second
				}
				n := geminiNative{task: new(geminiDisplayTask), search: func(ctx context.Context, _ string) ([]geminiOffer, error) {
					select {
					case <-ctx.Done():
						return nil, ctx.Err()
					case <-time.After(wait):
						return []geminiOffer{{Type: "namespace", Name: "codex_app", Tools: []geminiOffer{{Type: "function", Name: "send_message_to_thread", Parameters: cloudHarnessRaw(map[string]string{"type": "object"})}}}}, nil
					}
				}}
				got, err := n.hostTools(ctx, nil)
				if !errors.Is(err, tc.want) || (tc.want != nil && len(got) != 0) || (tc.want == nil && (len(got) == 0 || got[0].Name != "send_message_to_thread")) {
					t.Fatalf("early or late registration: %d tools, %v", len(got), err)
				}
			})
		})
	}
}

func TestGeminiToolPermissionLifetime(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var req antigravity.Request
	stop, err := geminiTools(ctx, &req, []antigravity.Tool{{Name: "example", InputSchema: map[string]any{"type": "object"}, Call: func(context.Context, json.RawMessage) (string, error) { return "ready", nil }}})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	grant := antigravity.Permission{Kind: "execute", RawInput: `{"ServerName":"cq","ToolName":"example"}`}
	if !req.Permission(t.Context(), grant) {
		t.Fatal("registered operation blocked")
	}
	for _, p := range []antigravity.Permission{
		{Kind: "other", RawInput: grant.RawInput},
		{Kind: "execute", RawInput: "{}"},
		{Kind: "execute", RawInput: `{"ServerName":"foreign","ServerName":"cq","ToolName":"example"}`},
		{Kind: "execute", RawInput: `{"ServerName":"foreign","serverName":"cq","ToolName":"example"}`},
		{Kind: "execute", RawInput: `{"server_name":"cq","tool-name":"example"}`},
	} {
		if req.Permission(t.Context(), p) {
			t.Error("granted ambiguous permission")
		}
	}
	cancel()
	if req.Permission(t.Context(), grant) {
		t.Error("granted permission for cancelled turn")
	}
}
