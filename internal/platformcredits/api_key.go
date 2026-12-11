package platformcredits

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"mime"
	"net/http"
	"regexp"
	"strings"

	"github.com/jacobcxdev/cq/internal/httputil"
)

const (
	platformDashboardOrigin = "https://api.openai.com"
	platformAPIKeyName      = "cq-api-fallback"
	platformAPIKeyBodyLimit = 256 << 10
)

// ErrAPIKeyProvisioningBlocked indicates OpenAI Platform declined automatic
// project API key provisioning and the caller should fall back to manual input.
var ErrAPIKeyProvisioningBlocked = errors.New("OpenAI Platform did not permit automatic API key provisioning")

var (
	projectIDPattern     = regexp.MustCompile(`^proj_[A-Za-z0-9_-]{1,96}$`)
	projectAPIKeyPattern = regexp.MustCompile(`^sk-(proj|svcacct)-[A-Za-z0-9_-]+$`)
)

// ProvisionedAPIKey holds a project-scoped API key created for fallback routing.
type ProvisionedAPIKey struct {
	ProjectID string
	Key       string
}

// ProvisionProjectAPIKey creates a dedicated project-scoped API key using the
// verified Platform dashboard session. If preferredProjectID is empty, CQ selects
// the organisation's default active project from knownProjects or the Platform
// projects endpoint.
func ProvisionProjectAPIKey(ctx context.Context, organisation, session, preferredProjectID string, knownProjects []PlatformProject) (ProvisionedAPIKey, error) {
	return provisionProjectAPIKey(ctx, dashboardBalanceClient, platformDashboardOrigin, organisation, session, preferredProjectID, knownProjects)
}

func provisionProjectAPIKey(ctx context.Context, client httputil.Doer, origin, organisation, session, preferredProjectID string, knownProjects []PlatformProject) (ProvisionedAPIKey, error) {
	if !organizationIDPattern.MatchString(organisation) || !dashboardSessionPattern.MatchString(session) {
		return ProvisionedAPIKey{}, ErrAPIKeyProvisioningBlocked
	}
	origin = strings.TrimRight(origin, "/")
	projectID, err := resolveProvisionProjectID(ctx, client, origin, organisation, session, preferredProjectID, knownProjects)
	if err != nil {
		return ProvisionedAPIKey{}, err
	}
	payload, _ := json.Marshal(map[string]string{"name": platformAPIKeyName})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, origin+"/v1/dashboard/projects/"+projectID+"/api_keys", bytes.NewReader(payload))
	if err != nil {
		return ProvisionedAPIKey{}, ErrAPIKeyProvisioningBlocked
	}
	setDashboardAuthHeaders(req, organisation, session)
	req.Header.Set("Content-Type", "application/json")
	status, body, err := doDashboardJSON(client, req)
	if err != nil || status < http.StatusOK || status >= http.StatusMultipleChoices {
		return ProvisionedAPIKey{}, ErrAPIKeyProvisioningBlocked
	}
	key := extractProvisionedAPIKey(body)
	if !projectAPIKeyPattern.MatchString(key) {
		return ProvisionedAPIKey{}, ErrAPIKeyProvisioningBlocked
	}
	return ProvisionedAPIKey{ProjectID: projectID, Key: key}, nil
}

func resolveProvisionProjectID(ctx context.Context, client httputil.Doer, origin, organisation, session, preferredProjectID string, knownProjects []PlatformProject) (string, error) {
	if preferredProjectID != "" {
		if !projectIDPattern.MatchString(preferredProjectID) {
			return "", ErrAPIKeyProvisioningBlocked
		}
		return preferredProjectID, nil
	}
	if chosen := chooseDefaultProject(knownProjects); chosen != "" {
		return chosen, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+"/v1/dashboard/projects", nil)
	if err != nil {
		return "", ErrAPIKeyProvisioningBlocked
	}
	setDashboardAuthHeaders(req, organisation, session)
	status, body, err := doDashboardJSON(client, req)
	if err != nil || status != http.StatusOK {
		return "", ErrAPIKeyProvisioningBlocked
	}
	var listed struct {
		Data []struct {
			ID         string  `json:"id"`
			Title      string  `json:"title"`
			IsDefault  bool    `json:"is_default"`
			ArchivedAt *string `json:"archived_at"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &listed) != nil {
		return "", ErrAPIKeyProvisioningBlocked
	}
	var projects []PlatformProject
	for _, proj := range listed.Data {
		if proj.ArchivedAt != nil || !projectIDPattern.MatchString(proj.ID) {
			continue
		}
		projects = append(projects, PlatformProject{
			ID:        proj.ID,
			Title:     strings.TrimSpace(proj.Title),
			IsDefault: proj.IsDefault,
		})
	}
	if chosen := chooseDefaultProject(projects); chosen != "" {
		return chosen, nil
	}
	return "", ErrAPIKeyProvisioningBlocked
}

func chooseDefaultProject(projects []PlatformProject) string {
	first := ""
	for _, proj := range projects {
		if !projectIDPattern.MatchString(proj.ID) {
			continue
		}
		if proj.IsDefault {
			return proj.ID
		}
		if first == "" {
			first = proj.ID
		}
	}
	return first
}

func extractProvisionedAPIKey(body []byte) string {
	var resp struct {
		SensitiveID string `json:"sensitive_id"`
		Key         struct {
			SensitiveID string `json:"sensitive_id"`
		} `json:"key"`
		APIKey struct {
			SensitiveID string `json:"sensitive_id"`
		} `json:"api_key"`
	}
	if json.Unmarshal(body, &resp) != nil {
		return ""
	}
	for _, candidate := range []string{resp.SensitiveID, resp.Key.SensitiveID, resp.APIKey.SensitiveID} {
		if candidate != "" {
			return strings.TrimSpace(candidate)
		}
	}
	return ""
}

func setDashboardAuthHeaders(req *http.Request, organisation, session string) {
	req.Header.Set("Authorization", "Bearer "+session)
	req.Header.Set("OpenAI-Organization", organisation)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "cq/platform-credits")
}

func doDashboardJSON(client httputil.Doer, req *http.Request) (int, []byte, error) {
	resp, err := client.Do(req)
	if resp != nil && resp.Body != nil {
		defer resp.Body.Close()
	}
	if err != nil || resp == nil || resp.Body == nil {
		return 0, nil, ErrAPIKeyProvisioningBlocked
	}
	if resp.Header.Get("Cf-Mitigated") == "challenge" {
		return resp.StatusCode, nil, ErrBrowserVerificationRequired
	}
	if mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); mediaType != "application/json" {
		return resp.StatusCode, nil, ErrAPIKeyProvisioningBlocked
	}
	body, err := httputil.ReadBodyLimit(resp.Body, platformAPIKeyBodyLimit)
	if err != nil || !jsontext.Value(body).IsValid() {
		return resp.StatusCode, nil, ErrAPIKeyProvisioningBlocked
	}
	return resp.StatusCode, body, nil
}
