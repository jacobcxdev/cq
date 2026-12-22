package platformcredits

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestRenewableBrowserEnrollmentBindsLoginToCreditRead(t *testing.T) {
	executable := browserForTest(t)
	const (
		billingSession = "sess-cq-fixture-credit-billing-session"
		refreshToken   = "cq-fixture-private-refresh-credential"
		subject        = "auth0|cq-fixture-owner"
		deviceID       = "40ceb3a4-0fba-4d5c-986c-f8710002bc83"
	)
	now := time.Now()
	loginPayload := fmt.Sprintf(`{"iss":"https://auth.openai.com","aud":["https://api.openai.com/v1"],"client_id":"app_2SKx67EdpoN0G6j64rFvigXD","sub":%q,"iat":%d,"exp":%d}`, subject, now.Unix(), now.Add(time.Hour).Unix())
	accessToken := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256"}`)) + "." +
		base64.RawURLEncoding.EncodeToString([]byte(loginPayload)) + ".fixture-signature-no-real-access"

	for _, tc := range []struct {
		name         string
		mode         string
		storedAccess string
		loginSession string
	}{
		{"SDK sign-in", "sdk", accessToken, billingSession},
		{"Auth0 sign-in", "auth0", accessToken, billingSession},
		{"unrelated cached identity", "sdk", "different-access-token", billingSession},
		{"login issued another session", "sdk", accessToken, "sess-billing-from-another-sign-in"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("GET /billing", func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/html")
				if tc.mode == "sdk" {
					_, _ = fmt.Fprintf(w, `<script>localStorage.setItem("oai-auth:onboard", JSON.stringify({accessToken:%q,refreshToken:%q}));</script>`, tc.storedAccess, refreshToken)
				} else {
					_, _ = fmt.Fprintf(w, `<script>localStorage.setItem("@@auth0spajs@@::app_2SKx67EdpoN0G6j64rFvigXD::https://api.openai.com/v1::openid profile email offline_access",JSON.stringify({body:{access_token:%q,refresh_token:%q}}));</script>`, tc.storedAccess, refreshToken)
				}
				_, _ = fmt.Fprintf(w, `<script>
					document.cookie = "oai-did=" + %q + "; Path=/";
					fetch("/v1/dashboard/onboarding/login",{method:"POST",headers:{"Authorization":"Bearer " + %q}})
						.then(r => r.json())
						.then(() => fetch("/v1/dashboard/billing/credit_grants",{headers:{"OpenAI-Organization":"org-expected","Authorization":"Bearer " + %q}}));
				</script>`, deviceID, accessToken, billingSession)
			})
			mux.HandleFunc("POST /v1/dashboard/onboarding/login", func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer "+accessToken {
					http.Error(w, "invalid login", http.StatusUnauthorized)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"user":{"session":{"sensitive_id":%q}}}`, tc.loginSession)
			})
			mux.HandleFunc("GET /v1/dashboard/billing/credit_grants", func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, grantFixture("12", now.Add(time.Hour)))
			})
			server := httptest.NewServer(mux)
			defer server.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
			defer cancel()
			_, captured, err := inspectBillingBrowser(ctx, executable, browserTestProfile(t), "org-expected", true,
				server.URL+"/billing", server.URL+"/v1/dashboard/billing/credit_grants", browserRenewal, "")
			if tc.storedAccess != accessToken || tc.loginSession != billingSession {
				if !errors.Is(err, ErrRenewalUnavailable) || captured.Session != "" || captured.Refresh.Token != "" {
					t.Fatalf("enrolment accepted a grant from a different login or identity (err=%v)", err)
				}
				return
			}
			if err != nil || captured.Session != billingSession || captured.Refresh.Token != refreshToken ||
				captured.Refresh.Mode != tc.mode || captured.Refresh.Subject != subject || captured.Refresh.DeviceID != deviceID {
				t.Fatalf("enrolment did not acquire the matching Platform credential (err=%v)", err)
			}
		})
	}
}

func TestRenewableEnrollmentRefusesExistingBrowserProfile(t *testing.T) {
	profile := t.TempDir()
	if err := os.WriteFile(filepath.Join(profile, "Preferences"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	session, refresh, err := ConnectRenewableDashboardSession(context.Background(),
		filepath.Join(profile, "must-not-launch"), profile, "org-expected")
	if !errors.Is(err, ErrRenewalUnavailable) || session != "" || refresh.Token != "" {
		t.Fatalf("expected existing browser profile to be refused, got error %v", err)
	}
}

func TestRenewableBrowserEnrollmentUsesImportedClearance(t *testing.T) {
	executable := browserForTest(t)
	const (
		clearance      = "fixture-clearance-value"
		billingSession = "sess-cq-fixture-credit-billing-session"
		refreshToken   = "cq-fixture-private-refresh-credential"
		subject        = "auth0|cq-fixture-owner"
		deviceID       = "40ceb3a4-0fba-4d5c-986c-f8710002bc83"
	)
	now := time.Now()
	loginPayload := fmt.Sprintf(`{"iss":"https://auth.openai.com","aud":["https://api.openai.com/v1"],"client_id":"app_2SKx67EdpoN0G6j64rFvigXD","sub":%q,"iat":%d,"exp":%d}`, subject, now.Unix(), now.Add(time.Hour).Unix())
	accessToken := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256"}`)) + "." +
		base64.RawURLEncoding.EncodeToString([]byte(loginPayload)) + ".fixture-signature-no-real-access"

	mux := http.NewServeMux()
	mux.HandleFunc("GET /billing", func(w http.ResponseWriter, r *http.Request) {
		cookie, err := r.Cookie("cf_clearance")
		if err != nil || cookie.Value != clearance {
			http.Error(w, "verification required", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = fmt.Fprintf(w, `<script>
			localStorage.setItem("oai-auth:onboard", JSON.stringify({accessToken:%q,refreshToken:%q}));
			document.cookie = "oai-did=" + %q + "; Path=/";
			fetch("/v1/dashboard/onboarding/login",{method:"POST",headers:{"Authorization":"Bearer " + %q}})
				.then(r => r.json())
				.then(() => fetch("/v1/dashboard/billing/credit_grants",{headers:{"OpenAI-Organization":"org-expected","Authorization":"Bearer " + %q}}));
		</script>`, accessToken, refreshToken, deviceID, accessToken, billingSession)
	})
	mux.HandleFunc("POST /v1/dashboard/onboarding/login", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"user":{"session":{"sensitive_id":%q}}}`, billingSession)
	})
	mux.HandleFunc("GET /v1/dashboard/billing/credit_grants", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, grantFixture("12", now.Add(time.Hour)))
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	_, captured, err := inspectBillingBrowser(ctx, executable, browserTestProfile(t), "org-expected", true,
		server.URL+"/billing", server.URL+"/v1/dashboard/billing/credit_grants", browserRenewal, clearance)
	if err != nil || captured.Session != billingSession || captured.Refresh.Token != refreshToken {
		t.Fatalf("imported clearance did not permit enrolment: captured=%+v error=%v", captured, err)
	}
}

func readBrowserAt(ctx context.Context, executable, profile, org string, headless bool, billing, grants string) (Reading, error) {
	reading, _, err := inspectBillingBrowser(ctx, executable, profile, org, headless, billing, grants, browserRead, "")
	return reading, err
}

func TestReadBrowserKeepsProfilesSeparate(t *testing.T) {
	executable := browserForTest(t)
	expires := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Second)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /billing", func(w http.ResponseWriter, r *http.Request) {
		org := r.URL.Query().Get("enrol")
		if org != "" {
			http.SetCookie(w, &http.Cookie{Name: "billing-organization", Value: org, Path: "/", MaxAge: 3600, HttpOnly: true})
		} else if cookie, err := r.Cookie("billing-organization"); err == nil {
			org = cookie.Value
		}
		if org == "" {
			http.Redirect(w, r, "/login", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = fmt.Fprintf(w, `<script>fetch("/v1/dashboard/billing/credit_grants",{headers:{"OpenAI-Organization":%q,"Authorization":"Bearer fixture-secret"}})</script>`, org)
	})
	mux.HandleFunc("GET /login", func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, "Sign in") })
	var countLock sync.Mutex
	counts := make(map[string]int)
	mux.HandleFunc("GET /v1/dashboard/billing/credit_grants", func(w http.ResponseWriter, r *http.Request) {
		org := r.Header.Get("OpenAI-Organization")
		countLock.Lock()
		counts[org]++
		calls := counts[org]
		countLock.Unlock()
		amount := "12.3456789"
		if org == "org-second" {
			amount = "3.000001"
		}
		if calls > 1 {
			amount = "2.5"
		}
		w.Header().Set("Cache-Control", "private, max-age=3600")
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, grantFixture(amount, expires))
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	profile1, profile2 := browserTestProfile(t), browserTestProfile(t)
	for _, tc := range []struct {
		profile string
		org     string
		query   string
		micros  int64
	}{
		{profile1, "org-first", "?enrol=org-first", 12345678},
		{profile2, "org-second", "?enrol=org-second", 3000001},
		{profile1, "org-first", "", 2500000},
		{profile2, "org-second", "", 2500000},
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		reading, err := readBrowserAt(ctx, executable, tc.profile, tc.org, true, server.URL+"/billing"+tc.query, server.URL+"/v1/dashboard/billing/credit_grants")
		cancel()
		if err != nil {
			t.Fatalf("read %s: %v", tc.org, err)
		}
		if reading.Organization != tc.org || reading.AvailableMicros != tc.micros || reading.ObservedAt.IsZero() || !reading.ExpiresAt.Equal(expires) {
			t.Fatalf("unexpected reading for %s: %+v", tc.org, reading)
		}
	}
}

func TestCheckedReadingRejectsInvalidTimes(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name    string
		started time.Time
		seen    time.Time
		expiry  time.Time
	}{
		{"before this browser session", now.Add(-time.Second), now.Add(-2 * time.Second), time.Time{}},
		{"past freshness window", now.Add(-time.Hour), now.Add(-10 * time.Minute), time.Time{}},
		{"future time", now.Add(-time.Second), now.Add(time.Second), time.Time{}},
		{"expired grant", now.Add(-time.Minute), now.Add(-time.Second), now.Add(-time.Millisecond)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expiry := tc.expiry
			if expiry.IsZero() {
				expiry = now.Add(time.Hour)
			}
			obs := &browserObservation{Organisation: "org-expected", ObservedAt: tc.seen, Body: grantFixture("1", expiry)}
			reading, err := checkedReading(obs, "org-expected", tc.started, now)
			if !errors.Is(err, ErrBalanceUnavailable) || reading != (Reading{}) {
				t.Fatalf("got reading %+v and error %v, want unavailable", reading, err)
			}
		})
	}
}

func TestReadBrowserRejectsUnsafeReadings(t *testing.T) {
	executable := browserForTest(t)
	for _, tc := range []struct {
		name    string
		org     string
		body    string
		status  int
		wantErr error
	}{
		{"wrong organisation", "org-other", grantFixture("12", time.Now().Add(time.Hour)), 200, ErrWrongOrganization},
		{"expired session", "org-expected", "{}", 401, ErrLoginRequired},
		{"redirected response", "org-expected", "{}", 302, ErrBalanceUnavailable},
		{"unrecognised schema", "org-expected", `{"total_available":12}`, 200, ErrBalanceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("GET /billing", func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/html")
				_, _ = fmt.Fprintf(w, `<script>fetch("/v1/dashboard/billing/credit_grants",{headers:{"OpenAI-Organization":%q}})</script>`, tc.org)
			})
			mux.HandleFunc("GET /v1/dashboard/billing/credit_grants", func(w http.ResponseWriter, r *http.Request) {
				if tc.status == http.StatusFound {
					http.Redirect(w, r, "/not-the-grants-endpoint", tc.status)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = fmt.Fprint(w, tc.body)
			})
			mux.HandleFunc("GET /not-the-grants-endpoint", func(w http.ResponseWriter, _ *http.Request) {
				_, _ = fmt.Fprint(w, grantFixture("12", time.Now().Add(time.Hour)))
			})
			server := httptest.NewServer(mux)
			defer server.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
			defer cancel()
			reading, err := readBrowserAt(ctx, executable, browserTestProfile(t), "org-expected", true, server.URL+"/billing", server.URL+"/v1/dashboard/billing/credit_grants")
			if !errors.Is(err, tc.wantErr) || reading != (Reading{}) {
				t.Fatalf("got reading %+v and error %v, want %v", reading, err, tc.wantErr)
			}
		})
	}
}

func TestReadBrowserWaitsForNewestBillingRequest(t *testing.T) {
	executable := browserForTest(t)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /billing", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = fmt.Fprintln(w, `<script>
			const path = "/v1/dashboard/billing/credit_grants";
			fetch(path, {headers:{"OpenAI-Organization":"org-expected"}});
			fetch(path, {headers:{"OpenAI-Organization":"org-other"}});
		</script>`)
	})
	mux.HandleFunc("GET /v1/dashboard/billing/credit_grants", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("OpenAI-Organization") == "org-other" {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(time.Second):
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, grantFixture("12", time.Now().Add(time.Hour)))
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	reading, err := readBrowserAt(ctx, executable, browserTestProfile(t), "org-expected", true, server.URL+"/billing", server.URL+"/v1/dashboard/billing/credit_grants")
	if !errors.Is(err, ErrWrongOrganization) || reading != (Reading{}) {
		t.Fatalf("got reading %+v and error %v, want the newer organisation mismatch", reading, err)
	}
}

func TestReadBrowserReportsVerificationUntilBillingLoads(t *testing.T) {
	executable := browserForTest(t)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /billing", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		switch r.URL.RawQuery {
		case "cleared":
			_, _ = fmt.Fprint(w, `<script>fetch("/v1/dashboard/billing/credit_grants",{headers:{"OpenAI-Organization":"org-expected"}})</script>`)
		default:
			_, _ = fmt.Fprint(w, `<title>Just a moment...</title><script src="/cdn-cgi/challenge-platform/fixture"></script>`)
			if r.URL.RawQuery == "transient" {
				_, _ = fmt.Fprint(w, `<script>setTimeout(() => location.replace("/billing?cleared"), 600)</script>`)
			}
		}
	})
	mux.HandleFunc("GET /cdn-cgi/challenge-platform/fixture", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/javascript")
	})
	mux.HandleFunc("GET /v1/dashboard/billing/credit_grants", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, grantFixture("12", time.Now().Add(time.Hour)))
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	for _, tc := range []struct {
		query string
		want  error
	}{
		{"persistent", ErrBrowserVerificationRequired},
		{"transient", nil},
	} {
		t.Run(tc.query, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
			defer cancel()
			reading, err := readBrowserAt(ctx, executable, browserTestProfile(t), "org-expected", true, server.URL+"/billing?"+tc.query, server.URL+"/v1/dashboard/billing/credit_grants")
			if tc.want != nil {
				if !errors.Is(err, tc.want) || reading != (Reading{}) {
					t.Fatalf("persistent verification returned reading %+v and error %v", reading, err)
				}
				return
			}
			if err != nil || reading.AvailableMicros != 12_000_000 {
				t.Fatalf("billing after transient verification returned reading %+v and error %v", reading, err)
			}
		})
	}
}

func grantFixture(amount string, expiry time.Time) string {
	return fmt.Sprintf(`{"object":"credit_summary","total_available":%s,"total_granted":%s,"total_used":0,"grants":{"object":"list","data":[{"object":"credit_summary","id":"fixture-grant","is_scheduled":false,"is_held_for_prepaid_transition":false,"grant_amount":%s,"used_amount":0,"effective_at":%d,"expires_at":%d}]}}`, amount, amount, amount, expiry.Add(-24*time.Hour).Unix(), expiry.Unix())
}

// Chrome's network service can flush files after the main process exits.
// Retry only a concurrent write into a directory being removed. TempDir
// still owns the parent and performs its normal final cleanup.
func browserTestProfile(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Cleanup(func() {
		deadline := time.Now().Add(time.Second)
		for {
			err := os.RemoveAll(dir)
			if err == nil {
				return
			}
			if !errors.Is(err, syscall.ENOTEMPTY) || time.Now().After(deadline) {
				t.Errorf("remove disposable browser profile: %v", err)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
	return dir
}

func browserForTest(t *testing.T) string {
	t.Helper()
	browser := browserTestExecutable(t)
	if runtime.GOOS != "darwin" {
		return browser
	}
	// Disposable profiles must not depend on a signed-in user's login
	// keychain to reopen their synthetic cookies in a headless SSH session.
	t.Setenv("CQ_BROWSER_FIXTURE_BIN", browser)
	wrapper := filepath.Join(t.TempDir(), "fixture-browser")
	if err := os.WriteFile(wrapper, []byte("#!/bin/sh\nexec \"$CQ_BROWSER_FIXTURE_BIN\" --use-mock-keychain \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return wrapper
}

func browserTestExecutable(t *testing.T) string {
	t.Helper()
	if explicit := os.Getenv("CQ_BROWSER_TEST_EXEC"); explicit != "" {
		return explicit
	}
	if path, err := DefaultBrowser(); err == nil {
		return path
	}
	// The loopback fixture also supports a Chromium binary on PATH.
	for _, candidate := range []string{"google-chrome", "chromium", "microsoft-edge"} {
		if path, err := exec.LookPath(candidate); err == nil {
			return path
		}
	}
	t.Skip("no Chromium browser for the loopback-only fixture")
	return ""
}
