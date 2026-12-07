package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"time"

	"github.com/jacobcxdev/cq/internal/platformcredits"
)

type platformCreditSession struct {
	Version        int                           `json:"version"`
	Billing        string                        `json:"billing"`
	Grant          *platformcredits.RefreshGrant `json:"grant,omitempty"`
	RefreshPending bool                          `json:"refresh_pending,omitempty"`
	RetryAfter     time.Time                     `json:"retry_after,omitzero"`
}

func enrolPlatformCreditSession(ctx context.Context, executable, dir, org, clearance string) (platformCreditSession, error) {
	profile, err := os.MkdirTemp(dir, "enrol-")
	if err != nil {
		return platformCreditSession{}, errors.New("could not create an isolated Platform sign-in directory")
	}
	billing, grant, connectErr := platformcredits.ConnectRenewableDashboardSessionWithClearance(ctx, executable, profile, org, clearance)
	// Close the enrolment browser and retire its temporary profile before CQ
	// takes ownership of the refresh credential.
	if err := os.RemoveAll(profile); err != nil {
		return platformCreditSession{}, errors.New("could not retire the isolated Platform sign-in directory")
	}
	if connectErr != nil {
		return platformCreditSession{}, connectErr
	}
	if !grant.Valid() {
		return platformCreditSession{}, errors.New("the Platform sign-in did not provide a usable refresh credential")
	}
	return platformCreditSession{Version: 1, Billing: billing, Grant: &grant}, nil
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
