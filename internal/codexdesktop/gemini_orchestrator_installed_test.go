package codexdesktop

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	prng "math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/antigravity"
)

// Run with an isolated Codex home, the installed app server and real agy.
// The selected planner must hand a real project edit to the executor.
func TestDesktopOrchestratorInstalled(t *testing.T) {
	filter := os.Getenv("CQ_TEST_DESKTOP_ORCHESTRATOR")
	if filter == "" {
		t.Skip("set CQ_TEST_DESKTOP_ORCHESTRATOR to an exact planner ID or all for live inference")
	}
	exe := os.Getenv("CQ_DOTS_HARNESS_INSTALLED_CODEX")
	if !filepath.IsAbs(exe) {
		t.Fatal("set CQ_DOTS_HARNESS_INSTALLED_CODEX")
	}
	matched := false
	for _, family := range []struct {
		slug, id string
		levels   []string
	}{
		{"-neon", "gemini-4-neon", []string{"low", "medium", "high", "xhigh"}},
		{"", "gemini-4-carbon", []string{"low", "medium", "high"}},
		{"-opus", "claude-opus-5-5", []string{"low", "medium", "high"}},
	} {
		for _, level := range family.levels {
			planner := family.id + "-" + level
			if filter != "all" && filter != planner {
				continue
			}
			matched = true
			t.Run(planner, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
				defer cancel()
				blocked := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if strings.Contains(r.URL.Path, "responses") {
						t.Error("unexpected OpenAI request")
					}
					http.NotFound(w, r)
				}))
				defer blocked.Close()
				dir, err := filepath.EvalSymlinks(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				home, cwd := geminiCommandHome(t), filepath.Join(dir, "project")
				if err := os.Mkdir(cwd, 0700); err != nil {
					t.Fatal(err)
				}
				nonce := rand.Text()
				target := filepath.Join(cwd, "invoice.txt")
				if err := os.WriteFile(target, []byte(nonce+"\ncount=15\n"), 0600); err != nil {
					t.Fatal(err)
				}
				g := newGeminiDesktop()
				if g == nil {
					t.Fatal("missing Antigravity")
				}
				rpc, finish := geminiInstalledBridgeWithAgent(t, ctx, home, exe, blocked.URL, g)
				defer finish()
				model := geminiPrefix + "gemini-pro-orchestrator" + family.slug
				var list struct {
					Data []struct {
						Model                     string
						InputModalities           []string
						SupportedReasoningEfforts []struct{ ReasoningEffort string }
					}
				}
				if json.Unmarshal(rpc.call("model/list", map[string]any{}), &list) != nil {
					t.Fatal("bad model list")
				}
				found := false
				for _, m := range list.Data {
					if m.Model == model {
						if !slices.Contains(m.InputModalities, "image") {
							t.Fatalf("%s missing image modality: %v", model, m.InputModalities)
						}
						for _, effort := range m.SupportedReasoningEfforts {
							found = found || effort.ReasoningEffort == level
						}
					}
				}
				if !found {
					t.Fatalf("%s %s unavailable", model, level)
				}
				accepted := rpc.call("thread/start", map[string]any{"model": model, "cwd": cwd, "sandbox": "workspace-write", "approvalPolicy": "never"})
				if cloudHarnessString(cloudHarnessObject(cloudHarnessObject(accepted)["sandbox"]), "type") != "workspaceWrite" {
					t.Fatal("installed client did not grant the requested workspace write access")
				}
				thread := cloudThreadID(accepted)
				if thread == "" {
					t.Fatal("missing thread")
				}

				attachment, key := orchestratorImageChallenge(t)
				prompt := "Read the attached PNG visually. It shows seven vertical bars in a random order. Encode them left to right as R=red, G=green, B=blue, Y=yellow, M=magenta, C=cyan, K=black. Delegate the following project edit to your executor. In invoice.txt increase the count by three. Keep the first line unchanged. Append a third line containing just the seven uppercase letters without spaces. Verify the saved file and return the first line, new count, and seven letters. If the image is missing, report NO_IMAGE instead of guessing."
				start := rpc.call("turn/start", map[string]any{"threadId": thread, "model": model, "effort": level, "input": []any{map[string]string{"type": "text", "text": prompt}, attachment}})
				turn := cloudHarnessString(cloudHarnessObject(cloudHarnessObject(start)["turn"]), "id")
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
							t.Fatal("Desktop turn failed")
						}
						break
					}
				}
				var proof struct {
					TurnID string
					antigravity.OrchestratorReceipt
				}
				data, err := os.ReadFile(filepath.Join(g.threadDir(thread), "orchestrator.json"))
				if err != nil || json.Unmarshal(data, &proof) != nil || turn == "" || proof.TurnID != turn || proof.Planner != planner || proof.Executor != "gemini-4-hydrogen-high" || proof.PlannerCalls == 0 || proof.ExecutorCalls == 0 {
					t.Fatalf("missing or mismatched role proof: %v %+v", err, proof)
				}
				t.Logf("verified planner %s x%d, executor %s x%d", proof.Planner, proof.PlannerCalls, proof.Executor, proof.ExecutorCalls)
				t.Logf("random visual key %s, attachment %s", key, attachment["type"])
				saved, err := os.ReadFile(target)
				if err != nil || strings.TrimSpace(strings.ReplaceAll(string(saved), "\r\n", "\n")) != nonce+"\ncount=18\n"+key || !strings.Contains(output.String(), key) || !strings.Contains(output.String(), nonce) || !strings.Contains(output.String(), "18") {
					t.Fatal("saved edit, visual key or returned marker mismatched")
				}
			})
		}
	}
	if !matched {
		t.Fatal("unknown planner")
	}
}

// Only the PNG encodes the order. Both the executor's edit and the final
// response must match it, independently of the role receipts.
func orchestratorImageChallenge(t *testing.T) (map[string]string, string) {
	t.Helper()
	bars := []color.RGBA{{255, 0, 0, 255}, {0, 255, 0, 255}, {0, 0, 255, 255}, {255, 255, 0, 255}, {255, 0, 255, 255}, {0, 255, 255, 255}, {0, 0, 0, 255}}
	pic := image.NewRGBA(image.Rect(0, 0, 700, 200))
	var key strings.Builder
	for i, j := range prng.Perm(len(bars)) {
		key.WriteByte("RGBYMCK"[j])
		draw.Draw(pic, image.Rect(100*i, 0, 100*(i+1), 200), image.NewUniform(bars[j]), image.Point{}, draw.Src)
	}
	var b bytes.Buffer
	if err := png.Encode(&b, pic); err != nil {
		t.Fatal(err)
	}
	return map[string]string{"type": "image", "url": "data:image/png;base64," + base64.StdEncoding.EncodeToString(b.Bytes())}, key.String()
}
