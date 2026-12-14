package app

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/provider"
	"github.com/jacobcxdev/cq/internal/quota"
)

func TestBuildReportSingleProvider(t *testing.T) {
	now := time.Unix(1000, 0)
	fetched := map[provider.ID][]quota.Result{
		provider.Codex: {{Status: quota.StatusOK, Windows: map[quota.WindowName]quota.Window{
			quota.Window5Hour: {RemainingPct: 80, ResetAtUnix: 1000 + 9000},
		}}},
	}
	r := buildReport(now, []provider.ID{provider.Codex}, fetched, nil)
	if len(r.Providers) != 1 {
		t.Fatalf("providers = %d, want 1", len(r.Providers))
	}
	if r.Providers[0].Aggregate != nil {
		t.Fatal("single-account provider should not have aggregate")
	}
}

func TestBuildReportDropsChangedPortfolioDatesAcrossAccountAndPoolViews(t *testing.T) {
	start := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	reset := start.Add(48 * time.Hour)
	credit := start.Add(36 * time.Hour)
	p := &quota.WeeklyPlan{
		AsOf: start, Revision: 8, Accounts: []string{"a", "b"}, ResetAt: map[string]time.Time{"a": reset, "b": reset}, Until: reset,
		Event: "natural_weekly", CreditAccount: "b", CreditID: "old", CreditAt: credit,
		Expected: map[string][]quota.WeeklyBalancePoint{"a": {{At: start, Remaining: 30}}, "b": {{At: start, Remaining: 30}}},
	}
	var results []quota.Result
	for _, key := range p.Accounts {
		balance := 30
		if key == "a" {
			balance = 0
		}
		r := quota.Result{AccountKey: key, Plan: "pro", Status: quota.StatusOK, Windows: map[quota.WindowName]quota.Window{quota.Window7Day: {RemainingPct: balance, ResetAtUnix: reset.Unix()}},
			BankedResets: &quota.BankedResetForecast{WeeklyPlan: p, LastRedeemedAtUnix: start.Add(-24 * time.Hour).Unix()}}
		if key == "b" {
			r.BankedResets.ScheduledAtUnix = []int64{credit.Unix()}
		}
		results = append(results, r)
	}
	report := buildReport(start.Add(time.Minute), []provider.ID{provider.Codex}, map[provider.ID][]quota.Result{provider.Codex: results}, nil)
	AddProxyEligibility(&report, provider.Codex, func(r quota.Result) bool { return r.AccountKey == "b" })
	pr := report.Providers[0]
	if got := pr.Results[1].BankedResets; len(got.ScheduledAtUnix) != 0 || got.LastRedeemedAtUnix == 0 {
		t.Errorf("account kept the obsolete date or dropped confirmed history: %+v", got)
	}
	if p := pr.ProxyEligibility.Aggregate.Windows[quota.Window7Day].WeeklyPlan; p == nil || !p.LimitedScope || p.CreditID != "" {
		t.Errorf("pool projected a grant against a contradicted portfolio: %+v", p)
	}
	if len(results[1].BankedResets.ScheduledAtUnix) != 1 {
		t.Fatal("report changed the input forecast")
	}
	// A fixed pending purchase is still scheduled when the balance changes.
	p.PinnedCreditAccount, p.PinnedCreditID, p.PinnedCreditAt = "b", "manual", credit
	report = buildReport(start.Add(time.Minute), []provider.ID{provider.Codex}, map[provider.ID][]quota.Result{provider.Codex: results}, nil)
	AddProxyEligibility(&report, provider.Codex, func(r quota.Result) bool { return r.AccountKey == "b" })
	pr = report.Providers[0]
	for _, view := range []*AggregateReport{pr.Aggregate, pr.ProxyEligibility.Aggregate} {
		plan := view.Windows[quota.Window7Day].WeeklyPlan
		if plan == nil || !plan.PinnedCreditAt.Equal(credit) || plan.PinnedCreditID != "manual" || plan.CreditID != "" {
			t.Errorf("fresh balance must preserve confirmed pin and discard conditional credit: %+v", plan)
		}
	}
}

func TestBuildReportClaudeAggregate(t *testing.T) {
	now := time.Unix(1000, 0)
	fetched := map[provider.ID][]quota.Result{
		provider.Claude: {
			{Status: quota.StatusOK, RateLimitTier: "default_claude_max_20x",
				Windows: map[quota.WindowName]quota.Window{
					quota.Window5Hour: {RemainingPct: 50, ResetAtUnix: 1000 + 9000},
				}},
			{Status: quota.StatusOK, RateLimitTier: "default_claude_max_20x",
				Windows: map[quota.WindowName]quota.Window{
					quota.Window5Hour: {RemainingPct: 80, ResetAtUnix: 1000 + 9000},
				}},
		},
	}
	r := buildReport(now, []provider.ID{provider.Claude}, fetched, nil)
	if r.Providers[0].Aggregate == nil {
		t.Fatal("Claude with 2 accounts should have aggregate")
	}
	if len(r.Providers[0].Aggregate.Windows) == 0 {
		t.Fatal("aggregate should have windows")
	}
}

func TestAddProxyEligibilityKeepsDiscoveredAndEligibleAggregatesDistinct(t *testing.T) {
	now := time.Unix(1_000, 0)
	results := []quota.Result{
		{Status: quota.StatusOK, AccountID: "excluded", RateLimitTier: "codex_pro_20x", Windows: map[quota.WindowName]quota.Window{
			quota.Window7Day: {RemainingPct: 97, ResetAtUnix: now.Unix() + 302_400},
		}},
		{Status: quota.StatusOK, AccountID: "eligible-a", RateLimitTier: "codex_pro_20x", Windows: map[quota.WindowName]quota.Window{
			quota.Window7Day: {RemainingPct: 54, ResetAtUnix: now.Unix() + 302_400},
		}},
		{Status: quota.StatusOK, AccountID: "eligible-b", RateLimitTier: "codex_pro_20x", Windows: map[quota.WindowName]quota.Window{
			quota.Window7Day: {RemainingPct: 55, ResetAtUnix: now.Unix() + 302_400},
		}},
	}
	report := buildReport(now, []provider.ID{provider.Codex}, map[provider.ID][]quota.Result{provider.Codex: results}, nil)

	AddProxyEligibility(&report, provider.Codex, func(result quota.Result) bool {
		return result.AccountID != "excluded"
	})

	got := report.Providers[0]
	if got.Aggregate.Windows[quota.Window7Day].RemainingPct != 69 {
		t.Fatalf("discovered remaining = %d, want 69", got.Aggregate.Windows[quota.Window7Day].RemainingPct)
	}
	if got.ProxyEligibility == nil {
		t.Fatal("proxy eligibility missing")
	}
	if got.ProxyEligibility.DiscoveredCount != 3 || got.ProxyEligibility.EligibleCount != 2 || got.ProxyEligibility.ExcludedCount != 1 {
		t.Fatalf("proxy eligibility counts = %#v", got.ProxyEligibility)
	}
	if got.ProxyEligibility.Aggregate == nil {
		t.Fatal("proxy-eligible aggregate missing")
	}
	if remaining := got.ProxyEligibility.Aggregate.Windows[quota.Window7Day].RemainingPct; remaining != 55 {
		t.Fatalf("proxy-eligible remaining = %d, want 55", remaining)
	}
}

func TestBuildReportAlphabetisesProvidersWithoutMutatingRequest(t *testing.T) {
	now := time.Unix(1000, 0)
	order := []provider.ID{provider.ZAI, provider.Grok, provider.Gemini, provider.Codex, provider.Claude}
	original := append([]provider.ID(nil), order...)
	fetched := map[provider.ID][]quota.Result{
		provider.Claude: {{Status: quota.StatusOK}},
		provider.Codex:  {{Status: quota.StatusOK}},
		provider.Gemini: {{Status: quota.StatusOK}},
	}
	r := buildReport(now, order, fetched, nil)
	for i, id := range []provider.ID{provider.Claude, provider.Codex, provider.Gemini, provider.Grok, provider.ZAI} {
		if order[i] != original[i] {
			t.Fatalf("request order mutated: %v", order)
		}
		if r.Providers[i].ID != id {
			t.Errorf("provider[%d] = %q, want %q", i, r.Providers[i].ID, id)
		}
	}
}

func TestBuildReportNoAggregateForSingleClaude(t *testing.T) {
	now := time.Unix(1000, 0)
	fetched := map[provider.ID][]quota.Result{
		provider.Claude: {{Status: quota.StatusOK}},
	}
	r := buildReport(now, []provider.ID{provider.Claude}, fetched, nil)
	if r.Providers[0].Aggregate != nil {
		t.Fatal("single Claude account should not have aggregate")
	}
}

func TestBuildReportAddsProviderAvailability(t *testing.T) {
	now := time.Unix(1000, 0)
	tests := []struct {
		name         string
		results      []quota.Result
		wantState    ProviderAvailabilityState
		wantReason   string
		wantMinPct   int
		wantResetIn  int64
		wantGuidance string
	}{
		{
			name:         "empty results",
			results:      nil,
			wantState:    ProviderAvailabilityExhausted,
			wantReason:   "unavailable",
			wantMinPct:   -1,
			wantGuidance: "cannot currently be assessed or used",
		},
		{
			name: "available",
			results: []quota.Result{{Status: quota.StatusOK, Windows: map[quota.WindowName]quota.Window{
				quota.Window5Hour: {RemainingPct: 80, ResetAtUnix: 1000 + 9000},
			}}},
			wantState:    ProviderAvailabilityAvailable,
			wantReason:   "healthy_quota",
			wantMinPct:   80,
			wantResetIn:  9000,
			wantGuidance: "available for normal work",
		},
		{
			name: "limited",
			results: []quota.Result{{Status: quota.StatusOK, Windows: map[quota.WindowName]quota.Window{
				quota.WindowName("5h:opus"): {RemainingPct: 5, ResetAtUnix: 1000 + 1800},
			}}},
			wantState:    ProviderAvailabilityLimited,
			wantReason:   "low_remaining_quota",
			wantMinPct:   5,
			wantResetIn:  1800,
			wantGuidance: "Use only for small, necessary, or user-approved work",
		},
		{
			name: "exhausted",
			results: []quota.Result{{Status: quota.StatusExhausted, Windows: map[quota.WindowName]quota.Window{
				quota.Window5Hour: {RemainingPct: 0, ResetAtUnix: 1000 + 600},
			}}},
			wantState:    ProviderAvailabilityExhausted,
			wantReason:   "exhausted_quota",
			wantMinPct:   0,
			wantResetIn:  600,
			wantGuidance: "Do not select it",
		},
		{
			name: "exhausted status overrides non-zero windows",
			results: []quota.Result{{Status: quota.StatusExhausted, Windows: map[quota.WindowName]quota.Window{
				quota.Window5Hour: {RemainingPct: 3, ResetAtUnix: 1000 + 600},
			}}},
			wantState:    ProviderAvailabilityExhausted,
			wantReason:   "exhausted_quota",
			wantMinPct:   0,
			wantResetIn:  600,
			wantGuidance: "Do not select it",
		},
		{
			name: "error only",
			results: []quota.Result{
				quota.ErrorResult("fetch_error", "boom", 0),
			},
			wantState:    ProviderAvailabilityExhausted,
			wantReason:   "unavailable",
			wantMinPct:   -1,
			wantGuidance: "cannot currently be assessed or used",
		},
		{
			name:         "unknown quota remains available",
			results:      []quota.Result{{Status: quota.StatusOK}},
			wantState:    ProviderAvailabilityAvailable,
			wantReason:   "unknown_quota",
			wantMinPct:   -1,
			wantGuidance: "available for normal work",
		},
		{
			name: "best routeable account beats active exhausted account",
			results: []quota.Result{
				{Active: true, Status: quota.StatusExhausted, Windows: map[quota.WindowName]quota.Window{
					quota.Window5Hour: {RemainingPct: 0, ResetAtUnix: 1000 + 600},
				}},
				{Status: quota.StatusOK, Windows: map[quota.WindowName]quota.Window{
					quota.Window5Hour: {RemainingPct: 40, ResetAtUnix: 1000 + 3600},
				}},
			},
			wantState:    ProviderAvailabilityAvailable,
			wantReason:   "healthy_quota",
			wantMinPct:   40,
			wantResetIn:  3600,
			wantGuidance: "available for normal work",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fetched := map[provider.ID][]quota.Result{provider.Codex: tt.results}

			r := buildReport(now, []provider.ID{provider.Codex}, fetched, nil)
			got := r.Providers[0].Availability

			if got.State != tt.wantState {
				t.Fatalf("availability state = %q, want %q", got.State, tt.wantState)
			}
			if got.Reason != tt.wantReason {
				t.Fatalf("availability reason = %q, want %q", got.Reason, tt.wantReason)
			}
			if got.MinRemainingPct != tt.wantMinPct {
				t.Fatalf("min remaining pct = %v, want %v", got.MinRemainingPct, tt.wantMinPct)
			}
			if got.ResetsInSeconds != tt.wantResetIn {
				t.Fatalf("resets in seconds = %d, want %d", got.ResetsInSeconds, tt.wantResetIn)
			}
			if !strings.Contains(got.Guidance, tt.wantGuidance) {
				t.Fatalf("guidance = %q, want to contain %q", got.Guidance, tt.wantGuidance)
			}
		})
	}
}

func TestNaturalSpendDeadlinesUseReportClock(t *testing.T) {
	now := time.Unix(1000, 0)
	fetched := map[provider.ID][]quota.Result{
		provider.Gemini: {{Status: quota.StatusOK, Windows: map[quota.WindowName]quota.Window{
			quota.Window5Hour: {RemainingPct: 80, ResetAtUnix: 1200},
			quota.Window7Day:  {RemainingPct: 33, ResetAtUnix: 1400},
		}}},
		provider.Claude: {
			{Status: quota.StatusOK, Windows: map[quota.WindowName]quota.Window{
				"7d:sonnet":  {RemainingPct: 30, ResetAtUnix: 1900},
				"7d:opus":    {RemainingPct: 70, ResetAtUnix: 1900},
				"7d:other":   {RemainingPct: 0, ResetAtUnix: 1500},
				"7d:elapsed": {RemainingPct: 50, ResetAtUnix: 1000},
			}},
			{Status: quota.StatusError, Windows: map[quota.WindowName]quota.Window{quota.Window5Hour: {RemainingPct: 50, ResetAtUnix: 1500}}},
			{Status: quota.StatusExhausted, Windows: map[quota.WindowName]quota.Window{
				quota.Window5Hour: {RemainingPct: 0, ResetAtUnix: 1600},
				quota.Window7Day:  {RemainingPct: 90, ResetAtUnix: 2000},
			}},
			{Status: quota.StatusOK, Windows: map[quota.WindowName]quota.Window{quota.Window5Hour: {RemainingPct: 50}}},
		},
	}
	report := buildReport(now, []provider.ID{provider.Gemini, provider.Claude}, fetched, nil)
	data, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Providers []struct {
			Results []struct {
				Spend *struct {
					Deadline int64 `json:"deadline_unix"`
					Windows  []string
					Reason   string
				} `json:"natural_spend"`
			}
		}
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	claude, gemini := got.Providers[0].Results, got.Providers[1].Results[0].Spend
	if gemini == nil || gemini.Deadline != 1400 || !slices.Equal(gemini.Windows, []string{"7d"}) || report.Providers[1].Aggregate != nil {
		t.Fatalf("single-account deadline = %+v", gemini)
	}
	if spend := claude[0].Spend; spend == nil || spend.Deadline != 1900 || !slices.Equal(spend.Windows, []string{"7d:opus", "7d:sonnet"}) {
		t.Fatalf("scoped deadlines = %+v", spend)
	}
	if claude[1].Spend != nil {
		t.Fatal("error received a deadline")
	}
	if spend := claude[2].Spend; spend == nil || spend.Reason != "depleted" || spend.Deadline != 0 || !slices.Equal(spend.Windows, []string{"5h"}) {
		t.Fatalf("blocked = %+v", spend)
	}
	if spend := claude[3].Spend; spend == nil || spend.Reason != "unknown" || spend.Deadline != 0 {
		t.Fatalf("undated = %+v", spend)
	}
	if fetched[provider.Gemini][0].NaturalSpend != nil {
		t.Fatal("report mutated quota observations")
	}
}

func TestNaturalSpendScopes(t *testing.T) {
	now := time.Unix(1000, 0)
	model := quota.Result{Status: quota.StatusOK, Windows: map[quota.WindowName]quota.Window{
		quota.WindowPro:   {RemainingPct: 0, ResetAtUnix: 1400},
		quota.WindowFlash: {RemainingPct: 60, ResetAtUnix: 1600},
	}}
	if got := naturalSpend(provider.Gemini, model, now); got == nil || got.DeadlineUnix != 1600 || !slices.Equal(got.Windows, []quota.WindowName{quota.WindowFlash}) {
		t.Fatalf("independent models = %+v", got)
	}
	model.Windows[quota.WindowFlash] = quota.Window{RemainingPct: 0, ResetAtUnix: 1600}
	if got := naturalSpend(provider.Gemini, model, now); got == nil || got.Reason != "depleted" || len(got.Windows) != 2 {
		t.Fatalf("all models exhausted = %+v", got)
	}
	usage := quota.Result{Status: quota.StatusOK, Windows: map[quota.WindowName]quota.Window{
		quota.Window7Day:  {RemainingPct: 40, ResetAtUnix: 2200},
		quota.Window5Hour: {RemainingPct: 80, ResetAtUnix: 1200},
		"monthly:mcp":     {RemainingPct: 0, ResetAtUnix: 1900},
	}}
	if got := naturalSpend(provider.ZAI, usage, now); got == nil || got.DeadlineUnix != 1200 || !slices.Equal(got.Windows, []quota.WindowName{quota.Window5Hour}) {
		t.Fatalf("coding allowance = %+v", got)
	}
	delete(usage.Windows, quota.Window5Hour)
	if got := naturalSpend(provider.ZAI, usage, now); got == nil || got.DeadlineUnix != 2200 {
		t.Fatalf("weekly deadline lost on short rollover = %+v", got)
	}
}
