package platformcredits

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/remote"
	"github.com/jacobcxdev/cq/internal/httputil"
)

//go:embed handoff_grant.js
var handoffGrantScript string

var chromeBrowserPath = regexp.MustCompile(`^/devtools/browser/[a-fA-F0-9-]{36}$`)

// ConnectExistingBrowser signs in inside an isolated context in the user's
// running browser. Browser approval gates the connection.
func ConnectExistingBrowser(ctx context.Context, directories []string, organisation string, openInspect func(context.Context) error, diagnostic io.Writer) (string, RefreshGrant, error) {
	if !organizationIDPattern.MatchString(organisation) {
		return "", RefreshGrant{}, ErrWrongOrganization
	}
	res, err := ConnectExistingBrowserAuto(ctx, directories, organisation, openInspect, diagnostic)
	return res.Billing, res.Grant, err
}

// ConnectExistingBrowserAuto signs in inside an isolated context in the user's
// running browser and discovers the default organisation and active projects
// automatically when organisation is empty.
func ConnectExistingBrowserAuto(ctx context.Context, directories []string, organisation string, openInspect func(context.Context) error, diagnostic io.Writer) (ConnectResult, error) {
	if organisation != "" && !organizationIDPattern.MatchString(organisation) {
		return ConnectResult{}, ErrWrongOrganization
	}
	address, err := waitForBrowserEndpoint(ctx, directories, openInspect, diagnostic)
	if err != nil {
		return ConnectResult{}, err
	}
	allocator, stop := remote.NewAllocator(ctx, address, remote.WithDialTimeout(90*time.Second))
	defer stop()
	browser, detach := chromedp.NewContext(allocator, chromedp.WithDetachOnCancel(), chromedp.WithErrorf(func(string, ...any) {}))
	defer detach()
	fmt.Fprintln(diagnostic, "If prompted, allow CQ to connect to your browser.")
	if _, err := chromedp.Targets(browser); err != nil {
		return ConnectResult{}, errors.New("could not connect to your browser; allow the browser connection and retry")
	}
	signIn, dispose, err := openPlatformSignInWindow(browser, billingPageURL)
	if err != nil {
		return ConnectResult{}, err
	}
	defer func() { _ = dispose() }()
	fmt.Fprintln(diagnostic, "Sign in to Platform in the window CQ opened.")
	tabCtx, detachTab := attachPlatformHandoffTab(browser, signIn)
	defer detachTab()
	observation, err := waitForPlatformGrant(tabCtx)
	if err != nil {
		return ConnectResult{}, err
	}
	details, err := OpenBillingSessionWithDetails(ctx, organisation, observation.AccessToken)
	if err != nil {
		return ConnectResult{}, err
	}
	if _, err := ReadDashboardSession(ctx, details.Organization, details.Session); err != nil {
		return ConnectResult{}, err
	}
	detachTab()
	if err := dispose(); err != nil {
		return ConnectResult{}, errors.New("could not close the isolated Platform sign-in window")
	}
	return ConnectResult{
		Billing:      details.Session,
		Organization: details.Organization,
		Email:        details.Email,
		Projects:     details.Projects,
		Grant:        observation.Refresh,
	}, nil
}

func platformChromeEndpoint(data []byte) (string, error) {
	fields := strings.Fields(string(data))
	if len(fields) != 2 || !chromeBrowserPath.MatchString(fields[1]) {
		return "", errors.New("invalid browser debugging endpoint")
	}
	port, err := strconv.Atoi(fields[0])
	if err != nil || port < 1 || port > 65535 {
		return "", errors.New("invalid browser debugging endpoint")
	}
	return fmt.Sprintf("ws://127.0.0.1:%d%s", port, fields[1]), nil
}

func waitForBrowserEndpoint(ctx context.Context, directories []string, openInspect func(context.Context) error, diagnostic io.Writer) (string, error) {
	warned := false
	for {
		var endpoint string
		for _, dir := range directories {
			file, err := os.Open(filepath.Join(dir, "DevToolsActivePort"))
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return "", errors.New("could not read the browser debugging endpoint")
			}
			data, err := httputil.ReadBodyLimit(file, 512)
			_ = file.Close()
			if err != nil {
				return "", errors.New("could not read the browser debugging endpoint")
			}
			if endpoint != "" {
				return "", errors.New("multiple browsers have debugging enabled; use --browser-data-dir to choose the browser for Platform sign-in")
			}
			if endpoint, err = platformChromeEndpoint(data); err != nil {
				return "", err
			}
		}
		if endpoint != "" {
			return endpoint, nil
		}
		if !warned {
			if err := openInspect(ctx); err != nil {
				fmt.Fprintln(diagnostic, err)
			} else {
				fmt.Fprintln(diagnostic, "Enable remote debugging on the browser settings page CQ opened.")
			}
			warned = true
		}
		if !waitForHandoffPoll(ctx) {
			return "", fmt.Errorf("waiting for browser permission: %w", ctx.Err())
		}
	}
}

func openPlatformSignInWindow(ctx context.Context, destination string) (target.ID, func() error, error) {
	browser := chromedp.FromContext(ctx).Browser
	private, err := cdp.Call(ctx, browser, target.CreateBrowserContext, target.CreateBrowserContextParams{DisposeOnDetach: new(true)})
	if err != nil || private.BrowserContextID == "" {
		return "", nil, errors.New("the browser could not create an isolated Platform sign-in window")
	}
	disposed := false
	dispose := func() error {
		if disposed {
			return nil
		}
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_, err := cdp.Call(cleanup, browser, target.DisposeBrowserContext, target.DisposeBrowserContextParams{BrowserContextID: private.BrowserContextID})
		disposed = err == nil
		return err
	}
	window, err := cdp.Call(ctx, browser, target.CreateTarget, target.CreateTargetParams{
		URL: destination, BrowserContextID: private.BrowserContextID, NewWindow: new(true),
	})
	if err != nil {
		_ = dispose()
		return "", nil, errors.New("could not open the isolated Platform sign-in window")
	}
	return window.TargetID, dispose, nil
}

func attachPlatformHandoffTab(browser context.Context, id target.ID) (context.Context, context.CancelFunc) {
	return chromedp.NewContext(browser, chromedp.WithTargetID(id), chromedp.WithDetachOnCancel(), chromedp.WithRuntimeDisabled())
}

func waitForPlatformGrant(ctx context.Context) (browserObservation, error) {
	arguments, _ := json.Marshal([]string{billingPageURL})
	script := "(" + handoffGrantScript + ")(..." + string(arguments) + ")"
	for {
		observation, err := chromedp.Run(ctx, chromedp.Evaluate[*browserObservation](script))
		if err == nil && observation != nil {
			subject, valid := ValidatePlatformAccess(observation.AccessToken, time.Now())
			observation.Refresh.Subject = subject
			if valid && observation.Refresh.Valid() {
				return *observation, nil
			}
		}
		if !waitForHandoffPoll(ctx) {
			return browserObservation{}, fmt.Errorf("%w: %w", ErrRenewalUnavailable, ctx.Err())
		}
	}
}

func waitForHandoffPoll(ctx context.Context) bool {
	timer := time.NewTimer(500 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
