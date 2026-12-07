package platformcredits

import (
	"context"
	"net/http"
	"regexp"
	"time"

	"github.com/jacobcxdev/cq/internal/httputil"
)

const dashboardBalanceLimit = 256 << 10

var dashboardSessionPattern = regexp.MustCompile(`^sess-[A-Za-z0-9_-]{20,200}$`)

var dashboardBalanceClient = &http.Client{
	Timeout: 10 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

// ReadDashboardSession reads the same organisation-scoped Credit Grants
// resource as Platform Billing without launching the dashboard.
func ReadDashboardSession(ctx context.Context, organisation, session string) (Reading, error) {
	return readDashboardSession(ctx, dashboardBalanceClient, creditGrantURL, organisation, session)
}

func readDashboardSession(ctx context.Context, client httputil.Doer, endpoint, organisation, session string) (Reading, error) {
	if !organizationIDPattern.MatchString(organisation) || !dashboardSessionPattern.MatchString(session) {
		return Reading{}, ErrLoginRequired
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return Reading{}, ErrBalanceUnavailable
	}
	req.Header.Set("Authorization", "Bearer "+session)
	req.Header.Set("OpenAI-Organization", organisation)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Cache-Control", "no-cache, no-store")
	req.Header.Set("User-Agent", "cq/platform-credits")
	resp, err := client.Do(req)
	if resp != nil && resp.Body != nil {
		defer resp.Body.Close()
	}
	if err != nil || resp == nil || resp.Body == nil {
		return Reading{}, ErrBalanceUnavailable
	}
	if resp.Header.Get("Cf-Mitigated") == "challenge" {
		return Reading{}, ErrBrowserVerificationRequired
	}
	switch resp.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		return Reading{}, ErrLoginRequired
	case http.StatusOK:
	default:
		return Reading{}, ErrBalanceUnavailable
	}
	if age := resp.Header.Get("Age"); age != "" && age != "0" {
		return Reading{}, ErrBalanceUnavailable
	}
	observedAt := time.Now()
	body, err := httputil.ReadBodyLimit(resp.Body, dashboardBalanceLimit)
	if err != nil {
		return Reading{}, ErrBalanceUnavailable
	}
	return parseGrantSummary(body, organisation, observedAt)
}
