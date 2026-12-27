package codexdesktop

import (
	"context"
	"crypto/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Exercise real native artefact creation and the bundled client's saved output.
// Opt in separately because each case makes a live Antigravity request.
func TestGeminiInstalledNativeArtifacts(t *testing.T) {
	filter := os.Getenv("CQ_TEST_GEMINI_ARTIFACTS")
	if filter == "" {
		t.Skip("select helium, neon or all for live artefact creation")
	}
	for _, tc := range []struct{ name, slug, effort string }{
		{"helium", "gemini-helium", "low"},
		{"neon", "gemini-pro-orchestrator-neon", "xhigh"},
	} {
		if filter != "all" && filter != tc.name {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
			defer cancel()
			home, cwd := geminiCommandHome(t), t.TempDir()
			g := newGeminiDesktop()
			if g == nil {
				t.Fatal("missing Antigravity")
			}
			rpc, finish := geminiInstalledBridgeWithAgent(t, ctx, home, os.Getenv("CQ_DOTS_HARNESS_INSTALLED_CODEX"), "http://127.0.0.1:1", g)
			defer finish()
			model := geminiPrefix + tc.slug
			if !strings.Contains(string(rpc.call("model/list", map[string]any{})), model) {
				t.Fatal("model missing")
			}
			thread := cloudThreadID(rpc.call("thread/start", map[string]any{"model": model, "cwd": cwd, "sandbox": "workspace-write", "approvalPolicy": "never"}))
			marker := rand.Text()
			prompt := "Create a native Antigravity walkthrough.md artefact in your conversation's artefact directory. Mark it user-facing with ArtifactMetadata. Include a heading 'Desktop walkthrough' and the verification code " + marker + ". Leave project files untouched. Reply briefly once saved."
			rpc.call("turn/start", map[string]any{"threadId": thread, "model": model, "effort": tc.effort, "input": []map[string]string{{"type": "text", "text": prompt}}})
			var output strings.Builder
			for {
				msg := rpc.next()
				if cloudThreadID(msg.Params) != thread {
					continue
				}
				if msg.Method == "item/agentMessage/delta" {
					output.WriteString(cloudHarnessString(cloudHarnessObject(msg.Params), "delta"))
				}
				if msg.Method == "turn/completed" {
					if cloudHarnessString(cloudHarnessObject(cloudHarnessObject(msg.Params)["turn"]), "status") != "completed" {
						t.Fatal("turn failed")
					}
					break
				}
			}
			session, err := g.session(thread)
			if err != nil || session == "" {
				t.Fatal("missing session")
			}
			user, err := os.UserHomeDir()
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(user, ".gemini", "antigravity-cli", "brain", session, "walkthrough.md")
			body, err := os.ReadFile(path)
			if err != nil || !strings.Contains(string(body), marker) {
				t.Fatalf("missing saved marker: %v", err)
			}
			ref := ":codex-file-citation{path=\"" + filepath.ToSlash(path) + "\" purpose=\"output\"}"
			if strings.Count(output.String(), ref) != 1 {
				t.Fatal("expected one native output citation in live response")
			}
			read := rpc.call("thread/read", map[string]any{"threadId": thread, "includeTurns": true})
			if !strings.Contains(string(read), strings.ReplaceAll(ref, `"`, `\"`)) {
				t.Fatal("missing persisted native output citation")
			}
			if files, err := os.ReadDir(cwd); err != nil || len(files) > 0 {
				t.Fatal("unexpected project changes")
			}
		})
	}
}
