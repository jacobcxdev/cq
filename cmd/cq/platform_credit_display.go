package main

import (
	"context"
	"encoding/json"
	"math"
	"path/filepath"
	"strings"
	"time"

	"github.com/jacobcxdev/cq/internal/app"
	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/platformcredits"
	"github.com/jacobcxdev/cq/internal/provider"
	codexprov "github.com/jacobcxdev/cq/internal/provider/codex"
)

// Allow a five-minute grace period over the proxy's refresh interval.
// The shorter live reading age still applies at the billing and spending boundaries.
const platformCreditDisplayRefreshInterval = 30 * time.Minute
const platformCreditDisplayAge = 35 * time.Minute
const platformCreditDisplayFile = "display.json"

type platformCreditDisplayObservation struct {
	Subject string `json:"subject"`
	platformcredits.Reading
	GrantedMicros int64 `json:"granted_micros"`
}

// The profile lock serialises writes from connect and explicit or scheduled reads.
// Definitive profile failures clear the observation. A transient outage leaves
// the last verified balance available until its normal expiry.
func (p platformCreditProfiles) storeDisplayObservation(dir string, result platformCreditResult) {
	var observation *platformCreditDisplayObservation
	switch result.Status {
	case "available":
		if result.Subject != "" && result.Reading != nil {
			observation = &platformCreditDisplayObservation{
				Subject: result.Subject, Reading: *result.Reading, GrantedMicros: result.Reading.GrantedMicros,
			}
		}
	case "sign_in_required", "wrong_organisation":
	default:
		return
	}
	if data, err := json.Marshal(observation); err == nil {
		_ = fsutil.SecureAtomicWrite(p.fs, filepath.Join(dir, platformCreditDisplayFile), data)
	}
}

// readDisplayObservations only reads private files. It can read an existing
// snapshot while the billing session owner is renewing or verifying a profile.
func (p platformCreditProfiles) readDisplayObservations() ([]platformCreditResult, error) {
	profiles, err := p.listProfiles()
	if err != nil {
		return nil, err
	}
	var observations []platformCreditResult
	for _, profile := range profiles {
		dir := filepath.Join(p.root, platformCreditProfilePrefix+profile)
		data, err := fsutil.ReadSecureFile(p.fs, filepath.Join(dir, platformCreditDisplayFile), 4096)
		if err != nil {
			continue
		}
		var observation platformCreditDisplayObservation
		if json.Unmarshal(data, &observation) != nil || observation.Subject == "" {
			continue
		}
		account, err := loadPlatformCreditAccount(p.fs, filepath.Join(dir, "account.json"))
		if err != nil || account.Organization != observation.Organization {
			continue
		}
		observation.Reading.GrantedMicros = observation.GrantedMicros
		observations = append(observations, platformCreditResult{
			Profile: profile, Status: "available", Reading: &observation.Reading, Subject: observation.Subject,
		})
	}
	return observations, nil
}

func (p platformCreditProfiles) refreshDisplayObservations(ctx context.Context) {
	ticker := time.NewTicker(platformCreditDisplayRefreshInterval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		readCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
		_, _ = p.read(readCtx, "")
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func enrichCodexPlatformCreditDisplay(report *app.Report, roster []codexprov.RoutingAccount, read func() ([]platformCreditResult, error)) {
	for i := range report.Providers {
		display := &report.Providers[i]
		if display.ID != provider.Codex {
			continue
		}
		owners := codexCreditDisplayOwners(display, roster)
		if len(owners) == 0 {
			return
		}
		observations, err := read()
		if err != nil {
			return
		}
		display.CodexAPICredits = codexDisplayBalances(owners, observations, time.Now())
		return
	}
}

// Only associate Platform grants with an unambiguous, visible native account.
// Profile names and subscription workspace IDs are not identity attestations.
func codexCreditDisplayOwners(report *app.ProviderReport, roster []codexprov.RoutingAccount) map[string]string {
	visible := make(map[string]int, len(report.Results))
	for _, result := range report.Results {
		visible[strings.ToLower(strings.TrimSpace(result.Email))]++
	}
	byEmail := make(map[string]string, len(roster))
	for _, account := range roster {
		email := strings.ToLower(strings.TrimSpace(account.Email))
		if email == "" || visible[email] != 1 || account.Subject == "" {
			continue
		}
		if previous, seen := byEmail[email]; seen && previous != account.Subject {
			byEmail[email] = ""
		} else {
			byEmail[email] = account.Subject
		}
	}
	owners := make(map[string]string, len(byEmail))
	for email, subject := range byEmail {
		if subject == "" {
			continue
		}
		if previous, exists := owners[subject]; exists && previous != email {
			owners[subject] = ""
		} else {
			owners[subject] = email
		}
	}
	for subject, email := range owners {
		if email == "" {
			delete(owners, subject)
		}
	}
	return owners
}

func codexDisplayBalances(owners map[string]string, observations []platformCreditResult, now time.Time) *app.CodexAPICreditDisplay {
	type organisationBalance struct {
		reading  platformcredits.Reading
		accounts map[string]bool
	}
	organisations := make(map[string]organisationBalance)
	for _, observation := range observations {
		email := owners[observation.Subject]
		reading := observation.Reading
		if email == "" || observation.Status != "available" || reading == nil || reading.AvailableMicros < 0 || reading.GrantedMicros < 0 ||
			!platformCreditOrganization.MatchString(reading.Organization) ||
			!reading.ObservedAt.After(now.Add(-platformCreditDisplayAge)) || reading.ObservedAt.After(now) ||
			(!reading.ExpiresAt.IsZero() && !reading.ExpiresAt.After(now)) {
			continue
		}
		org := organisations[reading.Organization]
		if org.accounts == nil {
			org.accounts = make(map[string]bool)
			org.reading = *reading
		} else if reading.ObservedAt.After(org.reading.ObservedAt) ||
			(reading.ObservedAt.Equal(org.reading.ObservedAt) && reading.AvailableMicros < org.reading.AvailableMicros) {
			org.reading = *reading
		}
		org.accounts[email] = true
		organisations[reading.Organization] = org
	}
	if len(organisations) == 0 {
		return nil
	}
	result := &app.CodexAPICreditDisplay{Accounts: make(map[string]app.CodexAPICreditBalance)}
	for _, organisation := range organisations {
		available, granted := organisation.reading.AvailableMicros, organisation.reading.GrantedMicros
		if available > math.MaxInt64-result.Total.AvailableMicros || granted > math.MaxInt64-result.Total.GrantedMicros {
			return nil
		}
		result.Total.AvailableMicros += available
		result.Total.GrantedMicros += granted
		for email := range organisation.accounts {
			balance := result.Accounts[email]
			balance.AvailableMicros += available
			balance.GrantedMicros += granted
			result.Accounts[email] = balance
		}
	}
	return result
}
