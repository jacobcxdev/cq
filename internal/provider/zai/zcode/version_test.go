package zcode

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/httputil"
)

func releaseFixture(version string) string {
	return fmt.Sprintf(`<a href="https://cdn-zcode.z.ai/zcode/electron/releases/%[1]s/windows-x64/ZCode-%[1]s-win-x64.exe">`, version)
}

func TestZCodeVersionRefresh(t *testing.T) {
	now := time.Unix(1800000000, 0)
	var hits atomic.Int32
	v := versionCache{client: doerFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method != "GET" || r.URL.String() != releasePage || len(r.Header) != 0 {
			t.Error("unexpected release request")
		}
		switch hits.Add(1) {
		case 1:
			return jsonResponse(releaseFixture("4.9.9") + releaseFixture("4.10.1") + releaseFixture("4.8.1")), nil
		case 2:
			return jsonResponse(releaseFixture("4.2.0")), nil
		case 3:
			return nil, fmt.Errorf("offline")
		default:
			return jsonResponse(releaseFixture("5.0.0")), nil
		}
	})}
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			if got := v.resolve(t.Context(), now); got != "4.10.1" {
				t.Errorf("initial %s", got)
			}
		})
	}
	wg.Wait()
	if hits.Load() != 1 {
		t.Fatal("concurrent lookups did not share a fetch")
	}
	for _, tc := range []struct {
		minute time.Duration
		want   string
		count  int32
	}{
		{4, "4.10.1", 1}, {5, "4.10.1", 2}, {10, "4.10.1", 3}, {11, "5.0.0", 4},
	} {
		if got := v.resolve(t.Context(), now.Add(tc.minute*time.Minute)); got != tc.want || hits.Load() != tc.count {
			t.Fatalf("minute %d: %s, %d calls", tc.minute, got, hits.Load())
		}
	}
}

func TestZCodeVersionRejectedInvalidReleases(t *testing.T) {
	for _, s := range []string{"", releaseFixture("4.1.0"), releaseFixture("9.1.1-beta"), releaseFixture("9.02.3"), releaseFixture("9.0.9999999999999999"), strings.Replace(releaseFixture("5.0.0"), "5.0.0", "6.0.0", 1), strings.Replace(releaseFixture("8.0.0"), "cdn-zcode.z.ai", "cdn-zcode.z.ai.example.org", 1), releaseFixture("7.1.3") + strings.Repeat(" ", httputil.MaxResponseBody)} {
		v := versionCache{client: doerFunc(func(*http.Request) (*http.Response, error) { return jsonResponse(s), nil })}
		if got := v.resolve(t.Context(), time.Now()); got != ClientVersion {
			t.Fatalf("unexpected version %s", got)
		}
	}
}

func usePublishedFixture(t *testing.T) {
	releases.mu.Lock()
	releases.client = doerFunc(func(*http.Request) (*http.Response, error) { return jsonResponse(releaseFixture("5.1.2")), nil })
	releases.mu.Unlock()
	t.Cleanup(func() {
		releases.mu.Lock()
		defer releases.mu.Unlock()
		releases.client = nil
		releases.current = ""
		releases.next = time.Time{}
	})
}

func TestZCodeLiveVersionOnOffers(t *testing.T) {
	usePublishedFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if CurrentVersion(ctx) != ClientVersion {
		t.Fatal("cancelled request fetched version")
	}
	client := Client{Version: ClientVersion, DeviceMid: "11111111-1111-4111-8111-111111111111", HTTP: doerFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("X-Client-Version") != "5.1.2" || r.Header.Get("X-ZCode-App-Version") != "5.1.2" || r.UserAgent() != "ZCode/5.1.2" {
			t.Error("offer version mismatch")
		}
		return jsonResponse(marketingOfferFixture), nil
	})}
	offers, err := client.PlanOffers(t.Context(), Session{Family: "zai", ZCodeJWT: "fixture"})
	if err != nil || len(offers) != 1 {
		t.Fatalf("offers %d: %v", len(offers), err)
	}
}

func TestZCodePublishedGatewayVersion(t *testing.T) {
	usePublishedFixture(t)
	for _, start := range []bool{false, true} {
		g := gatewayFixture(func(req *http.Request) (*http.Response, error) {
			if req.UserAgent() != "ZCode/5.1.2" || req.Header.Get("X-ZCode-App-Version") != "5.1.2" || !start && req.Header.Get("X-Client-Version") != "5.1.2" {
				t.Errorf("gateway version mismatch for start=%v", start)
			}
			resp := jsonResponse(gatewayReply)
			resp.Header.Set("Content-Type", "application/json")
			return resp, nil
		})
		g.Version, g.Signer.Version = ClientVersion, ClientVersion
		g.Signer.HTTP = doerFunc(func(req *http.Request) (*http.Response, error) {
			if req.Header.Get("X-Client-Version") != "5.1.2" || req.Header.Get("X-ZCode-App-Version") != "5.1.2" {
				t.Error("wrong handshake version")
			}
			return signingResponse(signingFixtureCipher), nil
		})
		resp, err := g.Do(t.Context(), []byte(gatewayInput), gatewayAuth(start), "fixture-session")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
}
