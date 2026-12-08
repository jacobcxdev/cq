package platformcredits

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
)

func TestPlatformHandoffReadsOnlyTheSignedInPage(t *testing.T) {
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = fmt.Fprint(w, `<script>localStorage.setItem("oai-auth:onboard",
JSON.stringify({accessToken: "fixture-access", refreshToken: "fixture-refresh"}));</script>`)
	}))
	defer fixture.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	allocator, stop := chromedp.NewExecAllocator(ctx, chromedp.ExecPath(browserForTest(t)), chromedp.Headless, chromedp.NoFirstRun)
	defer stop()
	browser, closeBrowser := chromedp.NewContext(allocator)
	defer closeBrowser()
	if err := chromedp.Do(browser, chromedp.Navigate(fixture.URL+"/billing")); err != nil {
		t.Fatal(err)
	}
	tab, dispose, err := openPlatformSignInWindow(browser, "about:blank")
	if err != nil {
		t.Fatal(err)
	}
	defer dispose()
	tabCtx, detach := attachPlatformHandoffTab(browser, tab)
	defer detach()
	if err := chromedp.Do(tabCtx, chromedp.Navigate(fixture.URL+"/billing")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/billing", "/other"} {
		value, err := chromedp.Run(tabCtx, chromedp.Evaluate[*browserObservation](
			fmt.Sprintf("(%s)(%q)", handoffGrantScript, fixture.URL+path)))
		if err != nil {
			t.Fatal(err)
		}
		if path == "/other" {
			if value != nil {
				t.Fatal("read a credential from the wrong page")
			}
			continue
		}
		if value == nil || value.AccessToken != "fixture-access" || value.Refresh.Token != "fixture-refresh" {
			t.Fatal("did not capture the paired credential from the signed-in page")
		}
	}
}

func TestPlatformHandoffClosesOnlyItsOwnedSession(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	allocator, stop := chromedp.NewExecAllocator(ctx, chromedp.ExecPath(browserForTest(t)), chromedp.Headless, chromedp.NoFirstRun)
	defer stop()
	browser, closeBrowser := chromedp.NewContext(allocator)
	defer closeBrowser()
	if _, err := chromedp.Targets(browser); err != nil {
		t.Fatal(err)
	}
	other, closeOther, err := openPlatformSignInWindow(browser, "about:blank")
	if err != nil {
		t.Fatal(err)
	}
	defer closeOther()
	signIn, closeSignIn, err := openPlatformSignInWindow(browser, "about:blank")
	if err != nil {
		t.Fatal(err)
	}
	defer closeSignIn()
	if err := closeSignIn(); err != nil {
		t.Fatal(err)
	}
	tabs, err := chromedp.Targets(browser)
	if err != nil {
		t.Fatal(err)
	}
	var otherStillOpen bool
	for _, tab := range tabs {
		if tab.TargetID == signIn {
			t.Fatal("enrolment tab survived disposal")
		}
		otherStillOpen = otherStillOpen || tab.TargetID == other
	}
	if !otherStillOpen {
		t.Fatal("disposal closed another private window")
	}
}

func TestPlatformHandoffOpensInspectOnlyWhenEndpointMissing(t *testing.T) {
	const fileContents = "12345\n/devtools/browser/211bc5a1-c737-4085-a77d-c9acdbe0a240\n"
	for _, ready := range []bool{false, true} {
		dir := t.TempDir()
		path := filepath.Join(dir, "DevToolsActivePort")
		writeEndpoint := func() error { return os.WriteFile(path, []byte(fileContents), 0o600) }
		if ready {
			if err := writeEndpoint(); err != nil {
				t.Fatal(err)
			}
		}
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		calls := 0
		endpoint, err := waitForBrowserEndpoint(ctx, []string{dir}, func(context.Context) error {
			calls++
			return writeEndpoint()
		}, io.Discard)
		cancel()
		if err != nil || endpoint != "ws://127.0.0.1:12345/devtools/browser/211bc5a1-c737-4085-a77d-c9acdbe0a240" {
			t.Fatalf("endpoint = %q, error = %v", endpoint, err)
		}
		if (calls == 0) != ready || calls > 1 {
			t.Fatalf("endpoint initially present = %t, settings launches = %d", ready, calls)
		}
	}
}
