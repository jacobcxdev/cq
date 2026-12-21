package codexdesktop

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestGeminiEnvironmentSelection(t *testing.T) {
	root := t.TempDir()
	cwd := filepath.Join(root, "sub")
	source := filepath.Join(root, "AGENTS.md")
	local := map[string]any{"environmentId": "local", "cwd": cwd, "runtimeWorkspaceRoots": []string{root}}
	result := cloudHarnessObject(cloudHarnessRaw(map[string]any{
		"cwd": root, "runtimeWorkspaceRoots": []string{cwd}, "instructionSources": []string{source},
		"sandbox": map[string]string{"type": "readOnly"}, "thread": map[string]any{"environments": []any{local}},
	}))
	s := geminiNativeScope(result)
	if s.cwd != cwd || string(s.roots) != string(cloudHarnessRaw([]string{root})) || s.environmentID != "local" || !s.directReads() || !slices.Equal(s.instructionSources, []string{source}) {
		t.Fatal("opening ignored the selected native project or loaded instructions")
	}
	if next := s.updated(cloudMessage{"environments": json.RawMessage("null")}); next.cwd != cwd || !slices.Equal(next.instructionSources, s.instructionSources) {
		t.Fatal("null reset the sticky selection")
	}
	if next := s.updated(cloudMessage{"cwd": cloudHarnessRaw(root)}); next.cwd != root || next.instructionSources != nil {
		t.Fatal("changed cwd kept stale instructions")
	}
	for _, selections := range []any{
		[]any{}, []any{local, local}, []any{map[string]any{"environmentId": "remote", "cwd": cwd}},
		[]any{map[string]any{"environmentId": "local"}}, "invalid",
	} {
		blocked := s.updated(cloudMessage{"environments": cloudHarnessRaw(selections), "cwd": cloudHarnessRaw(cwd)})
		blocked = blocked.updated(cloudMessage{"cwd": result["cwd"], "runtimeWorkspaceRoots": result["runtimeWorkspaceRoots"]})
		if blocked.cwd != "" || blocked.roots != nil || blocked.instructionSources != nil || blocked.directReads() || blocked.environmentID != "" {
			t.Fatal("unselected or ambiguous environment inherited a local project")
		}
		next := blocked.updated(cloudMessage{"environments": cloudHarnessRaw([]any{map[string]any{"environmentId": "local", "cwd": cwd}})})
		if next.cwd != cwd || string(next.roots) != string(cloudHarnessRaw([]string{cwd})) || !next.directReads() || next.instructionSources != nil {
			t.Fatal("reselection did not default to the new local project")
		}
	}
}

func TestGeminiEnvironmentRevokedBeforeTurnAck(t *testing.T) {
	g := testGemini(t)
	b := &cloudBridge{ctx: t.Context()}
	if _, _, err := geminiPrepare(t, g, b, `{"id":1,"method":"thread/start","params":{"model":"cq-agy-gemini-4-neon"}}`); err != nil {
		t.Fatal(err)
	}
	cwd := t.TempDir()
	env := []any{map[string]any{"environmentId": "local", "cwd": cwd}}
	g.observe(cloudHarnessRaw(map[string]any{"id": 1, "result": map[string]any{
		"modelProvider": "cq-antigravity", "cwd": cwd, "sandbox": map[string]string{"type": "workspaceWrite"},
		"thread": map[string]any{"id": "T", "environments": env},
	}}))
	if !g.threads["T"].scope.directReads() {
		t.Fatal("initial project unavailable")
	}
	if _, _, err := geminiPrepare(t, g, b, `{"id":2,"method":"turn/start","params":{"threadId":"T","input":[{"type":"text","text":"probe"}]}}`); err != nil {
		t.Fatal(err)
	}
	g.observe([]byte(`{"method":"thread/settings/updated","params":{"threadId":"T","threadSettings":{"environments":[]}}}`))
	g.observe([]byte(`{"id":2,"result":{"turn":{"id":"U"}}}`))
	if s := g.threads["T"].scope; s.directReads() || s.cwd != "" || s.environmentID != "" {
		t.Fatal("stale turn acknowledgement restored project access")
	}
}

func TestGeminiNativeShell(t *testing.T) {
	b := &cloudBridge{ctx: t.Context()}
	h := &cloudHarness{b: b, calls: make(map[string]chan cloudMessage), prefix: "cq-harness/shell/"}
	b.harness = h
	calls := 0
	b.local = &cloudLocal{input: cloudTestWriter{write: func(raw []byte) (int, error) {
		msg := cloudHarnessObject(raw)
		if msg.method() != "environment/info" || string(msg["params"]) != `{"environmentId":"local"}` {
			t.Error("unexpected lookup or extra fields sent")
		}
		calls++
		reply := cloudMessage{"id": msg["id"]}
		switch calls {
		case 1, 2:
			name := []string{"powershell", "bogus-private-path"}[calls-1]
			reply["result"] = cloudHarnessRaw(map[string]any{"cwd": "file:///other", "shell": map[string]string{"name": name, "path": "private-path"}})
		case 3:
			reply["error"] = json.RawMessage(`{"code":-32601,"message":"unsupported"}`)
		default:
			return len(raw), nil
		}
		h.observe(cloudHarnessRaw(reply))
		return len(raw), nil
	}}}
	turn := geminiTurn{b: b}
	for _, id := range []string{"", "remote"} {
		if turn.nativeShell(t.Context(), geminiScope{environmentID: id}) != "unknown" || calls != 0 {
			t.Fatal("guessed a shell or queried an unselected environment")
		}
	}
	s := geminiScope{environmentID: "local"}
	for _, want := range []string{"powershell", "unknown", "unknown"} {
		if got := turn.nativeShell(t.Context(), s); got != want {
			t.Fatal("unexpected or leaked shell")
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	if turn.nativeShell(ctx, s) != "unknown" || len(h.calls) != 0 {
		t.Fatal("lookup timeout left a pending request or shell")
	}
}
