package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	codex "github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/proxy"
)

func TestStandaloneProxyRescueCLIReopensMode(t *testing.T) {
	fixture := newProxyConfigFixture(t)
	root := filepath.Join(filepath.Dir(fixture.paths.StateDir), "resilience")
	deps := proxyPolicyDependencies{FS: fixture.fsys, LoadConfig: fixture.load, SaveConfig: fixture.save}
	if err := runProxyPolicyWithDependencies(t.Context(), []string{"initialise", "--state-root", root}, io.Discard, deps); err != nil {
		t.Fatal(err)
	}
	options := proxy.ProxyResilienceStateOptions{FS: fixture.fsys, Root: root, Random: rand.Reader, Now: time.Now}
	for generation, tc := range []struct {
		name string
		want proxy.TrafficMode
	}{
		{"enter", proxy.TrafficModeNormal},
		{"cold rescue and exit", proxy.TrafficModeRescue},
		{"cold normal", proxy.TrafficModeNormal},
		{"no configured root", ""},
	} {
		if !t.Run(tc.name, func(t *testing.T) {
			cfg, err := fixture.load()
			if err != nil {
				t.Fatal(err)
			}
			var mode proxy.RuntimeModeEvidenceStore
			if tc.want == "" {
				cfg.ProxyResilienceStateDir = ""
			} else {
				state, err := proxy.OpenProxyResilienceState(t.Context(), options)
				if err != nil {
					t.Fatal(err)
				}
				defer state.Close()
				mode = state.RuntimeMode
			}
			admissions, err := proxy.OpenNormalCallerAdmissionStore(fixture.fsys, proxy.NormalCallerAdmissionPath(fixture.paths.StateDir))
			if err != nil {
				t.Fatal(err)
			}
			defer admissions.Close()
			listener, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			srv := &proxy.Server{
				Config: cfg,
				RuntimeNormalHandler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(http.StatusNoContent)
				}),
				CodexModelsTransport: checkClientTransport(func(r *http.Request) (*http.Response, error) {
					if r.URL.String() != proxy.DefaultCodexUpstream+"/responses" || r.Header.Get("Authorization") != "Bearer client" {
						t.Error("unexpected rescue destination or caller")
					}
					return &http.Response{StatusCode: http.StatusAccepted, Header: make(http.Header), Body: http.NoBody}, nil
				}),
			}
			source := func(context.Context) ([]proxy.NormalCallerCredentialV1, error) {
				return []proxy.NormalCallerCredentialV1{
					{Domain: proxy.NormalCallerLocal, Bearer: cfg.LocalToken, SubjectID: "local-owner"},
					{Domain: proxy.NormalCallerCodex, Bearer: "client", SubjectID: "system"},
				}, nil
			}
			credits := &codex.ExtraCreditsPolicy{FS: fixture.fsys, Path: filepath.Join(fixture.paths.StateDir, "codex-extra-credits.json")}
			if err := credits.Set("unrelated-account", false); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() {
				defer func() {
					if recover() != nil {
						done <- errors.New("standalone listener panicked")
					}
				}()
				done <- srv.ServeAdoptedListenerWithCallerAuthority(ctx, listener, admissions, source, mode)
			}()
			defer func() {
				cancel()
				if err := <-done; err != nil {
					t.Error(err)
				}
			}()
			client := &http.Client{Transport: &http.Transport{}, Timeout: 10 * time.Second}
			defer client.CloseIdleConnections()
			control := func(action string) proxy.TrafficMode {
				t.Helper()
				var output bytes.Buffer
				args := []string{action, "--port", strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)}
				if err := runProxyRescueWithDependencies(ctx, args, &output, fixture.load, client, nil); err != nil {
					t.Fatal(err)
				}
				if tc.want == "" && output.Len() == 0 {
					// Without a configured root the ordinary handler still owns the route.
					return ""
				}
				var status struct {
					Mode       proxy.TrafficMode
					Generation int
				}
				if err := json.Unmarshal(output.Bytes(), &status); err != nil {
					t.Fatal(err)
				}
				if action == "status" && status.Generation != generation {
					t.Fatalf("generation = %d, want %d", status.Generation, generation)
				}
				return status.Mode
			}
			if got := control("status"); got != tc.want {
				t.Fatalf("reopened mode = %q, want %q", got, tc.want)
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+listener.Addr().String()+"/responses", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer client")
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if tc.want == proxy.TrafficModeRescue {
				if resp.StatusCode != http.StatusAccepted {
					t.Fatalf("rescue status = %d", resp.StatusCode)
				}
				if got := control("exit"); got != proxy.TrafficModeRescueExitDraining && got != proxy.TrafficModeNormal {
					t.Fatalf("exit mode = %q", got)
				}
			} else {
				if resp.StatusCode != http.StatusNoContent {
					t.Fatalf("normal status = %d", resp.StatusCode)
				}
				if generation == 0 && control("enter") != proxy.TrafficModeRescue {
					t.Fatal("rescue entry failed")
				}
			}
		}) {
			break
		}
	}
}
