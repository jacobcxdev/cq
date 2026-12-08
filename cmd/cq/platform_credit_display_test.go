package main

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/app"
	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/platformcredits"
	"github.com/jacobcxdev/cq/internal/provider"
	codexprov "github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/quota"
	gokeyring "github.com/zalando/go-keyring"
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
	observation := func(subject, org string, available, granted int64, observed time.Time) platformCreditResult {
		return platformCreditResult{Subject: subject, Status: "available", Reading: &platformcredits.Reading{
			Organization: org, AvailableMicros: available, GrantedMicros: granted, ObservedAt: observed,
		}}
	}
	enrichCodexPlatformCreditDisplay(&report, roster, func() ([]platformCreditResult, error) {
		return []platformCreditResult{
			observation("one", "org-shared", 20_000_000, 25_000_000, now.Add(-time.Second)),
			observation("two", "org-shared", 18_000_000, 60_000_000, now),
			observation("one", "org-separate", 75_000_000, 100_000_000, now),
			observation("three", "org-empty", 0, 40_000_000, now),
			observation("two", "org-stale", 50_000_000, 50_000_000, now.Add(-platformCreditDisplayAge)),
			observation("invisible", "org-outside", 99_000_000, 100_000_000, now),
			observation("ambiguous", "org-ambiguous", 99_000_000, 100_000_000, now),
			{Profile: "one", Status: "sign_in_required"},
		}, nil
	})
	got := report.Providers[0].CodexAPICredits
	if got == nil {
		t.Fatal("Platform display missing")
	}
	if got.Total != (app.CodexAPICreditBalance{AvailableMicros: 93_000_000, GrantedMicros: 200_000_000}) || len(got.Accounts) != 3 ||
		got.Accounts["one@example.com"] != (app.CodexAPICreditBalance{AvailableMicros: 93_000_000, GrantedMicros: 160_000_000}) ||
		got.Accounts["two@example.com"] != (app.CodexAPICreditBalance{AvailableMicros: 18_000_000, GrantedMicros: 60_000_000}) ||
		got.Accounts["three@example.com"] != (app.CodexAPICreditBalance{GrantedMicros: 40_000_000}) {
		t.Fatalf("unexpected Platform display: %+v", got)
	}
	if report.Providers[1].CodexAPICredits != nil {
		t.Fatal("Platform credit leaked into another provider display")
	}
}

func TestCodexPlatformCreditDisplaySkipsUnverifiedRoster(t *testing.T) {
	report := app.Report{Providers: []app.ProviderReport{{ID: provider.Codex, Results: []quota.Result{{Email: "one@example.com"}}}}}
	roster := []codexprov.RoutingAccount{{Email: "one@example.com"}}
	enrichCodexPlatformCreditDisplay(&report, roster, func() ([]platformCreditResult, error) {
		t.Fatal("the display tried to load a balance without a verified account")
		return nil, nil
	})
	if report.Providers[0].CodexAPICredits != nil {
		t.Fatal("an unverified balance was published")
	}
}

func TestPlatformCreditDisplayUsesSnapshotWithoutBillingAccess(t *testing.T) {
	root := filepath.Join(t.TempDir(), "platform-credits")
	profiles := testHeadlessPlatformProfiles(t, root)
	readDisplay := func() []platformCreditResult {
		t.Helper()
		got, err := profiles.readDisplayObservations()
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := readDisplay(); len(got) != 0 {
		t.Fatalf("cold display returned %d observations", len(got))
	}

	const subject = "auth0|personal"
	profiles.connectSession = func(context.Context, string, string, string, string) (platformCreditSession, error) {
		grant := platformcredits.RefreshGrant{Mode: "sdk", Token: "fixture-refresh-credential", Subject: subject}
		return platformCreditSession{Version: 1, Billing: "fixture-billing-session", Grant: &grant}, nil
	}
	balance := int64(2_000_000)
	profiles.readSession = func(_ context.Context, org, _ string) (platformcredits.Reading, error) {
		return platformcredits.Reading{
			Organization: org, AvailableMicros: balance, GrantedMicros: 10_000_000, ObservedAt: time.Now(),
		}, nil
	}
	if _, err := profiles.connect(t.Context(), "personal", "org-personal", filepath.Join(root, "browser"), "", "", io.Discard); err != nil {
		t.Fatal(err)
	}
	assertBalance := func(want int64) {
		t.Helper()
		got := readDisplay()
		if len(got) != 1 || got[0].Subject != subject || got[0].Reading.AvailableMicros != want ||
			got[0].Reading.GrantedMicros != 10_000_000 {
			t.Fatalf("display observations = %+v, want balance %d", got, want)
		}
	}
	assertBalance(2_000_000)

	// The direct read used by fallback gets live data even with a warm snapshot.
	balance = 1_000_000
	if live, err := profiles.readProfile(t.Context(), "personal"); err != nil || live.Reading == nil || live.Reading.AvailableMicros != balance {
		t.Fatalf("live read = %+v, %v", live, err)
	}
	assertBalance(2_000_000)
	if _, err := profiles.read(t.Context(), ""); err != nil {
		t.Fatal(err)
	}
	assertBalance(1_000_000)

	lock, err := fsutil.AcquireExclusiveLock(profiles.fs, filepath.Join(root, "profile-personal", "profile.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	profiles.loadSession = func(string) (string, error) {
		t.Fatal("display accessed the system credential store")
		return "", nil
	}
	profiles.readSession = func(context.Context, string, string) (platformcredits.Reading, error) {
		t.Fatal("display contacted the billing endpoint")
		return platformcredits.Reading{}, nil
	}
	assertBalance(1_000_000)

	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	profiles.loadSession = func(string) (string, error) { return "", errors.New("temporary credential-store failure") }
	if _, err := profiles.read(t.Context(), ""); err != nil {
		t.Fatal(err)
	}
	assertBalance(1_000_000)

	profiles.loadSession = func(string) (string, error) { return "", gokeyring.ErrNotFound }
	if _, err := profiles.read(t.Context(), ""); err != nil {
		t.Fatal(err)
	}
	if got := readDisplay(); len(got) != 0 {
		t.Fatalf("revoked profile left %d observations", len(got))
	}
}

func TestPlatformCreditDisplayAgeAndGrantExpiry(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name     string
		observed time.Time
		expiry   time.Time
		display  bool
	}{
		{name: "display extends beyond live spending age", observed: now.Add(-30 * time.Minute), expiry: now.Add(time.Hour), display: true},
		{name: "old observation", observed: now.Add(-platformCreditDisplayAge), expiry: now.Add(time.Hour)},
		{name: "future observation", observed: now.Add(time.Second), expiry: now.Add(time.Hour)},
		{name: "expired grant", observed: now.Add(-time.Second), expiry: now},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reading := platformcredits.Reading{
				Organization: "org-personal", ObservedAt: tc.observed, ExpiresAt: tc.expiry, AvailableMicros: 1_000_000,
			}
			got := codexDisplayBalances(map[string]string{"sub": "one@example.com"},
				[]platformCreditResult{{Subject: "sub", Status: "available", Reading: &reading}}, now)
			if (got != nil) != tc.display {
				t.Fatalf("display = %+v, want visible = %t", got, tc.display)
			}
			if validFallbackReading(reading, now) {
				t.Fatal("display freshness relaxed the live fallback requirement")
			}
		})
	}
}
