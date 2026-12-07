package platformcredits

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const oldPlatformRefresh = "fixture-platform-refresh-credential"
const nextPlatformRefresh = "fixture-next-platform-refresh-credential"
const platformTestSubject = "auth0|platform-credit-fixture"

func TestRotatePlatformGrant(t *testing.T) {
	for _, mode := range []string{"sdk", "auth0"} {
		t.Run(mode, func(t *testing.T) {
			const device = "024ceee1-6327-4cee-8bd8-0243852e0617"
			issued := platformTestAccess(t, platformTestSubject, time.Now().Add(time.Hour))
			grant := RefreshGrant{Mode: mode, Token: oldPlatformRefresh, DeviceID: device, Subject: platformTestSubject}
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				var body map[string]string
				if req.Method != http.MethodPost || req.Header.Get("Content-Type") != "application/json" ||
					req.Header.Get("Cookie") != "" || req.Header.Get("Authorization") != "" ||
					json.NewDecoder(req.Body).Decode(&body) != nil || body["client_id"] != platformOAuthClientID ||
					body["grant_type"] != "refresh_token" || body["refresh_token"] != grant.Token {
					t.Error("incorrect Platform refresh request")
				}
				if mode == "sdk" && (req.URL.Path != "/oauth/token" || req.Header.Get("Oai-Did") != device || len(body) != 3) {
					t.Error("modern refresh used unexpected metadata")
				}
				if mode == "auth0" && (req.URL.Path != "/api/accounts/oauth/token" || len(body) != 5 ||
					body["redirect_uri"] != "https://platform.openai.com/auth/callback" || body["device_id"] != device || req.Header.Get("Oai-Did") != "") {
					t.Error("legacy refresh used unexpected metadata")
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]string{"access_token": issued, "refresh_token": nextPlatformRefresh})
			}))
			defer server.Close()
			got, access, err := rotatePlatformGrant(context.Background(), server.Client(), server.URL+platformOAuthPath(mode), grant)
			if err != nil || got.Token != nextPlatformRefresh || got.Subject != grant.Subject || got.Mode != mode ||
				got.DeviceID != device || access != issued {
				t.Fatalf("validated rotation failed or changed identity: %v", err)
			}
		})
	}
}

func TestRotatePlatformGrantWithholdsUnverifiedReplacement(t *testing.T) {
	issued := platformTestAccess(t, platformTestSubject, time.Now().Add(time.Hour))
	tests := []struct {
		name       string
		status     int
		body       map[string]string
		want       error
		challenged bool
	}{
		{
			name: "revoked", status: http.StatusBadRequest, body: map[string]string{"error": "invalid_grant"},
			want: ErrLoginRequired,
		},
		{
			name: "missing replacement", status: http.StatusOK, body: map[string]string{"access_token": issued},
			want: ErrRefreshUncertain,
		},
		{
			name: "unchanged replacement", status: http.StatusOK,
			body: map[string]string{"access_token": issued, "refresh_token": oldPlatformRefresh},
			want: ErrRefreshUncertain,
		},
		{
			name: "wrong account", status: http.StatusOK,
			body: map[string]string{"access_token": platformTestAccess(t, "auth0|different", time.Now().Add(time.Hour)), "refresh_token": nextPlatformRefresh},
			want: ErrRefreshUncertain,
		},
		{
			name: "expired access", status: http.StatusOK,
			body: map[string]string{"access_token": platformTestAccess(t, platformTestSubject, time.Now().Add(-time.Minute)), "refresh_token": nextPlatformRefresh},
			want: ErrRefreshUncertain,
		},
		{name: "gateway failure", status: http.StatusBadGateway, want: ErrRefreshUncertain},
		{name: "verification challenge", status: http.StatusForbidden, want: ErrRefreshUncertain, challenged: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int64
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				requests.Add(1)
				if tc.challenged {
					w.Header().Set("Cf-Mitigated", "challenge")
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_ = json.NewEncoder(w).Encode(tc.body)
			}))
			defer server.Close()
			grant := RefreshGrant{Mode: "sdk", Token: oldPlatformRefresh, Subject: platformTestSubject}
			got, access, err := rotatePlatformGrant(context.Background(), server.Client(), server.URL+"/oauth/token", grant)
			if !errors.Is(err, tc.want) || got != (RefreshGrant{}) || access != "" || requests.Load() != 1 {
				t.Fatalf("expected one failed rotation with no published credentials: %v", err)
			}
		})
	}
}

func TestOpenBillingSession(t *testing.T) {
	const org = "org-platform-fixture"
	const session = "sess-test-credential-without-live-access"
	access := platformTestAccess(t, platformTestSubject, time.Now().Add(time.Hour))
	for _, tc := range []struct {
		name   string
		status int
		want   error
	}{
		{name: "new session", status: http.StatusOK},
		{name: "invalid access token", status: http.StatusUnauthorized, want: ErrLoginRequired},
		{name: "upstream unavailable", status: http.StatusBadGateway, want: ErrBalanceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				var body map[string]string
				if req.Method != http.MethodPost || req.URL.Path != "/v1/dashboard/onboarding/login" ||
					req.URL.Query().Get("target_org_id") != org || req.Header.Get("Authorization") != "Bearer "+access ||
					req.Header.Get("Cookie") != "" || json.NewDecoder(req.Body).Decode(&body) != nil || len(body) != 1 || body["app"] != "api" {
					t.Error("unexpected billing sign-in route, scope or credentials")
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_ = json.NewEncoder(w).Encode(map[string]any{"user": map[string]any{"session": map[string]string{"sensitive_id": session}}})
			}))
			defer server.Close()
			got, err := openBillingSession(context.Background(), server.Client(), server.URL+"/v1/dashboard/onboarding/login", org, access)
			if tc.want == nil && (err != nil || got != session) || tc.want != nil && (!errors.Is(err, tc.want) || got != "") {
				t.Fatalf("unexpected result from scoped billing sign-in: %v", err)
			}
		})
	}
}

func TestValidatePlatformAccessRejectsOtherTokenBindings(t *testing.T) {
	now := time.Now()
	token := platformTestAccess(t, platformTestSubject, now.Add(time.Hour))
	if subject, ok := ValidatePlatformAccess(token, now); !ok || subject != platformTestSubject {
		t.Fatal("the current Platform's access token binding did not verify")
	}
	parts := strings.Split(token, ".")
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range []struct{ original, replacement string }{
		{platformOAuthAudience, "https://chatgpt.com/backend-api"},
		{platformOAuthOrigin, "https://example.invalid"},
		{platformOAuthClientID, "another-oauth-client"},
	} {
		changed := strings.ReplaceAll(string(payload), change.original, change.replacement)
		if _, valid := ValidatePlatformAccess(parts[0]+"."+base64.RawURLEncoding.EncodeToString([]byte(changed))+"."+parts[2], now); valid {
			t.Fatal("accepted a JWT bound to another audience, issuer, or client")
		}
	}
	if _, valid := ValidatePlatformAccess(parts[0]+"\r\n."+parts[1]+"."+parts[2], now); valid {
		t.Fatal("accepted line breaks in a bearer token")
	}
}

func TestPlatformSessionExchangesDoNotFollowRedirects(t *testing.T) {
	var forwarded atomic.Int64
	redirected := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		forwarded.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer redirected.Close()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		http.Redirect(w, req, redirected.URL, http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	client := server.Client()
	client.CheckRedirect = dashboardBalanceClient.CheckRedirect
	ctx := context.Background()
	grant := RefreshGrant{Mode: "sdk", Token: oldPlatformRefresh, Subject: platformTestSubject}
	if _, _, err := rotatePlatformGrant(ctx, client, server.URL, grant); !errors.Is(err, ErrRefreshUncertain) {
		t.Fatalf("unexpected refresh redirect result: %v", err)
	}
	access := platformTestAccess(t, platformTestSubject, time.Now().Add(time.Hour))
	if _, err := openBillingSession(ctx, client, server.URL, "org-platform-fixture", access); !errors.Is(err, ErrBalanceUnavailable) {
		t.Fatalf("unexpected billing redirect result: %v", err)
	}
	if forwarded.Load() != 0 {
		t.Fatal("redirected a credential away from its fixed origin")
	}
}

func platformTestAccess(t *testing.T, subject string, expires time.Time) string {
	t.Helper()
	claims, err := json.Marshal(map[string]any{
		"sub":       subject,
		"iss":       "https://auth.openai.com",
		"aud":       []string{platformOAuthAudience, "https://auth.openai.com/userinfo"},
		"client_id": platformOAuthClientID,
		"exp":       expires.Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256"}`)) + "." +
		base64.RawURLEncoding.EncodeToString(claims) + ".fixtureSignatureFromTrustedEndpoint"
}
