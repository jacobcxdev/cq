package platformcredits

import (
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"mime"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/jacobcxdev/cq/internal/httputil"
)

var (
	projectIDPattern      = regexp.MustCompile(`^proj_[A-Za-z0-9_-]{1,96}$`)
	projectAPIKeyPattern  = regexp.MustCompile(`^sk-(proj|svcacct)-[A-Za-z0-9_-]+$`)
	adminKeyPattern       = regexp.MustCompile(`^sk-admin-[A-Za-z0-9_-]+$`)
	errProvisionUncertain = errors.New("service account creation unconfirmed; check the project in Platform before retrying")
)

// ProvisionProjectAPIKey creates one service account using one-time admin
// authorisation. Never retry an ambiguous POST or redirect the authorisation.
func ProvisionProjectAPIKey(ctx context.Context, organisation, project string, admin []byte) (string, error) {
	client := &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return provisionProjectAPIKey(ctx, client, organisation, project, admin)
}

func provisionProjectAPIKey(ctx context.Context, client httputil.Doer, organisation, project string, admin []byte) (string, error) {
	if !organizationIDPattern.MatchString(organisation) || !projectIDPattern.MatchString(project) || !adminKeyPattern.Match(admin) {
		return "", errors.New("provide an organisation admin key and a valid Platform project")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.openai.com/v1/organization/projects/"+project+"/service_accounts", strings.NewReader(`{"name":"cq-api-fallback"}`))
	if err != nil {
		return "", errors.New("could not prepare service account creation")
	}
	req.Header.Set("Authorization", "Bearer "+string(admin))
	req.Header.Set("OpenAI-Organization", organisation)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "cq/platform-credits")
	resp, err := client.Do(req)
	if resp != nil && resp.Body != nil {
		defer resp.Body.Close()
	}
	if err != nil || resp == nil || resp.Body == nil {
		return "", errProvisionUncertain
	}
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized {
		return "", errors.New("Platform denied service account creation; check organisation admin access or use --api-key")
	}
	mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || mt != "application/json" {
		return "", errProvisionUncertain
	}
	body, err := httputil.ReadBodyLimit(resp.Body, 256<<10)
	defer clear(body)
	var result struct {
		Object string `json:"object"`
		APIKey struct {
			Value string `json:"value"`
		} `json:"api_key"`
	}
	if err != nil || !jsontext.Value(body).IsValid() || json.Unmarshal(body, &result) != nil || result.Object != "organization.project.service_account" || !projectAPIKeyPattern.MatchString(result.APIKey.Value) {
		return "", errProvisionUncertain
	}
	return result.APIKey.Value, nil
}
