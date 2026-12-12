package platformcredits

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type apiKeyTestHTTP func(*http.Request) (*http.Response, error)

func (fn apiKeyTestHTTP) Do(req *http.Request) (*http.Response, error) { return fn(req) }

func testPlatformAccessJWT(t *testing.T, sub string) string {
	t.Helper()
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	payloadBytes, _ := json.Marshal(map[string]any{
		"sub":       sub,
		"iss":       platformOAuthOrigin,
		"aud":       platformOAuthAudience,
		"client_id": platformOAuthClientID,
		"exp":       time.Now().Add(time.Hour).Unix(),
		"nbf":       time.Now().Add(-time.Minute).Unix(),
	})
	payload := base64.RawURLEncoding.EncodeToString(payloadBytes)
	sig := base64.RawURLEncoding.EncodeToString([]byte("signature"))
	return header + "." + payload + "." + sig
}

func TestOpenBillingSessionWithDetailsDiscoversDefaultOrgAndProjects(t *testing.T) {
	access := testPlatformAccessJWT(t, "auth0|user123")
	client := apiKeyTestHTTP(func(req *http.Request) (*http.Response, error) {
		if req.URL.RawQuery != "" {
			t.Fatalf("unexpected target_org_id query when discovering org: %s", req.URL.RawQuery)
		}
		if req.Header.Get("Authorization") != "Bearer "+access {
			t.Fatal("missing bearer access token")
		}
		body := `{
			"user": {
				"email": "dev@example.com",
				"session": {"sensitive_id": "sess-1234567890123456789012345"},
				"orgs": {
					"data": [
						{"id": "org-secondary", "is_default": false, "projects": {"data": [{"id": "proj_other", "title": "Other", "is_default": true}]}},
						{"id": "org-primary", "is_default": true, "projects": {"data": [
							{"id": "proj_archived", "title": "Old", "is_default": false, "archived_at": "2026-01-01T00:00:00Z"},
							{"id": "proj_default123", "title": "Default project", "is_default": true}
						]}}
					]
				}
			}
		}`
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	})

	details, err := openBillingSessionWithDetails(context.Background(), client, "https://api.openai.com/v1/dashboard/onboarding/login", "", access)
	if err != nil {
		t.Fatal(err)
	}
	if details.Organization != "org-primary" || details.Email != "dev@example.com" || details.Session != "sess-1234567890123456789012345" {
		t.Fatalf("unexpected details: %+v", details)
	}
	if len(details.Projects) != 1 || details.Projects[0].ID != "proj_default123" || !details.Projects[0].IsDefault {
		t.Fatalf("unexpected projects: %+v", details.Projects)
	}
}

func TestProvisionProjectAPIKey(t *testing.T) {
	const ok = `{"object":"organization.project.service_account","api_key":{"value":"sk-svcacct-fixture"}}`
	for _, tc := range []struct {
		name, admin, body string
		status            int
		want              bool
	}{
		{"service account", "sk-admin-test", ok, 201, true},
		{"never use billing", "sess-test", ok, 0, false},
		{"denied", "sk-admin-test", "private", 403, false},
		{"malformed", "sk-admin-test", `{"api_key":{"value":"sk-svcacct-fixture"}}`, 200, false},
		{"missing key", "sk-admin-test", `{"object":"organization.project.service_account"}`, 200, false},
		{"redirect", "sk-admin-test", ok, 307, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			client := apiKeyTestHTTP(func(r *http.Request) (*http.Response, error) {
				calls++
				if tc.status == 0 || calls != 1 || r.Method != "POST" || r.URL.String() != "https://api.openai.com/v1/organization/projects/proj_fixture/service_accounts" || r.Header.Get("Authorization") != "Bearer "+tc.admin || r.Header.Get("OpenAI-Organization") != "org-fixture" {
					t.Fatal("wrong target, authorisation or retry")
				}
				return &http.Response{StatusCode: tc.status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})
			key, err := provisionProjectAPIKey(t.Context(), client, "org-fixture", "proj_fixture", []byte(tc.admin))
			if (err == nil) != tc.want || tc.want && key != "sk-svcacct-fixture" || !tc.want && key != "" {
				t.Fatal("incorrect outcome")
			}
			if err != nil && (strings.Contains(err.Error(), tc.admin) || strings.Contains(err.Error(), "private")) {
				t.Fatal("leaked secret")
			}
		})
	}
}
