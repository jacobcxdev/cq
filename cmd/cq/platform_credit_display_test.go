package main

import (
	"context"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/app"
	"github.com/jacobcxdev/cq/internal/platformcredits"
	"github.com/jacobcxdev/cq/internal/provider"
	codexprov "github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/quota"
)

func TestCodexPlatformCreditDisplayCountsDistinctOrganisations(t *testing.T) {
	now := time.Now()
	report := app.Report{Providers: []app.ProviderReport{
		{ID: provider.Codex, Results: []quota.Result{
			{Email: "one@example.com"}, {Email: "two@example.com"}, {Email: "three@example.com"},
			{Email: "ambiguous@example.com"}, {Email: "AMBIGUOUS@example.com"},
		}},
		{ID: provider.Claude, Results: []quota.Result{{Email: "one@example.com"}}},
	}}
	roster := []codexprov.RoutingAccount{
		{Email: " ONE@example.com ", Subject: "one"}, {Email: "two@example.com", Subject: "two"},
		{Email: "three@example.com", Subject: "three"}, {Email: "ambiguous@example.com", Subject: "ambiguous"},
		{Email: "invisible@example.com", Subject: "invisible"},
	}
	observation := func(subject, org string, micros int64, observed time.Time) platformCreditResult {
		return platformCreditResult{Subject: subject, Status: "available", Reading: &platformcredits.Reading{
			Organization: org, AvailableMicros: micros, ObservedAt: observed,
		}}
	}
	enrichCodexPlatformCreditDisplay(t.Context(), &report, roster, func(context.Context, string) ([]platformCreditResult, error) {
		return []platformCreditResult{
			observation("one", "org-shared", 20_000_000, now.Add(-time.Second)),
			observation("two", "org-shared", 18_000_000, now),
			observation("one", "org-separate", 75_000_000, now),
			observation("three", "org-empty", 0, now),
			observation("two", "org-stale", 50_000_000, now.Add(-2*time.Minute)),
			observation("invisible", "org-outside", 99_000_000, now),
			observation("ambiguous", "org-ambiguous", 99_000_000, now),
			{Profile: "one", Status: "sign_in_required"},
		}, nil
	})
	got := report.Providers[0].CodexAPICredits
	if got == nil {
		t.Fatal("Platform display missing")
	}
	zero, knownEmpty := got.AccountMicros["three@example.com"]
	if got.TotalMicros != 93_000_000 || len(got.AccountMicros) != 3 ||
		got.AccountMicros["one@example.com"] != 93_000_000 || got.AccountMicros["two@example.com"] != 18_000_000 ||
		!knownEmpty || zero != 0 {
		t.Fatalf("unexpected Platform display: %+v", got)
	}
	if report.Providers[1].CodexAPICredits != nil {
		t.Fatal("Platform credit leaked into another provider display")
	}
}

func TestCodexPlatformCreditDisplaySkipsUnverifiedRoster(t *testing.T) {
	report := app.Report{Providers: []app.ProviderReport{{ID: provider.Codex, Results: []quota.Result{{Email: "one@example.com"}}}}}
	roster := []codexprov.RoutingAccount{{Email: "one@example.com"}}
	enrichCodexPlatformCreditDisplay(t.Context(), &report, roster, func(context.Context, string) ([]platformCreditResult, error) {
		t.Fatal("the display tried to fetch balances without a verified account")
		return nil, nil
	})
	if report.Providers[0].CodexAPICredits != nil {
		t.Fatal("an unverified balance was published")
	}
}
