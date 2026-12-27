package antigravity

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNativeArtifactHooks(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	const session = "synthetic-session"
	root := filepath.Join(home, ".gemini", "antigravity-cli", "brain", session)
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "walkthrough.md")
	const planner = "gemini-4-neon-xhigh"
	var got []Activity
	h := orchestratorState{req: Request{Orchestrator: OrchestratorVariant{Planner: planner, Executor: hydrogenHigh}, OnActivity: func(a Activity) { got = append(got, a) }}}
	endpoint, closeServer, err := serveTurn(t.Context(), h.handler)
	if err != nil {
		t.Fatal(err)
	}
	defer closeServer()
	h.handle(t.Context(), roleEvent{Event: "PreInvocation", Session: session, Model: planner})
	invoke := func(mode, event, tool, target, failure string) string {
		t.Helper()
		input, _ := json.Marshal(fields{"hookEventName": event, "conversationId": session, "artifactDirectoryPath": root, "modelName": planner, "error": failure, "toolCall": fields{"name": tool, "args": fields{"Path": target, "Content": "private-body-marker", "ArtifactMetadata": fields{"UserFacing": true}}}})
		var out bytes.Buffer
		if !RunOrchestratorHook([]string{hookCommand, mode}, bytes.NewReader(input), &out) {
			t.Fatal("hook not handled")
		}
		var v struct {
			Decision  string
			Reason    string
			Overwrite struct{ Path string }
		}
		if json.Unmarshal(out.Bytes(), &v) != nil || strings.Contains(out.String(), "private-body-marker") {
			t.Fatal("bad hook response")
		}
		if v.Decision == "auto_approve" && v.Overwrite.Path != path {
			t.Fatal("unexpected artefact destination")
		}
		if v.Decision == "deny" && (!strings.Contains(v.Reason, "relative") || !strings.Contains(v.Reason, "ArtifactMetadata")) {
			t.Fatal("denial did not explain the native artefact destination")
		}
		return v.Decision
	}
	for _, mode := range []string{"artifact", endpoint} {
		if invoke(mode, "PreToolUse", "write_file", path, "") != "auto_approve" || invoke(mode, "PreToolUse", "write_file", "walkthrough.md", "") != "auto_approve" {
			t.Fatal("own artefact blocked")
		}
		for _, other := range []string{"../sibling.md", filepath.Join(home, "project.md"), filepath.Join(root, "..", "sibling", "x.md"), filepath.Join(root, ".system_generated", "logs", "transcript.jsonl"), filepath.Join(root, "walkthrough.md.metadata.json")} {
			if invoke(mode, "PreToolUse", "write_file", other, "") != "deny" {
				t.Fatal("accepted non-artefact")
			}
		}
	}
	invoke(endpoint, "PostToolUse", "write_file", path, "")
	if len(got) != 0 {
		t.Fatal("announced missing file")
	}
	for name, body := range map[string]string{path: "test", path + ".metadata.json": `{"userFacing":true}`} {
		if err := os.WriteFile(name, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	invoke(endpoint, "PostToolUse", "write_file", path, "error")
	if len(got) != 0 {
		t.Fatal("announced failed operation")
	}
	invoke(endpoint, "PostToolUse", "write_file", path, "")
	if len(got) != 1 || got[0].Kind != "artifact" || got[0].ID != path {
		t.Fatalf("missing completion: %v", got)
	}
	c := client{ctx: context.Background(), id: session, onActivity: func(a Activity) { got = append(got, a) }, onTool: func(ToolUpdate) {}}
	c.prompting.Store(true)
	var m message
	m.Method = "session/update"
	m.Params.SessionID = session
	u := &m.Params.Update
	u.ToolCallID = "call"
	u.SessionUpdate = "tool_call"
	u.Kind = "edit"
	u.Status = "in_progress"
	u.RawInput, _ = json.Marshal(fields{"Path": path, "ArtifactMetadata": `{"UserFacing":true}`})
	if err := c.receive(m); err != nil {
		t.Fatal(err)
	}
	u.SessionUpdate = "tool_call_update"
	u.Status = "completed"
	u.RawInput = nil
	if err := c.receive(m); err != nil || len(got) != 2 || got[1].ID != path {
		t.Fatalf("ACP did not deliver artefact: %v %v", got, err)
	}
}

func TestArtifactLinkedHome(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Symlink(t.TempDir(), home); err != nil {
		t.Fatal(err)
	}
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	const session = "synthetic-session"
	root := filepath.Join(home, ".gemini", "antigravity-cli", "brain", session)
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	target := func(name string) string {
		data, err := json.Marshal(fields{"Path": name, "ArtifactMetadata": fields{"UserFacing": true}})
		if err != nil {
			t.Fatal(err)
		}
		return artifactPath(session, root, data)
	}
	if target("plan.md") != filepath.Join(root, "plan.md") {
		t.Fatal("blocked artefact under linked home")
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(root, "redirect")); err != nil {
		t.Fatal(err)
	}
	if target("redirect/plan.md") != "" {
		t.Fatal("followed link inside artefact directory")
	}
}
