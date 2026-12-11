package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/jacobcxdev/cq/internal/auth"
	"github.com/jacobcxdev/cq/internal/platformcredits"
)

type platformCreditSession struct {
	Version        int                           `json:"version"`
	Billing        string                        `json:"billing"`
	Grant          *platformcredits.RefreshGrant `json:"grant,omitempty"`
	RefreshPending bool                          `json:"refresh_pending,omitempty"`
	RetryAfter     time.Time                     `json:"retry_after,omitzero"`

	// Ephemeral enrolment details discovered during connect; never persisted to Keychain.
	discoveredOrg      string                            `json:"-"`
	discoveredEmail    string                            `json:"-"`
	discoveredProjects []platformcredits.PlatformProject `json:"-"`
}

func enrolExistingPlatformBrowser(ctx context.Context, directory, org string, diagnostic io.Writer) (platformCreditSession, error) {
	directories := []string{directory}
	browser := auth.ChromiumBrowser(auth.DefaultBrowserID(ctx))
	if directory == "" {
		var err error
		directories, err = platformBrowserDataDirectories()
		if err != nil {
			return platformCreditSession{}, err
		}
		for _, candidate := range directories {
			if browser != "" && auth.ChromiumBrowser(candidate) == browser {
				directories = []string{candidate}
				break
			}
		}
	} else if chosen := auth.ChromiumBrowser(directory); chosen != "" {
		browser = chosen
	}
	res, err := platformcredits.ConnectExistingBrowserAuto(ctx, directories, org, func(ctx context.Context) error {
		return auth.OpenBrowserRemoteInspect(ctx, browser)
	}, diagnostic)
	if err != nil {
		return platformCreditSession{}, err
	}
	grant := res.Grant
	return platformCreditSession{
		Version:            1,
		Billing:            res.Billing,
		Grant:              &grant,
		discoveredOrg:      res.Organization,
		discoveredEmail:    res.Email,
		discoveredProjects: res.Projects,
	}, nil
}

func platformBrowserDataDirectories() ([]string, error) {
	var root string
	var relative []string
	switch runtime.GOOS {
	case "darwin":
		home, err := os.UserHomeDir()
		if err == nil {
			root = filepath.Join(home, "Library", "Application Support")
		}
		relative = []string{"Dia/User Data", "Google/Chrome", "Microsoft Edge"}
	case "windows":
		root = os.Getenv("LOCALAPPDATA")
		relative = []string{"Google/Chrome/User Data", "Microsoft/Edge/User Data"}
	case "linux":
		root, _ = os.UserConfigDir()
		relative = []string{"google-chrome", "chromium", "microsoft-edge"}
	}
	if !filepath.IsAbs(root) {
		return nil, errors.New("could not find browser data; specify --browser-data-dir")
	}
	directories := make([]string, 0, len(relative))
	for _, dir := range relative {
		directories = append(directories, filepath.Join(root, filepath.FromSlash(dir)))
	}
	return directories, nil
}

func enrolPlatformCreditSession(ctx context.Context, executable, dir, org, clearance string) (platformCreditSession, error) {
	profile, err := os.MkdirTemp(dir, "enrol-")
	if err != nil {
		return platformCreditSession{}, errors.New("could not create an isolated Platform sign-in directory")
	}
	res, connectErr := platformcredits.ConnectRenewableDashboardSessionAuto(ctx, executable, profile, org, clearance)
	// Close the enrolment browser and retire its temporary profile before CQ
	// takes ownership of the refresh credential.
	if err := os.RemoveAll(profile); err != nil {
		return platformCreditSession{}, errors.New("could not retire the isolated Platform sign-in directory")
	}
	if connectErr != nil {
		return platformCreditSession{}, connectErr
	}
	if !res.Grant.Valid() {
		return platformCreditSession{}, errors.New("the Platform sign-in did not provide a usable refresh credential")
	}
	grant := res.Grant
	return platformCreditSession{
		Version:            1,
		Billing:            res.Billing,
		Grant:              &grant,
		discoveredOrg:      res.Organization,
		discoveredEmail:    res.Email,
		discoveredProjects: res.Projects,
	}, nil
}

func decodePlatformCreditSession(value string) (platformCreditSession, error) {
	if strings.TrimSpace(value) != "" && !strings.HasPrefix(strings.TrimSpace(value), "{") {
		return platformCreditSession{Version: 1, Billing: value}, nil
	}
	var session platformCreditSession
	if json.Unmarshal([]byte(value), &session) != nil || session.Version != 1 || session.Billing == "" ||
		(session.Grant != nil && !session.Grant.Valid()) {
		return platformCreditSession{}, errors.New("invalid Platform billing session in the system credential store")
	}
	return session, nil
}

func (p platformCreditProfiles) saveCreditSession(scope string, state platformCreditSession) error {
	data, err := json.Marshal(state)
	if err != nil || p.storeSession(scope, string(data)) != nil {
		return errors.New("could not store Platform billing session in the system credential store")
	}
	return nil
}

// renewCreditSession runs under the profile lock. An interrupted refresh may
// have consumed its credential, so publish intent before making the request.
func (p platformCreditProfiles) renewCreditSession(ctx context.Context, profile string, account platformCreditAccount, scope string, state platformCreditSession) (platformCreditResult, error) {
	unavailable := platformCreditResult{Profile: profile, Status: "unavailable"}
	state.RefreshPending = true
	if err := p.saveCreditSession(scope, state); err != nil {
		return unavailable, err
	}
	grant, access, err := p.rotateGrant(ctx, *state.Grant)
	if errors.Is(err, platformcredits.ErrLoginRequired) {
		state.Grant = nil
		state.RefreshPending = false
		return platformCreditResult{Profile: profile, Status: "sign_in_required"}, p.saveCreditSession(scope, state)
	}
	if err != nil {
		return unavailable, nil
	}
	state.Grant = &grant
	state.RefreshPending = false
	// A failing Billing request must not cause a new OAuth rotation for every
	// incoming fallback request during a service outage.
	state.RetryAfter = time.Now().Add(time.Minute)
	if err := p.saveCreditSession(scope, state); err != nil {
		return unavailable, err
	}
	billing, err := p.openSession(ctx, account.Organization, access)
	if err != nil {
		return unavailable, nil
	}
	result := p.collect(ctx, profile, account, billing)
	if result.Reading == nil {
		return result, nil
	}
	state.Billing = billing
	state.RetryAfter = time.Time{}
	if err := p.saveCreditSession(scope, state); err != nil {
		return unavailable, err
	}
	return result, nil
}
