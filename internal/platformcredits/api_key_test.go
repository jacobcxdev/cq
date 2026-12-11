package platformcredits

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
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
	const (
		org     = "org-primary"
		session = "sess-1234567890123456789012345"
		keyVal  = "sk-proj-fixtureKey123456"
	)

	t.Run("discovers project and creates key", func(t *testing.T) {
		var paths []string
		client := apiKeyTestHTTP(func(req *http.Request) (*http.Response, error) {
			paths = append(paths, req.Method+" "+req.URL.Path)
			if req.Header.Get("Authorization") != "Bearer "+session || req.Header.Get("OpenAI-Organization") != org {
				t.Fatal("missing dashboard auth headers")
			}
			switch req.URL.Path {
			case "/v1/dashboard/projects":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"data":[{"id":"proj_arch","archived_at":"2026-01-01"},{"id":"proj_def","is_default":true}]}`)),
				}, nil
			case "/v1/dashboard/projects/proj_def/api_keys":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"key":{"sensitive_id":"` + keyVal + `"}}`)),
				}, nil
			default:
				t.Fatalf("unexpected path %s", req.URL.Path)
				return nil, nil
			}
		})

		got, err := provisionProjectAPIKey(context.Background(), client, "https://api.openai.com", org, session, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		if got.ProjectID != "proj_def" || got.Key != keyVal {
			t.Fatalf("got %+v", got)
		}
		if strings.Join(paths, ",") != "GET /v1/dashboard/projects,POST /v1/dashboard/projects/proj_def/api_keys" {
			t.Fatalf("paths = %v", paths)
		}
	})

	t.Run("uses known default project without listing", func(t *testing.T) {
		client := apiKeyTestHTTP(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path != "/v1/dashboard/projects/proj_known/api_keys" {
				t.Fatalf("unexpected path %s", req.URL.Path)
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"sensitive_id":"` + keyVal + `"}`)),
			}, nil
		})
		got, err := provisionProjectAPIKey(context.Background(), client, "https://api.openai.com", org, session, "", []PlatformProject{
			{ID: "proj_other"},
			{ID: "proj_known", IsDefault: true},
		})
		if err != nil || got.ProjectID != "proj_known" || got.Key != keyVal {
			t.Fatalf("got %+v, err=%v", got, err)
		}
	})

	t.Run("returns blocked error on 403 or challenge", func(t *testing.T) {
		client := apiKeyTestHTTP(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusForbidden,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"insufficient permissions"}}`)),
			}, nil
		})
		_, err := provisionProjectAPIKey(context.Background(), client, "https://api.openai.com", org, session, "proj_known", nil)
		if !errors.Is(err, ErrAPIKeyProvisioningBlocked) {
			t.Fatalf("err = %v, want ErrAPIKeyProvisioningBlocked", err)
		}
	})
}
