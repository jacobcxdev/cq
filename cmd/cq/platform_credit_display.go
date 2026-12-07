package main

import (
	"context"
	"strings"
	"time"

	"github.com/jacobcxdev/cq/internal/app"
	"github.com/jacobcxdev/cq/internal/platformcredits"
	"github.com/jacobcxdev/cq/internal/provider"
	codexprov "github.com/jacobcxdev/cq/internal/provider/codex"
)

func enrichCodexPlatformCreditDisplay(ctx context.Context, report *app.Report, roster []codexprov.RoutingAccount, read func(context.Context, string) ([]platformCreditResult, error)) {
	for i := range report.Providers {
		display := &report.Providers[i]
		if display.ID != provider.Codex {
			continue
		}
		owners := codexCreditDisplayOwners(display, roster)
		if len(owners) == 0 {
			return
		}
		observations, err := read(ctx, "")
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
		if email == "" || observation.Status != "available" || reading == nil || reading.AvailableMicros < 0 ||
			!platformCreditOrganization.MatchString(reading.Organization) || !platformCreditReadingFresh(*reading, now) {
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
	result := &app.CodexAPICreditDisplay{AccountMicros: make(map[string]int64)}
	for _, organisation := range organisations {
		result.TotalMicros += organisation.reading.AvailableMicros
		for email := range organisation.accounts {
			result.AccountMicros[email] += organisation.reading.AvailableMicros
		}
	}
	return result
}
