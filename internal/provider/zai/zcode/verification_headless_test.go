package zcode

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/httputil"
)

func requireVerificationBrowser(t *testing.T) {
	t.Helper()
	for _, name := range []string{"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome", "google-chrome", "chromium", "chrome", "msedge", `C:\Program Files\Google\Chrome\Application\chrome.exe`, `C:\Program Files (x86)\Google\Chrome\Application\chrome.exe`, `C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe`} {
		if _, err := exec.LookPath(name); err == nil {
			return
		}
	}
	t.Skip("Chromium browser unavailable")
}
func TestSilentVerificationHeadlessState(t *testing.T) {
	requireVerificationBrowser(t)
	for _, test := range []struct {
		name, script string
		want         bool
	}{
		{"success", "window.cqVerificationFinished=true;window.cqVerificationDelivered=true;window.cqVerificationInteraction=false;", true},
		{"human_required", "window.cqVerificationFinished=false;window.cqVerificationInteraction=true;", false},
		{"delivery_failed", "window.cqVerificationFinished=true;window.cqVerificationDelivered=false;", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte("<script>" + test.script + "</script>"))
			}))
			defer server.Close()
			if got, err := silentVerificationResult(t.Context(), server.URL); err != nil || got != test.want {
				t.Fatalf("headless completion=%v, want %v, error=%v", got, test.want, err)
			}
		})
	}
}

func TestOfficialSilentVerificationInstalled(t *testing.T) {
	if os.Getenv("CQ_TEST_ZCODE_SILENT") != "1" {
		t.Skip("explicit live SDK test")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", clientConfigsURL+"?version="+ClientVersion, nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	data, err := httputil.ReadBody(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	var envelope struct {
		Data struct {
			Configs struct {
				Captcha struct {
					Enabled                 bool
					Prefix, Region, SceneID string
				}
			}
		}
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		t.Fatal(err)
	}
	c := envelope.Data.Configs.Captcha
	cfg := VerificationConfig{Enabled: c.Enabled, Prefix: c.Prefix, Region: c.Region, SceneID: c.SceneID}
	visible := false
	proof, err := VerifySilentFirst(ctx, cfg, func(context.Context, string) error {
		visible = true
		return &VerificationError{Code: "human_interaction_required"}
	})
	if visible {
		if err == nil || proof.Param != "" {
			t.Fatal("fallback fabricated a proof")
		}
		t.Log("official SDK requires visible fallback; no proof or claim generated")
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if visible || proof.Param == "" || proof.Region != cfg.Region {
		t.Fatal("official silent success missing")
	}
	t.Log("official SDK returned proof headlessly; no claim submitted")
}

func TestVerifySilentFirstFallback(t *testing.T) {
	for _, completed := range []bool{false, true} {
		opened := 0
		proof, err := verifySilentFirst(t.Context(), fixtureVerificationConfig(), func(ctx context.Context, target string) error {
			opened++
			postVerification(t, ctx, target, "", `{"param":"fixture-visible"}`)
			return nil
		}, func(ctx context.Context, target string) bool {
			if completed {
				postVerification(t, ctx, target, "", `{"param":"fixture-silent"}`)
			}
			return completed
		})
		if err != nil || proof.Param == "" {
			t.Fatalf("missing proof: %v", err)
		}
		if completed && (opened != 0 || proof.Param != "fixture-silent") {
			t.Fatal("silent proof opened browser")
		}
		if !completed && (opened != 1 || proof.Param != "fixture-visible") {
			t.Fatal("missing visible fallback")
		}
	}
}

func TestVerificationPageStartsSDKWithoutClick(t *testing.T) {
	requireVerificationBrowser(t)
	var proof string
	var mu sync.Mutex
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sdk":
			w.Header().Set("Content-Type", "application/javascript")
			_, _ = w.Write([]byte(`window.initAliyunCaptcha=opts=>opts.getInstance({startTracelessVerification:()=>opts.success('fixture-official-callback')});`))
		case "/result":
			time.Sleep(300 * time.Millisecond)
			var result struct{ Param string }
			_ = json.NewDecoder(r.Body).Decode(&result)
			mu.Lock()
			proof = result.Param
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"received":true}`))
		default:
			page, err := renderVerificationPage(fixtureVerificationConfig(), "test-state")
			if err != nil {
				t.Error(err)
				return
			}
			_, _ = w.Write([]byte(strings.ReplaceAll(string(page), verificationSDKURL, server.URL+"/sdk")))
		}
	}))
	defer server.Close()
	if got, err := silentVerificationResult(t.Context(), server.URL); err != nil || !got {
		t.Fatalf("SDK did not complete without clicking: %v", err)
	}
	server.Close()
	mu.Lock()
	defer mu.Unlock()
	if proof != "fixture-official-callback" {
		t.Fatal("missing SDK callback")
	}
}
