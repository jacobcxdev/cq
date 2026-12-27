package codexdesktop

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/jacobcxdev/cq/internal/antigravity"
	"github.com/jacobcxdev/cq/internal/harness"
	"github.com/jacobcxdev/cq/internal/httputil"
)

// Use the bundled app-server's remote client protocol. Only the synthetic
// phone requests a catalogue or submits a turn. Both upstreams are loopback.
func TestGeminiInstalledGateway(t *testing.T) {
	exe := os.Getenv("CQ_DOTS_HARNESS_INSTALLED_CODEX")
	if !filepath.IsAbs(exe) {
		t.Skip("set CQ_DOTS_HARNESS_INSTALLED_CODEX")
	}
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	privateWindowsDotsTestAnchor(t, home)
	auth := catalogueTestDocument("gateway-fixture", time.Now().Add(time.Hour).Unix())
	auth["auth_mode"] = "chatgpt"
	auth["last_refresh"] = time.Now().UTC().Format(time.RFC3339)
	catalogueTestWrite(t, filepath.Join(home, "auth.json"), auth)
	// As in the Desktop picker, include native and routed providers as well
	// as the appended Antigravity entries.
	names := []string{geminiAstra, "glm-5.4", "grok-4.7"}
	var records []any
	for i := range 36 {
		name := fmt.Sprintf("fixture-%02d", i)
		if i < len(names) {
			name = names[i]
		}
		record := (&geminiEntry{Slug: name, Name: name, Default: "medium", Efforts: []string{"low", "medium", "high", "xhigh"}}).native()
		if i == 0 {
			record["available_access_programs"] = map[string]any{"cyber": []string{"standard", "daybreak_blue"}, "daybreak_availability": "available"}
		}
		record["description"] = "Synthetic native model"
		records = append(records, record)
	}
	catalog := filepath.Join(home, "native-models.json")
	catalogueTestWrite(t, catalog, map[string]any{"models": records})
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(fmt.Sprintf("model_catalog_json = %q\n", catalog)), 0600); err != nil {
		t.Fatal(err)
	}

	t.Run("goal", func(t *testing.T) {
		g := testGemini(t)
		g.root = filepath.Join(home, "agent")
		g.models = mobileModels
		seen := make(chan antigravity.Request, 1)
		release := make(chan struct{})
		g.run = func(ctx context.Context, _ string, req antigravity.Request, emit func(string) error) (string, error) {
			seen <- req
			select {
			case <-release:
				return "mobile-goal", emit("goal received")
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		mobile, stop := installedGeminiGateway(t, exe, home, g)
		defer stop()
		mobile.call("model/list", map[string]any{})
		start := mobile.call("thread/start", map[string]any{"model": mobileNeon, "cwd": home, "permissions": ":read-only", "approvalPolicy": "never"})
		id := cloudThreadID(cloudHarnessRaw(start))
		mobile.call("thread/goal/set", map[string]any{"threadId": id, "objective": "mobile-goal-42", "origin": "user"})
		select {
		case req := <-seen:
			if strings.Count(req.Prompt, "mobile-goal-42") != 1 || req.Orchestrator.Planner != "gemini-4-neon-xhigh" {
				t.Error("wrong remote goal or planner")
			}
		case <-time.After(15 * time.Second):
			t.Fatal("remote goal did not reach Orchestrator")
		}
		mobile.call("thread/goal/set", map[string]any{"threadId": id, "status": "paused", "origin": "user"})
		close(release)
		mobile.turnCompleted(id)
	})
	t.Run("daybreak", func(t *testing.T) {
		g := testGemini(t)
		g.root = filepath.Join(home, "agent")
		g.models = mobileModels
		mobile, stop := installedGeminiGateway(t, exe, home, g)
		defer stop()
		list := mobile.call("model/list", map[string]any{})
		alias := "cq-daybreak-blue-" + geminiAstra
		if !strings.Contains(string(list["data"]), alias) {
			t.Fatal("missing Daybreak alias")
		}
		started := mobile.call("thread/start", map[string]any{"model": alias, "cwd": home, "permissions": ":read-only", "approvalPolicy": "never"})
		id := cloudThreadID(cloudHarnessRaw(started))
		if id == "" || cloudHarnessString(started, "model") != alias {
			t.Fatal("missing selected alias")
		}
		for i, model := range []string{"", geminiAstra, alias, alias, alias, geminiAstra, alias} {
			if i == 1 {
				// A rejected change cannot clear a stored Daybreak toggle.
				rid, reply := mobile.register()
				mobile.send(map[string]any{"id": rid, "method": "thread/settings/update", "params": map[string]any{"threadId": id, "model": geminiAstra, "effort": 42}})
				select {
				case resp := <-reply:
					if resp["error"] == nil {
						t.Fatal("expected invalid effort rejection")
					}
				case <-time.After(5 * time.Second):
					t.Fatal("no response to invalid effort")
				}
				read := mobile.call("thread/read", map[string]any{"threadId": id, "includeTurns": false})
				if string(cloudHarnessObject(read["thread"])["daybreakEnabled"]) != "true" {
					t.Fatal("rejected selection cleared Daybreak")
				}
			}
			if i == 3 {
				mobile.call("thread/metadata/update", map[string]any{"threadId": id, "daybreakEnabled": false})
				stop()
				g = testGemini(t)
				g.root = filepath.Join(home, "agent")
				g.models = mobileModels
				mobile, stop = installedGeminiGateway(t, exe, home, g)
				defer stop()
				// A reconnect can replay a cached selection before model/list.
				resumed := mobile.call("thread/resume", map[string]any{"threadId": id, "model": alias})
				if cloudHarnessString(resumed, "model") != alias {
					t.Fatalf("lost alias on cold resume: %s %s", resumed["model"], cloudHarnessObject(resumed["thread"])["daybreakEnabled"])
				}
			}
			if i == 4 {
				stop()
				mobile, stop = installedGeminiGateway(t, exe, home, nil)
				defer stop()
				mobile.call("model/list", map[string]any{})
				mobile.call("thread/resume", map[string]any{"threadId": id})
				if mobile.chunkedReplies.Load() == 0 {
					t.Fatal("expected segmented Daybreak resume")
				}
			}
			if i >= 5 {
				mobile.call("thread/settings/update", map[string]any{"threadId": id, "model": model, "effort": "low"})
			}
			params := map[string]any{"threadId": id, "input": []map[string]string{{"type": "text", "text": "daybreak-probe-" + fmt.Sprint(i)}}}
			if i == 1 || i == 2 {
				params["model"] = model
			}
			mobile.call("turn/start", params)
			mobile.turnCompleted(id)
			read := mobile.call("thread/read", map[string]any{"threadId": id, "includeTurns": false})
			if string(cloudHarnessObject(read["thread"])["daybreakEnabled"]) != fmt.Sprint(model != geminiAstra) {
				t.Fatalf("wrong toggle after %q", model)
			}
		}
	})
	run := func(t *testing.T, step, id string) string {
		t.Helper()
		g := testGemini(t)
		g.root = filepath.Join(home, "agent")
		g.models = mobileModels
		seen := make(chan antigravity.Request, 2)
		g.run = func(c context.Context, _ string, req antigravity.Request, emit func(string) error) (string, error) {
			seen <- req
			if step == "fresh" && strings.HasSuffix(req.Prompt, "unfinished-request") {
				<-c.Done()
				return "", c.Err()
			}
			reply := "mobile-reply-" + step
			if step == "fresh" {
				// Force native segmentation of both turn/completed and the
				// subsequent thread/resume. The next request must not be busy.
				reply += strings.Repeat("x", 180*1024)
			}
			return "mobile-session", emit(reply)
		}
		mobile, stop := installedGeminiGateway(t, exe, home, g)
		defer stop()
		list := mobile.call("model/list", map[string]any{})
		var rows []struct {
			Model                     string
			SupportedReasoningEfforts []struct{ ReasoningEffort string }
		}
		if err := json.Unmarshal(list["data"], &rows); err != nil {
			t.Fatal(err)
		}
		t.Logf("%s picker rows=%d bytes=%d chunks=%d", step, len(rows), len(list["data"]), mobile.chunks.Load())
		for slug, effort := range map[string]string{
			mobileNeon: "xhigh", "cq-agy-gemini-pro-orchestrator": "medium", "cq-agy-gemini-pro-orchestrator-opus": "high",
			"cq-agy-gemini-4-neon": "xhigh", "glm-5.4": "medium", "grok-4.7": "medium",
		} {
			matches := 0
			for _, row := range rows {
				if row.Model != slug {
					continue
				}
				for _, level := range row.SupportedReasoningEfforts {
					if level.ReasoningEffort == effort {
						matches++
					}
				}
			}
			if matches != 1 {
				t.Errorf("expected one remote picker entry for %s with effort %s", slug, effort)
			}
		}
		if step == "resume" {
			before := mobile.chunkedReplies.Load()
			mobile.call("thread/resume", map[string]any{"threadId": id})
			if mobile.chunkedReplies.Load() == before {
				t.Error("expected a chunked cold resume")
			}
		} else {
			model := mobileNeon
			if step == "switch" {
				model = geminiAstra
			}
			started := mobile.call("thread/start", map[string]any{"model": model, "cwd": home, "permissions": ":read-only", "approvalPolicy": "never"})
			id = cloudThreadID(cloudHarnessRaw(started))
			if id == "" {
				t.Fatal("missing remote thread")
			}
		}
		task := func(text string) map[string]any {
			return map[string]any{"threadId": id, "input": []map[string]string{{"type": "text", "text": text}}}
		}
		start := task("mobile-request-" + step)
		switch step {
		case "fresh":
			start["model"], start["effort"] = mobileNeon, "xhigh"
		case "resume":
			start["input"] = []any{}
			start["turnTrigger"] = "resume_interrupted_task"
		case "switch":
			mobile.call("turn/start", task("before-switch"))
			mobile.turnCompleted(id)
			mobile.call("thread/settings/update", map[string]any{"threadId": id, "model": mobileNeon, "effort": "xhigh"})
		}
		mobile.call("turn/start", start)
		mobile.turnCompleted(id)
		if len(seen) != 1 {
			t.Fatalf("remote turn reached Antigravity %d times", len(seen))
		}
		req := <-seen
		if req.Orchestrator.Planner != "gemini-4-neon-xhigh" || req.Orchestrator.Executor != "gemini-4-hydrogen-high" {
			t.Fatal("changed remote planner or executor")
		}
		if step == "resume" {
			if req.SessionID != "mobile-session" || strings.Count(req.Prompt, "unfinished-request") != 1 || strings.Contains(req.Prompt, "mobile-request-fresh") {
				t.Fatal("lost ACP session or replayed wrong task")
			}
		} else if req.SessionID != "" || !strings.Contains(req.Prompt, "mobile-request-"+step) {
			t.Fatal("wrong remote assignment")
		}
		if step == "switch" && (!strings.Contains(req.Prompt, "before-switch") || !strings.Contains(req.Prompt, "native-reply")) {
			t.Error("remote switch lost native history")
		}
		history := mobile.call("thread/read", map[string]any{"threadId": id, "includeTurns": true})
		if !strings.Contains(string(history["thread"]), "mobile-reply-"+step) {
			t.Fatal("missing remote reply in native history")
		}
		if step == "switch" {
			mobile.call("thread/settings/update", map[string]any{"threadId": id, "model": geminiAstra, "effort": "high"})
			mobile.call("turn/start", task("after-switch"))
			mobile.turnCompleted(id)
			history = mobile.call("thread/read", map[string]any{"threadId": id, "includeTurns": true})
			if len(seen) != 0 || !strings.Contains(string(history["thread"]), "native-return") {
				t.Error("native switch back failed")
			}
		}
		if step == "fresh" {
			started := mobile.call("turn/start", task("unfinished-request"))
			select {
			case <-seen:
			case <-time.After(15 * time.Second):
				t.Fatal("missing interrupt target")
			}
			mobile.call("turn/interrupt", map[string]any{"threadId": id, "turnId": cloudHarnessString(cloudHarnessObject(started["turn"]), "id")})
			for {
				select {
				case ev := <-mobile.events:
					if ev.method() == "turn/completed" && cloudThreadID(ev["params"]) == id {
						if cloudHarnessString(cloudHarnessObject(cloudHarnessObject(ev["params"])["turn"]), "status") != "interrupted" {
							t.Fatal("remote interrupt failed")
						}
						return id
					}
				case <-time.After(15 * time.Second):
					t.Fatal("missing interrupted turn")
				}
			}
		}
		return id
	}
	t.Run("resume", func(t *testing.T) {
		id := run(t, "fresh", "")
		run(t, "resume", id)
	})
	t.Run("switch", func(t *testing.T) { run(t, "switch", "") })
}

func installedGeminiGateway(t *testing.T, exe, home string, g *geminiDesktop) (*installedGatewayBackend, func()) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	t.Cleanup(cancel)
	connected := make(chan *websocket.Conn, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/backend-api/wham/remote/control/server/enroll", "/backend-api/wham/remote/control/server/refresh":
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"server_id": "fixture-server", "environment_id": "fixture-environment", "remote_control_token": "fixture-token", "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)})
		case "/backend-api/wham/remote/control/server":
			conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
			if err != nil {
				t.Error(err)
				return
			}
			select {
			case connected <- conn:
			default:
				conn.Close()
				t.Error("unexpected second remote connection")
			}
		case "/responses":
			if r.Method != http.MethodPost {
				w.WriteHeader(http.StatusUpgradeRequired)
				return
			}
			data, err := httputil.ReadBody(r.Body)
			if strings.Contains(string(data), "daybreak-probe-") {
				req := cloudHarnessObject(data)
				program := cloudHarnessString(cloudHarnessObject(req["access_programs"]), "cyber")
				want := "daybreak_blue"
				idx := strings.LastIndex(string(data), "daybreak-probe-")
				if n := data[idx+len("daybreak-probe-")]; n == '1' || n == '5' {
					want = "standard"
				}
				if cloudHarnessString(req, "model") != geminiAstra || program != want {
					t.Errorf("wire model=%s program=%s want %s", cloudHarnessString(req, "model"), program, want)
				}
				if data[idx+len("daybreak-probe-")] == '3' {
					switchReply(w, strings.Repeat("y", 180*1024))
				} else {
					switchReply(w, "native-reply")
				}
				return
			}
			if err != nil || cloudHarnessString(cloudHarnessObject(data), "model") != geminiAstra || !strings.Contains(string(data), "before-switch") {
				t.Error("remote Gemini request reached the native provider")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if strings.Contains(string(data), "after-switch") {
				if !strings.Contains(string(data), "mobile-reply-switch") {
					t.Error("switch back lost Orchestrator reply")
				}
				switchReply(w, "native-return")
			} else {
				if strings.Contains(string(data), "mobile-request-") {
					t.Error("unexpected Gemini prompt on native route")
				}
				switchReply(w, "native-reply")
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)
	env := []string{"HOME=" + home, "CODEX_HOME=" + home, "USERPROFILE=" + home, "TEMP=" + home, "TMP=" + home, "PATH=/usr/bin:/bin", "GIT_ALLOW_PROTOCOL=file", "CI=1", "NO_PROXY=127.0.0.1", "OPENAI_BASE_URL=" + upstream.URL}
	bridge := &cloudBridge{ctx: ctx, cfg: &Settings{}, output: io.Discard, deps: cloudStdioDependencies{gemini: g, environment: env, readHarnessPolicy: func() (harness.Policy, error) { return harness.Policy{}, nil }}}
	bridge.harness = newCloudHarness(bridge)
	gateway := newCloudHarnessGateway(bridge.harness)
	bridge.harness.gateway = gateway
	gateway.origin = upstream.URL
	route := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/backend-api/wham/remote/control/server" {
			gateway.serveHTTP(w, r)
			return
		}
		upstream.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(route.Close)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := "ws://" + listener.Addr().String()
	listener.Close()
	cmd := exec.CommandContext(ctx, exe, "app-server", "--listen", address,
		"-c", `cli_auth_credentials_store="file"`, "-c", "features.memories=false", "-c", "analytics.enabled=false", "-c", "features.apps=false",
		"-c", "features.enable_request_compression=false", "-c", `openai_base_url="`+upstream.URL+`"`, "-c", `chatgpt_base_url="`+route.URL+`/backend-api"`)
	cmd.Dir, cmd.Env = home, env
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stop := sync.OnceFunc(func() { cancel(); cmd.Wait(); bridge.workers.Wait() })
	t.Cleanup(stop)
	var ws *websocket.Conn
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		ws, _, err = websocket.DefaultDialer.DialContext(ctx, address, nil)
		if err == nil {
			break
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.Close() })
	local := newInstalledGatewayDirect(t, bridge.harness, ws)
	init := func(name string) map[string]any {
		return map[string]any{"clientInfo": map[string]string{"name": name, "version": "1"}, "capabilities": map[string]bool{"experimentalApi": true}}
	}
	local.call("initialize", init("desktop-fixture"))
	local.send(map[string]any{"method": "initialized"})
	local.call("remoteControl/enable", map[string]any{"ephemeral": true})
	select {
	case conn := <-connected:
		t.Cleanup(func() { conn.Close() })
		mobile := newInstalledGatewayBackend(t, conn, json.NewEncoder(io.Discard))
		mobile.call("initialize", init("mobile-fixture"))
		mobile.send(map[string]any{"method": "initialized"})
		return mobile, stop
	case <-time.After(15 * time.Second):
		t.Fatal("installed Codex did not connect to the local gateway")
		return nil, nil
	}
}
