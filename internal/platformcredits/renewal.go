package platformcredits

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jacobcxdev/cq/internal/httputil"
)

const (
	platformOAuthOrigin   = "https://auth.openai.com"
	platformOAuthClientID = "app_2SKx67EdpoN0G6j64rFvigXD"
	platformOAuthAudience = "https://api.openai.com/v1"
	platformBillingLogin  = "https://api.openai.com/v1/dashboard/onboarding/login"
	platformAuthBodyLimit = 256 << 10
)

// ErrRefreshUncertain means the provider may have consumed the old grant.
// Callers must preserve their pending rotation marker and avoid retrying it.
var ErrRefreshUncertain = errors.New("OpenAI Platform refresh outcome uncertain")

var (
	platformRefreshToken = regexp.MustCompile(`^[\x21-\x7e]+$`)
	platformDeviceID     = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	platformSubject      = regexp.MustCompile(`^[A-Za-z0-9_.:|@-]{1,256}$`)
)

// RefreshGrant holds a rotating credential issued in a CQ-owned Platform
// sign-in. Callers keep it in the system credential store under one owner.
type RefreshGrant struct {
	Mode     string `json:"mode"`
	Token    string `json:"token"`
	DeviceID string `json:"device_id,omitempty"`
	Subject  string `json:"subject"`
}

func (g RefreshGrant) Valid() bool {
	return platformOAuthPath(g.Mode) != "" && len(g.Token) >= 16 && len(g.Token) <= 8192 && platformRefreshToken.MatchString(g.Token) &&
		platformSubject.MatchString(g.Subject) && (g.DeviceID == "" || platformDeviceID.MatchString(g.DeviceID))
}

// ValidatePlatformAccess checks the binding of an access JWT issued by the
// provider to the Platform client. The billing service verifies its signature
// when CQ presents it. Parsed claims alone cannot authorise a credit read.
func ValidatePlatformAccess(token string, now time.Time) (string, bool) {
	if len(token) > 32<<10 || strings.ContainsAny(token, "\r\n") {
		return "", false
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] == "" || parts[2] == "" {
		return "", false
	}
	// Bearer tokens must have a bounded, ASCII base64url JWT representation.
	if _, err := base64.RawURLEncoding.DecodeString(parts[0]); err != nil {
		return "", false
	}
	if _, err := base64.RawURLEncoding.DecodeString(parts[2]); err != nil {
		return "", false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || !jsontext.Value(payload).IsValid() {
		return "", false
	}
	var claims struct {
		Subject   string          `json:"sub"`
		Issuer    string          `json:"iss"`
		Audience  json.RawMessage `json:"aud"`
		ClientID  string          `json:"client_id"`
		Expiry    int64           `json:"exp"`
		NotBefore int64           `json:"nbf"`
	}
	if json.Unmarshal(payload, &claims) != nil || claims.Issuer != platformOAuthOrigin ||
		claims.ClientID != platformOAuthClientID || !platformSubject.MatchString(claims.Subject) ||
		claims.Expiry <= now.Unix() || claims.NotBefore > now.Add(30*time.Second).Unix() {
		return "", false
	}
	var audience string
	if json.Unmarshal(claims.Audience, &audience) == nil && audience == platformOAuthAudience {
		return claims.Subject, true
	}
	var audiences []string
	if json.Unmarshal(claims.Audience, &audiences) != nil || !slices.Contains(audiences, platformOAuthAudience) {
		return "", false
	}
	return claims.Subject, true
}

func platformOAuthPath(mode string) string {
	switch mode {
	case "sdk":
		return "/oauth/token"
	case "auth0":
		return "/api/accounts/oauth/token"
	default:
		return ""
	}
}

// RotatePlatformGrant exchanges an owned Platform grant once and returns the
// replacement paired with its Platform access token. It never follows redirects.
func RotatePlatformGrant(ctx context.Context, grant RefreshGrant) (RefreshGrant, string, error) {
	return rotatePlatformGrant(ctx, dashboardBalanceClient, platformOAuthOrigin+platformOAuthPath(grant.Mode), grant)
}

func rotatePlatformGrant(ctx context.Context, client httputil.Doer, endpoint string, grant RefreshGrant) (RefreshGrant, string, error) {
	if !grant.Valid() {
		return RefreshGrant{}, "", ErrLoginRequired
	}
	body := map[string]string{
		"client_id":     platformOAuthClientID,
		"grant_type":    "refresh_token",
		"refresh_token": grant.Token,
	}
	if grant.Mode == "auth0" {
		body["redirect_uri"] = "https://platform.openai.com/auth/callback"
		if grant.DeviceID != "" {
			body["device_id"] = grant.DeviceID
		}
	}
	payload, _ := json.Marshal(body)
	req, err := newPlatformSessionPost(ctx, endpoint, payload)
	if err != nil {
		return RefreshGrant{}, "", ErrRefreshUncertain
	}
	if grant.Mode == "sdk" && grant.DeviceID != "" {
		req.Header.Set("Oai-Did", grant.DeviceID)
	}
	status, response, err := doPlatformSessionPost(client, req)
	if err != nil {
		return RefreshGrant{}, "", errors.Join(ErrRefreshUncertain, err)
	}
	var tokens struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		Error        string `json:"error"`
	}
	if json.Unmarshal(response, &tokens) != nil {
		return RefreshGrant{}, "", ErrRefreshUncertain
	}
	if status == http.StatusBadRequest && tokens.Error == "invalid_grant" {
		return RefreshGrant{}, "", ErrLoginRequired
	}
	replacement := grant
	replacement.Token = tokens.RefreshToken
	subject, valid := ValidatePlatformAccess(tokens.AccessToken, time.Now())
	if status != http.StatusOK || tokens.Error != "" || !valid || subject != grant.Subject ||
		!replacement.Valid() || replacement.Token == grant.Token {
		return RefreshGrant{}, "", ErrRefreshUncertain
	}
	return replacement, tokens.AccessToken, nil
}

// PlatformProject identifies an active project inside an OpenAI Platform organisation.
type PlatformProject struct {
	ID        string `json:"id"`
	Title     string `json:"title,omitempty"`
	IsDefault bool   `json:"is_default,omitempty"`
}

// BillingLoginDetails holds the dashboard session and account metadata returned
// by OpenAI Platform's onboarding login endpoint.
type BillingLoginDetails struct {
	Session      string
	Organization string
	Email        string
	Projects     []PlatformProject
}

// OpenBillingSession exchanges valid Platform access for a dashboard session
// scoped to organisation. The caller must verify that organisation with Credit
// Grants before using or publishing the session.
func OpenBillingSession(ctx context.Context, organisation, access string) (string, error) {
	details, err := openBillingSessionWithDetails(ctx, dashboardBalanceClient, platformBillingLogin, organisation, access)
	if err != nil {
		return "", err
	}
	return details.Session, nil
}

// OpenBillingSessionWithDetails exchanges valid Platform access for a dashboard
// session and discovers the default organisation, email, and projects when
// organisation is omitted.
func OpenBillingSessionWithDetails(ctx context.Context, organisation, access string) (BillingLoginDetails, error) {
	return openBillingSessionWithDetails(ctx, dashboardBalanceClient, platformBillingLogin, organisation, access)
}

func openBillingSession(ctx context.Context, client httputil.Doer, endpoint, organisation, access string) (string, error) {
	details, err := openBillingSessionWithDetails(ctx, client, endpoint, organisation, access)
	if err != nil {
		return "", err
	}
	return details.Session, nil
}

func openBillingSessionWithDetails(ctx context.Context, client httputil.Doer, endpoint, organisation, access string) (BillingLoginDetails, error) {
	if organisation != "" && !organizationIDPattern.MatchString(organisation) {
		return BillingLoginDetails{}, ErrWrongOrganization
	}
	if _, valid := ValidatePlatformAccess(access, time.Now()); !valid {
		return BillingLoginDetails{}, ErrLoginRequired
	}
	address, err := url.Parse(endpoint)
	if err != nil {
		return BillingLoginDetails{}, ErrBalanceUnavailable
	}
	if organisation != "" {
		query := address.Query()
		query.Set("target_org_id", organisation)
		address.RawQuery = query.Encode()
	}
	req, err := newPlatformSessionPost(ctx, address.String(), []byte(`{"app":"api"}`))
	if err != nil {
		return BillingLoginDetails{}, ErrBalanceUnavailable
	}
	req.Header.Set("Authorization", "Bearer "+access)
	status, response, err := doPlatformSessionPost(client, req)
	if errors.Is(err, ErrBrowserVerificationRequired) {
		return BillingLoginDetails{}, err
	}
	if status == http.StatusUnauthorized {
		return BillingLoginDetails{}, ErrLoginRequired
	}
	if err != nil || status != http.StatusOK {
		return BillingLoginDetails{}, ErrBalanceUnavailable
	}
	var data struct {
		User struct {
			Email   string `json:"email"`
			Session struct {
				ID string `json:"sensitive_id"`
			} `json:"session"`
			Orgs struct {
				Data []struct {
					ID        string `json:"id"`
					IsDefault bool   `json:"is_default"`
					Projects  struct {
						Data []struct {
							ID         string  `json:"id"`
							Title      string  `json:"title"`
							IsDefault  bool    `json:"is_default"`
							ArchivedAt *string `json:"archived_at"`
						} `json:"data"`
					} `json:"projects"`
				} `json:"data"`
			} `json:"orgs"`
		} `json:"user"`
	}
	if json.Unmarshal(response, &data) != nil || !dashboardSessionPattern.MatchString(data.User.Session.ID) {
		return BillingLoginDetails{}, ErrBalanceUnavailable
	}

	resolvedOrg := organisation
	var projects []PlatformProject
	selectedIndex := -1
	for i, org := range data.User.Orgs.Data {
		if !organizationIDPattern.MatchString(org.ID) {
			continue
		}
		if resolvedOrg != "" && org.ID == resolvedOrg {
			selectedIndex = i
			break
		}
		if resolvedOrg == "" && (org.IsDefault || selectedIndex < 0) {
			selectedIndex = i
			if org.IsDefault {
				break
			}
		}
	}
	if selectedIndex >= 0 {
		chosen := data.User.Orgs.Data[selectedIndex]
		if resolvedOrg == "" {
			resolvedOrg = chosen.ID
		}
		for _, proj := range chosen.Projects.Data {
			if proj.ArchivedAt != nil || !projectIDPattern.MatchString(proj.ID) {
				continue
			}
			projects = append(projects, PlatformProject{
				ID:        proj.ID,
				Title:     strings.TrimSpace(proj.Title),
				IsDefault: proj.IsDefault,
			})
		}
	}
	if resolvedOrg == "" {
		return BillingLoginDetails{}, ErrWrongOrganization
	}
	return BillingLoginDetails{
		Session:      data.User.Session.ID,
		Organization: resolvedOrg,
		Email:        strings.TrimSpace(data.User.Email),
		Projects:     projects,
	}, nil
}

func newPlatformSessionPost(ctx context.Context, endpoint string, body []byte) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "cq/platform-credits")
	return req, nil
}

func doPlatformSessionPost(client httputil.Doer, req *http.Request) (int, []byte, error) {
	resp, err := client.Do(req)
	if resp != nil && resp.Body != nil {
		defer resp.Body.Close()
	}
	if err != nil || resp == nil || resp.Body == nil {
		return 0, nil, ErrBalanceUnavailable
	}
	if resp.Header.Get("Cf-Mitigated") == "challenge" {
		return resp.StatusCode, nil, ErrBrowserVerificationRequired
	}
	if mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); mediaType != "application/json" {
		return resp.StatusCode, nil, ErrBalanceUnavailable
	}
	body, err := httputil.ReadBodyLimit(resp.Body, platformAuthBodyLimit)
	if err != nil || !jsontext.Value(body).IsValid() {
		return resp.StatusCode, nil, ErrBalanceUnavailable
	}
	return resp.StatusCode, body, nil
}
