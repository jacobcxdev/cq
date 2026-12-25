package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alecthomas/kong"
	"github.com/jacobcxdev/cq/internal/modelregistry"
	"github.com/jacobcxdev/cq/internal/proxy"
)

func TestZAIPeakHoldOptIn(t *testing.T) {
	var saved []byte
	var writes int
	var output bytes.Buffer
	deps := zaiPeakHoldDependencies{
		loadConfig: func(create bool) (*proxy.Config, error) {
			cfg := &proxy.Config{}
			if len(saved) == 0 && !create {
				return nil, os.ErrNotExist
			}
			if len(saved) == 0 {
				cfg.ZAIWindowPriming.Enabled = true
				return cfg, nil
			}
			return cfg, json.Unmarshal(saved, cfg)
		},
		saveConfig: func(cfg *proxy.Config) error {
			writes++
			data, err := json.Marshal(cfg)
			saved = data
			return err
		},
		output: &output, now: time.Now,
	}
	for _, tc := range []struct {
		command string
		want    string
		writes  int
	}{
		{"status", `{"enabled":false}`, 0},
		{"enable", `{"enabled":true}`, 1},
		{"status", `{"enabled":true}`, 1},
		{"disable", `{"enabled":false}`, 2},
		{"status", `{"enabled":false}`, 2},
	} {
		output.Reset()
		if err := runZAIPeakHoldCommand(tc.command, ZAIPeakHoldCmd{}, true, deps); err != nil {
			t.Fatal(err)
		}
		if got := output.String(); got != tc.want+"\n" || writes != tc.writes {
			t.Fatalf("%s returned %s with %d writes", tc.command, got, writes)
		}
		if len(saved) != 0 {
			var cfg proxy.Config
			if err := json.Unmarshal(saved, &cfg); err != nil || !cfg.ZAIWindowPriming.Enabled {
				t.Fatal("peak hold changed the separate window priming setting")
			}
		}
	}
}

func TestZAIPeakHoldCurrentCLI(t *testing.T) {
	for _, tc := range []struct {
		command string
		allowed bool
	}{{"disable", true}, {"status", false}, {"enable", false}} {
		var cli CLI
		parser, err := kong.New(&cli, cliKongOptions()...)
		if err != nil {
			t.Fatal(err)
		}
		ctx, err := parser.Parse([]string{"zai", "peak-hold", tc.command, "--current"})
		if (err == nil) != tc.allowed || (err == nil && (ctx.Command() != "zai peak-hold disable" || !cli.ZAI.PeakHold.Disable.Current)) {
			t.Fatalf("%s --current: %v", tc.command, err)
		}
	}
}

func TestZAIPeakHoldCurrentWindow(t *testing.T) {
	// Friday, expressed in another time zone. The cut-off is always UTC.
	now := time.Date(2026, 12, 11, 14, 0, 0, 0, time.FixedZone("local", 8*3600))
	end := now.Add(4 * time.Hour)
	data := []byte(`{"zai_peak_hold":true,"future":{"keep":true}}`)
	var output bytes.Buffer
	writes := 0
	deps := zaiPeakHoldDependencies{
		now:    func() time.Time { return now },
		output: &output,
		loadConfig: func(bool) (*proxy.Config, error) {
			cfg := new(proxy.Config)
			return cfg, json.Unmarshal(data, cfg)
		},
		saveConfig: func(cfg *proxy.Config) error {
			writes++
			var err error
			data, err = json.Marshal(cfg)
			return err
		},
	}
	run := func(action string, current bool, want string, count int) {
		t.Helper()
		output.Reset()
		var options ZAIPeakHoldCmd
		options.Disable.Current = current
		if err := runZAIPeakHoldCommand(action, options, true, deps); err != nil {
			t.Fatal(err)
		}
		if output.String() != want+"\n" || writes != count || !bytes.Contains(data, []byte(`"future":{"keep":true}`)) {
			t.Fatalf("%s current=%t at %s: %s, writes=%d, config=%s", action, current, now, output.String(), writes, data)
		}
	}
	const enabled = `{"enabled":true}`
	const disabled = `{"enabled":false}`
	const paused = `{"enabled":true,"disabled_until":"2026-12-11T10:00:00Z"}`
	run("disable", true, paused, 1)
	run("disable", true, paused, 1)
	run("status", false, paused, 1)
	run("enable", false, enabled, 2)
	run("disable", true, paused, 3)
	run("disable", false, disabled, 4)
	run("disable", true, disabled, 4)
	run("enable", false, enabled, 5)
	now = end.Add(-time.Nanosecond)
	run("disable", true, paused, 6)
	now = end
	run("status", false, enabled, 6)
	run("disable", true, enabled, 6)
	now = now.Add(22 * time.Hour) // Saturday
	run("disable", true, enabled, 6)
	now = now.Add(48 * time.Hour) // Monday
	run("status", false, enabled, 6)
	cfg, err := deps.loadConfig(false)
	if err != nil || !cfg.ZAIPeakHoldEnabledAt(now) {
		t.Fatal("previous exception affected next peak")
	}
}

func TestZAIPeakHoldCommandReleasesLiveRequest(t *testing.T) {
	f := newProxyConfigFixture(t)
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(55 * time.Hour) // Monday 07:00 UTC
		deps := zaiPeakHoldDependencies{now: time.Now, output: io.Discard, loadConfig: func(bool) (*proxy.Config, error) { return f.load() }, saveConfig: f.save}
		if err := runZAIPeakHoldCommand("enable", ZAIPeakHoldCmd{}, false, deps); err != nil {
			t.Fatal(err)
		}
		cfg, err := f.load()
		if err != nil {
			t.Fatal(err)
		}
		hold := proxy.NewZAIPeakHold(cfg)
		selector := proxy.NewPinnedClaudeSelector(nil, nil, "", nil)
		calls := 0
		s := &proxy.Server{
			Config: cfg, ZAIPeakHold: hold,
			Catalog:   modelregistry.NewCatalog(modelregistry.Snapshot{Entries: []modelregistry.Entry{{Provider: modelregistry.ProviderZAI, ID: "glm-5.3-flash", Source: modelregistry.SourceNative}}}),
			ZAIAPIKey: func() (string, error) { return "test", nil },
			ZAITransport: checkClientTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				w := httptest.NewRecorder()
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.WriteString(`{"id":"synthetic","output":[]}`)
				return w.Result(), nil
			}),
		}
		handler, err := s.RuntimeHandler()
		if err != nil {
			t.Fatal(err)
		}
		for i := 1; i <= 2; i++ {
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/responses", strings.NewReader(`{"model":"glm-5.3-flash","input":"test"}`))
			done := make(chan struct{})
			go func() { defer close(done); handler.ServeHTTP(w, req) }()
			synctest.Wait()
			select {
			case <-done:
				t.Fatalf("request was not held, status %d", w.Code)
			default:
			}
			var cmd ZAIPeakHoldCmd
			cmd.Disable.Current = i == 1
			if err := runZAIPeakHoldCommand("disable", cmd, false, deps); err != nil {
				t.Fatal(err)
			}
			reloadProxyConfig(selector, hold, f.load)
			synctest.Wait()
			select {
			case <-done:
			default:
				t.Fatal("request still held after reload")
			}
			if calls != i || w.Code != 200 || !strings.Contains(w.Body.String(), "synthetic") {
				t.Fatalf("calls=%d status=%d body=%s", calls, w.Code, w.Body.String())
			}
			if err := runZAIPeakHoldCommand("enable", ZAIPeakHoldCmd{}, false, deps); err != nil {
				t.Fatal(err)
			}
			reloadProxyConfig(selector, hold, f.load)
		}
	})
}
