package platformcredits

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/log"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/chromedp"
)

var (
	// ErrLoginRequired indicates the dedicated browser profile needs a Platform sign-in.
	ErrLoginRequired = errors.New("OpenAI Platform sign-in required")
	// ErrWrongOrganization indicates Platform displayed a different billing organisation.
	ErrWrongOrganization = errors.New("OpenAI Platform selected a different organisation")
	// ErrBrowserVerificationRequired indicates a browser challenge prevented the read.
	ErrBrowserVerificationRequired = errors.New("OpenAI Platform browser verification required")
	// ErrBalanceUnavailable indicates there is no validated observation to spend against.
	ErrBalanceUnavailable = errors.New("OpenAI Platform credit balance unavailable")
	// ErrRenewalUnavailable indicates the dedicated sign-in did not supply a matching refresh grant.
	ErrRenewalUnavailable = errors.New("OpenAI Platform sign-in did not supply a matching renewable session")
)

const (
	billingPageURL = "https://platform.openai.com/settings/organization/billing/overview"
	creditGrantURL = "https://api.openai.com/v1/dashboard/billing/credit_grants"
	maxReadingAge  = 5 * time.Minute
	maxBalance     = 100_000_000 * 1_000_000
)

// DefaultBrowser resolves the Platform billing browser for the current operating system.
func DefaultBrowser() (string, error) {
	var candidates []string
	switch runtime.GOOS {
	case "darwin":
		candidates = []string{"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome", "/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge", "/Applications/Dia.app/Contents/MacOS/Dia"}
	case "windows":
		for _, variable := range []string{"ProgramFiles", "ProgramFiles(x86)", "LOCALAPPDATA"} {
			if root := os.Getenv(variable); filepath.IsAbs(root) {
				candidates = append(candidates, filepath.Join(root, "Google", "Chrome", "Application", "chrome.exe"),
					filepath.Join(root, "Microsoft", "Edge", "Application", "msedge.exe"))
			}
		}
	default:
		candidates = []string{"google-chrome", "chromium", "chromium-browser", "microsoft-edge"}
	}
	for _, candidate := range candidates {
		if path, err := exec.LookPath(candidate); err == nil {
			return filepath.Abs(path)
		}
	}
	return "", errors.New("Chrome or Edge was not found; specify its executable with --browser")
}

//go:embed observer.js
var creditObserver string

var organizationIDPattern = regexp.MustCompile(`^org[-_][A-Za-z0-9][A-Za-z0-9_-]{0,149}$`)

// Reading is a validated observation from the billing page. GrantedMicros is
// the original value of currently effective grants, including exhausted grants.
// ExpiresAt only considers grants contributing to the remaining balance.
type Reading struct {
	Organization    string    `json:"organization"`
	AvailableMicros int64     `json:"available_micros"`
	GrantedMicros   int64     `json:"-"`
	ObservedAt      time.Time `json:"observed_at"`
	ExpiresAt       time.Time `json:"expires_at,omitzero"`
}

type browserObservation struct {
	Body         string       `json:"body"`
	Organisation string       `json:"organisation"`
	ObservedAt   time.Time    `json:"observed_at"`
	Session      string       `json:"session,omitempty"`
	Error        string       `json:"error"`
	AccessToken  string       `json:"access_token,omitempty"`
	Refresh      RefreshGrant `json:"refresh,omitempty"`
}

type browserBillingMode string

const (
	browserRead    browserBillingMode = "read"
	browserRenewal browserBillingMode = "renew"
)

// ConnectResult captures the verified Platform billing session, resolved
// organisation, and discovered project metadata from browser sign-in.
type ConnectResult struct {
	Billing      string
	Organization string
	Email        string
	Projects     []PlatformProject
	Grant        RefreshGrant
}

// ConnectRenewableDashboardSession acquires a renewable grant from a new
// CQ-owned Chromium profile which will be discarded after this call.
func ConnectRenewableDashboardSession(ctx context.Context, executable, profileDir, expectedOrg string) (string, RefreshGrant, error) {
	return ConnectRenewableDashboardSessionWithClearance(ctx, executable, profileDir, expectedOrg, "")
}

// ConnectRenewableDashboardSessionWithClearance applies a caller-provided
// clearance to the disposable CQ profile before its first Platform request.
// The caller remains responsible for discarding the profile after enrolment.
func ConnectRenewableDashboardSessionWithClearance(ctx context.Context, executable, profileDir, expectedOrg, clearance string) (string, RefreshGrant, error) {
	res, err := ConnectRenewableDashboardSessionAuto(ctx, executable, profileDir, expectedOrg, clearance)
	return res.Billing, res.Grant, err
}

// ConnectRenewableDashboardSessionAuto acquires a renewable grant and discovers
// the active Platform organisation automatically when expectedOrg is empty.
func ConnectRenewableDashboardSessionAuto(ctx context.Context, executable, profileDir, expectedOrg, clearance string) (ConnectResult, error) {
	if info, err := os.Lstat(profileDir); err != nil || !filepath.IsAbs(profileDir) || !info.IsDir() {
		return ConnectResult{}, fmt.Errorf("%w: enrolment requires a dedicated browser profile", ErrRenewalUnavailable)
	}
	entries, err := os.ReadDir(profileDir)
	if err != nil || len(entries) != 0 {
		return ConnectResult{}, fmt.Errorf("%w: enrolment requires an empty browser profile", ErrRenewalUnavailable)
	}
	_, captured, err := inspectBillingBrowser(ctx, executable, profileDir, expectedOrg, false, billingPageURL, creditGrantURL, browserRenewal, clearance)
	if err != nil {
		return ConnectResult{}, err
	}
	org := expectedOrg
	if org == "" {
		org = captured.Organisation
	}
	return ConnectResult{
		Billing:      captured.Session,
		Organization: org,
		Grant:        captured.Refresh,
	}, nil
}

func inspectBillingBrowser(ctx context.Context, executable, profileDir, expectedOrg string, headless bool, pageURL, grantURL string, mode browserBillingMode, clearance string) (Reading, browserObservation, error) {
	if !filepath.IsAbs(executable) || !filepath.IsAbs(profileDir) || (expectedOrg != "" && !organizationIDPattern.MatchString(expectedOrg)) {
		return Reading{}, browserObservation{}, fmt.Errorf("%w: invalid browser, profile, or organisation", ErrBalanceUnavailable)
	}
	if info, err := os.Lstat(profileDir); err != nil || !info.IsDir() {
		return Reading{}, browserObservation{}, fmt.Errorf("%w: the dedicated browser profile is unavailable", ErrBalanceUnavailable)
	}

	pageAddress, err := url.Parse(pageURL)
	if err != nil || pageAddress.Host == "" {
		return Reading{}, browserObservation{}, ErrBalanceUnavailable
	}
	grantsAddress, err := url.Parse(grantURL)
	if err != nil || grantsAddress.Host == "" {
		return Reading{}, browserObservation{}, ErrBalanceUnavailable
	}
	origin := pageAddress.Scheme + "://" + pageAddress.Host
	if !validClearanceValue(clearance) {
		return Reading{}, browserObservation{}, fmt.Errorf("%w: invalid browser clearance", ErrBalanceUnavailable)
	}
	loginURL := grantsAddress.ResolveReference(&url.URL{Path: "/v1/dashboard/onboarding/login"}).String()
	arguments, err := json.Marshal([]any{origin, grantURL, loginURL, expectedOrg, mode})
	if err != nil {
		return Reading{}, browserObservation{}, ErrBalanceUnavailable
	}
	script := "(" + creditObserver + ")(..." + string(arguments) + ");"

	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		timeout := 5 * time.Minute
		if headless {
			timeout = 20 * time.Second
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	// The allocator uses a private CDP pipe by default. Explicit flags avoid
	// changing the browser's normal sandbox or credential-storage behaviour.
	options := []chromedp.ExecAllocatorOption{
		chromedp.ExecPath(executable), chromedp.UserDataDir(profileDir),
		chromedp.NoFirstRun, chromedp.NoDefaultBrowserCheck, chromedp.Flag("no-sandbox", false),
	}
	if headless {
		options = append(options, chromedp.Headless)
	}
	allocator, cancelAllocator := chromedp.NewExecAllocator(ctx, options...)
	defer cancelAllocator()
	browser, cancelBrowser := chromedp.NewContext(allocator, chromedp.WithRuntimeDisabled(), chromedp.WithErrorf(func(string, ...any) {}))
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(browser), 5*time.Second)
		defer cancel()
		_ = chromedp.Cancel(closeCtx)
		cancelBrowser()
	}()

	encodedOrigin, _ := json.Marshal(origin)
	waitForReading := `location.origin === ` + string(encodedOrigin) + ` ? window.__cqPlatformCredits?.() ?? null : null`
	if headless {
		waitForReading = `(() => {
			if (location.href === "about:blank") return null;
			if (location.origin !== ` + string(encodedOrigin) + ` || /^\/login(?:\/|$)/.test(location.pathname)) {
				return {error: "login"};
			}
			return window.__cqPlatformCredits?.() ?? null;
		})()`
	}
	startedAt := time.Now().Truncate(time.Millisecond)
	err = chromedp.Do(browser, chromedp.Func(func(ctx context.Context, target *chromedp.Target) error {
		if clearance != "" {
			secure := pageAddress.Scheme == "https"
			httpOnly := true
			if _, err := cdp.Call(ctx, target, network.SetCookie, network.SetCookieParams{
				Name: "cf_clearance", Value: clearance, URL: origin + "/", Secure: &secure, HTTPOnly: &httpOnly,
			}); err != nil {
				return err
			}
		}
		// chromedp enables protocol events when attaching to the blank tab.
		// Disable request and log observations before navigating to billing.
		if _, err := cdp.Call(ctx, target, network.Disable, cdp.Empty{}); err != nil {
			return err
		}
		if _, err := cdp.Call(ctx, target, log.Disable, cdp.Empty{}); err != nil {
			return err
		}
		if _, err := cdp.Call(ctx, target, page.AddScriptToEvaluateOnNewDocument, page.AddScriptToEvaluateOnNewDocumentParams{Source: script}); err != nil {
			return err
		}
		result, err := cdp.Call(ctx, target, page.Navigate, page.NavigateParams{URL: pageURL})
		if err == nil && result.ErrorText != "" {
			return ErrBalanceUnavailable
		}
		return err
	}))
	if err != nil {
		if ctx.Err() != nil {
			return Reading{}, browserObservation{}, errors.Join(ErrBalanceUnavailable, ctx.Err())
		}
		return Reading{}, browserObservation{}, fmt.Errorf("%w: the browser could not complete the billing read", ErrBalanceUnavailable)
	}
	// The interactive sign-in may replace the document while a read is in
	// progress. Each poll evaluates the current document independently.
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	lastErr := ErrBalanceUnavailable
	for {
		observation, err := chromedp.Run(browser, chromedp.Evaluate[*browserObservation](waitForReading))
		if err == nil && observation != nil {
			orgMatched := (expectedOrg == "" && organizationIDPattern.MatchString(observation.Organisation)) || (expectedOrg != "" && observation.Organisation == expectedOrg)
			if mode == browserRenewal && observation.Error == "" && orgMatched {
				if !dashboardSessionPattern.MatchString(observation.Session) {
					return Reading{}, browserObservation{}, ErrLoginRequired
				}
				subject, ok := ValidatePlatformAccess(observation.AccessToken, time.Now())
				observation.AccessToken = ""
				observation.Refresh.Subject = subject
				if !ok || !observation.Refresh.Valid() {
					return Reading{}, browserObservation{}, ErrRenewalUnavailable
				}
				return Reading{}, *observation, nil
			}
			reading, err := checkedReading(observation, expectedOrg, startedAt, time.Now())
			// Some challenges clear during normal navigation. Let the browser
			// finish within the ordinary read deadline before reporting one.
			if err == nil || errors.Is(err, ErrRenewalUnavailable) ||
				(headless && !errors.Is(err, ErrBrowserVerificationRequired)) {
				return reading, browserObservation{}, err
			}
			lastErr = err
		}
		select {
		case <-ticker.C:
		case <-browser.Done():
			return Reading{}, browserObservation{}, errors.Join(lastErr, browser.Err())
		}
	}
}

func validClearanceValue(value string) bool {
	if len(value) > 4096 {
		return false
	}
	for index := range len(value) {
		if value[index] <= ' ' || value[index] >= 0x7f || value[index] == ';' {
			return false
		}
	}
	return true
}

func checkedReading(observation *browserObservation, expectedOrg string, startedAt, now time.Time) (Reading, error) {
	switch observation.Error {
	case "login":
		return Reading{}, ErrLoginRequired
	case "organisation":
		return Reading{}, ErrWrongOrganization
	case "browser_verification":
		return Reading{}, ErrBrowserVerificationRequired
	case "no_refresh_grant":
		return Reading{}, ErrRenewalUnavailable
	case "":
		if observation.Organisation == expectedOrg && !observation.ObservedAt.Before(startedAt) &&
			!observation.ObservedAt.After(now) && now.Sub(observation.ObservedAt) <= maxReadingAge {
			reading, err := parseGrantSummary([]byte(observation.Body), expectedOrg, observation.ObservedAt)
			if err == nil && (reading.ExpiresAt.IsZero() || reading.ExpiresAt.After(now)) {
				return reading, nil
			}
		}
	}
	return Reading{}, ErrBalanceUnavailable
}
