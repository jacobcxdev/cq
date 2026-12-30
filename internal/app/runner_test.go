package app

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/history"
	"github.com/jacobcxdev/cq/internal/provider"
	codexprov "github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/quota"
)

// fixedClock implements Clock with a fixed time.
type fixedClock time.Time

func (c fixedClock) Now() time.Time { return time.Time(c) }

// mockProvider implements provider.Provider.
type mockProvider struct {
	id         provider.ID // used in struct literals for clarity; not part of the interface
	results    []quota.Result
	err        error
	called     bool
	discovered []provider.Account
}

type blockingProvider struct {
	id      provider.ID
	started chan<- provider.ID
	release <-chan struct{}
}

func (p *blockingProvider) Fetch(_ context.Context, _ time.Time) ([]quota.Result, error) {
	p.started <- p.id
	<-p.release
	return []quota.Result{{Status: quota.StatusOK}}, nil
}

func (m *mockProvider) Fetch(_ context.Context, _ time.Time) ([]quota.Result, error) {
	m.called = true
	return m.results, m.err
}

func (m *mockProvider) DiscoverAccounts(_ context.Context) ([]provider.Account, error) {
	return m.discovered, nil
}

// mockCache implements Cache.
type mockCache struct {
	data   map[string][]quota.Result
	putErr error
	getErr error
	ageVal time.Duration
	ageOK  bool
}

type captureHistory struct {
	results map[string][]quota.Result
}

func (h *captureHistory) UpdateAndGetEstimates(_ context.Context, results map[string][]quota.Result, _ int64) (history.BurnRates, history.RateEstimates, error) {
	h.results = results
	return nil, nil, nil
}

func (c *mockCache) Get(_ context.Context, id string) ([]quota.Result, bool, error) {
	if c.getErr != nil {
		return nil, false, c.getErr
	}
	if r, ok := c.data[id]; ok {
		return r, true, nil
	}
	return nil, false, nil
}

func (c *mockCache) Age(_ context.Context, _ string) (time.Duration, bool) {
	return c.ageVal, c.ageOK
}

func (c *mockCache) Put(_ context.Context, id string, results []quota.Result) error {
	if c.putErr != nil {
		return c.putErr
	}
	c.data[id] = results
	return nil
}

func (c *mockCache) Delete(_ context.Context, id string) error {
	delete(c.data, id)
	return nil
}

// captureRenderer implements Renderer, storing the last rendered report.
type captureRenderer struct{ report Report }

func (r *captureRenderer) Render(_ context.Context, report Report) error {
	r.report = report
	return nil
}

func TestRunnerRun(t *testing.T) {
	p := &mockProvider{
		id: provider.Codex,
		results: []quota.Result{
			{Status: quota.StatusOK, Windows: map[quota.WindowName]quota.Window{
				quota.Window5Hour: {RemainingPct: 80},
			}},
		},
	}
	cr := &captureRenderer{}
	runner := &Runner{
		Clock: fixedClock(time.Unix(1000, 0)),
		Services: map[provider.ID]provider.Services{
			provider.Codex: {Usage: p},
		},
		Renderer: cr,
	}

	err := runner.Run(context.Background(), RunRequest{
		Providers: []provider.ID{provider.Codex},
	})
	if err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if len(cr.report.Providers) != 1 {
		t.Fatalf("report has %d providers, want 1", len(cr.report.Providers))
	}
	if cr.report.Providers[0].ID != provider.Codex {
		t.Errorf("provider ID = %q, want %q", cr.report.Providers[0].ID, provider.Codex)
	}
}

func TestRunnerBankedResetForecastRespectsPoolMembershipAndObservedQuota(t *testing.T) {
	now := time.Date(2026, 11, 28, 4, 0, 0, 0, time.UTC)
	first := now.Add(4 * time.Hour).Unix()
	var results []quota.Result
	for _, key := range []string{"account-a", "account-b", "account-c"} {
		results = append(results, quota.Result{
			AccountKey: key, Status: quota.StatusOK, Plan: "pro", RateLimitTier: "codex_pro_20x",
			Windows: map[quota.WindowName]quota.Window{
				quota.Window7Day: {RemainingPct: 30, ResetAtUnix: now.Add(136 * time.Hour).Unix()},
			},
		})
	}
	hist := &captureHistory{}
	runner := &Runner{
		Clock: fixedClock(now), History: hist,
		Services: map[provider.ID]provider.Services{provider.Codex: {Usage: &mockProvider{results: results}}},
		CodexResetForecast: func(context.Context, time.Time, time.Time) map[string]quota.BankedResetForecast {
			return map[string]quota.BankedResetForecast{
				"account-a": {ScheduledAtUnix: []int64{first}},
				"unknown":   {ScheduledAtUnix: []int64{first}},
			}
		},
	}
	report, err := runner.BuildReport(context.Background(), RunRequest{Providers: []provider.ID{provider.Codex}})
	if err != nil {
		t.Fatal(err)
	}
	AddProxyPool(&report, provider.Codex, "Cyber", func(r quota.Result) bool { return r.AccountKey != "account-a" })
	AddProxyPool(&report, provider.Codex, "Work", func(r quota.Result) bool { return r.AccountKey != "account-c" })
	got := report.Providers[0]
	if got.Results[0].BankedResets == nil || got.Results[0].Windows[quota.Window7Day] != results[0].Windows[quota.Window7Day] ||
		got.Results[0].Status != results[0].Status || got.Availability.MinRemainingPct != 30 ||
		results[0].BankedResets != nil || hist.results["codex"][0].BankedResets != nil {
		t.Fatalf("forecast changed observed usage or history: %+v", got)
	}
	if got.Aggregate.Windows[quota.Window7Day].ScheduledResetCount != 1 ||
		got.ProxyPools[0].Aggregate.Windows[quota.Window7Day].ScheduledResetCount != 0 ||
		got.ProxyPools[1].Aggregate.Windows[quota.Window7Day].ScheduledResetCount != 1 {
		t.Fatalf("forecast reached the wrong pool: %+v", got.ProxyPools)
	}
}

func TestRunnerDisplaysOnlyKnownCreditInventory(t *testing.T) {
	now := time.Date(2026, 12, 5, 15, 0, 0, 0, time.UTC)
	results := []quota.Result{
		{AccountKey: "account-a", Status: quota.StatusOK},
		{AccountKey: "account-b", Status: quota.StatusOK},
	}
	hist := &captureHistory{}
	count := 2
	expiry := now.Add(3 * time.Hour)
	known := map[codexprov.AccountKey]*quota.ResetCreditInventorySummary{
		"account-a": {Count: &count, NextExpiry: expiry, ObservedAt: now},
	}
	runner := &Runner{
		Clock: fixedClock(now), History: hist,
		Services: map[provider.ID]provider.Services{provider.Codex: {Usage: &mockProvider{results: results}}},
		CodexResetCreditInventory: func(key codexprov.AccountKey, _ time.Time) *quota.ResetCreditInventorySummary {
			return known[key]
		},
	}
	req := RunRequest{Providers: []provider.ID{provider.Codex}}
	report, err := runner.BuildReport(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	p := report.Providers[0]
	if p.CodexResetCreditInventory == nil || p.CodexResetCreditInventory.Count != nil || !p.CodexResetCreditInventory.NextExpiry.Equal(expiry) {
		t.Fatalf("partial inventory was reported as a verified total: %+v", p.CodexResetCreditInventory)
	}
	if p.Results[0].BankedResets == nil || p.Results[0].BankedResets.CreditInventory != known["account-a"] ||
		p.Results[1].BankedResets != nil || results[0].BankedResets != nil || hist.results["codex"][0].BankedResets != nil {
		t.Fatalf("credit display altered the observed usage or included unknown data: %+v", p.Results)
	}
	zero := 0
	known["account-b"] = &quota.ResetCreditInventorySummary{Count: &zero, ObservedAt: now}
	report, err = runner.BuildReport(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	total := report.Providers[0].CodexResetCreditInventory
	if total == nil || total.Count == nil || *total.Count != 2 || !total.NextExpiry.Equal(expiry) {
		t.Fatalf("complete inventory total = %+v", total)
	}
	delete(known, "account-b")
	remote := quota.ResetCreditInventorySummary{Count: &count, NextExpiry: expiry, ObservedAt: now}
	runner.CodexSharedResetStatus = func(time.Time) *quota.SharedResetPlanStatus {
		return &quota.SharedResetPlanStatus{BankedCredits: &count, NextCreditExpiry: expiry,
			AccountCreditInventory: map[string]quota.ResetCreditInventorySummary{"account-b": remote}}
	}
	report, err = runner.BuildReport(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	p = report.Providers[0]
	total = p.CodexResetCreditInventory
	if p.Results[1].BankedResets == nil || p.Results[1].BankedResets.CreditInventory == nil ||
		total == nil || total.Count == nil || *total.Count != 4 {
		t.Fatalf("follower omitted fresh coordinator inventory: %+v", p)
	}
	runner.CodexResetForecast = func(context.Context, time.Time, time.Time) map[string]quota.BankedResetForecast {
		return map[string]quota.BankedResetForecast{"account-b": {LastRedeemedAtUnix: now.Unix()}}
	}
	report, err = runner.BuildReport(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	p = report.Providers[0]
	if p.Results[1].BankedResets == nil || p.Results[1].BankedResets.CreditInventory != nil ||
		p.CodexResetCreditInventory == nil || p.CodexResetCreditInventory.Count != nil || p.SharedResetPlan.BankedCredits != nil {
		t.Fatalf("follower reported inventory from before a confirmed local redemption: %+v", p)
	}
}

func TestRunnerBankedResetForecastSkipsBalanceCachedBeforeRedemption(t *testing.T) {
	now := time.Date(2026, 11, 28, 4, 0, 0, 0, time.UTC)
	runner := &Runner{
		Clock: fixedClock(now),
		Cache: &mockCache{
			ageVal: 10 * time.Minute, ageOK: true,
			data: map[string][]quota.Result{"codex": {{AccountKey: "account-a", Status: quota.StatusExhausted}}},
		},
		Services: map[provider.ID]provider.Services{provider.Codex: {Usage: &mockProvider{}}},
		CodexResetForecast: func(context.Context, time.Time, time.Time) map[string]quota.BankedResetForecast {
			return map[string]quota.BankedResetForecast{
				"account-a": {LastRedeemedAtUnix: now.Add(-5 * time.Minute).Unix(), ScheduledAtUnix: []int64{now.Add(time.Hour).Unix()}},
			}
		},
	}
	report, err := runner.BuildReport(context.Background(), RunRequest{Providers: []provider.ID{provider.Codex}})
	if err != nil {
		t.Fatal(err)
	}
	if result := report.Providers[0].Results[0]; result.Status != quota.StatusExhausted || result.BankedResets != nil {
		t.Fatalf("forecast was built from a pre-redemption balance: %+v", result)
	}
}

func TestRunnerSuppressesScheduledRefillsForFiveHourOnlyQuota(t *testing.T) {
	now := time.Date(2026, 11, 28, 4, 0, 0, 0, time.UTC)
	redeemed := now.Add(-time.Hour).Unix()
	runner := &Runner{
		Clock: fixedClock(now),
		Services: map[provider.ID]provider.Services{provider.Codex: {Usage: &mockProvider{results: []quota.Result{{
			AccountKey: "account-a", Status: quota.StatusExhausted, RateLimitTier: "codex_pro_20x",
			Windows: map[quota.WindowName]quota.Window{quota.Window5Hour: {ResetAtUnix: now.Add(4 * time.Hour).Unix()}},
		}}}}},
		CodexResetForecast: func(context.Context, time.Time, time.Time) map[string]quota.BankedResetForecast {
			return map[string]quota.BankedResetForecast{
				"account-a": {LastRedeemedAtUnix: redeemed, ScheduledAtUnix: []int64{now.Add(time.Hour).Unix()}},
			}
		},
	}
	report, err := runner.BuildReport(context.Background(), RunRequest{Providers: []provider.ID{provider.Codex}})
	if err != nil {
		t.Fatal(err)
	}
	forecast := report.Providers[0].Results[0].BankedResets
	if forecast == nil || forecast.LastRedeemedAtUnix != redeemed || len(forecast.ScheduledAtUnix) != 0 {
		t.Fatalf("forecast = %+v, want confirmed history only", forecast)
	}
}

func TestRunnerAddsAnnouncedGlobalResetWithoutBankedSchedule(t *testing.T) {
	now := time.Date(2026, 12, 1, 19, 0, 0, 0, time.UTC)
	at := now.Add(5 * time.Hour)
	results := []quota.Result{
		{AccountKey: "a", Status: quota.StatusOK, RateLimitTier: "codex_pro_20x",
			Windows: map[quota.WindowName]quota.Window{quota.Window7Day: {RemainingPct: 100, ResetAtUnix: now.Add(5 * 24 * time.Hour).Unix()}}},
		{AccountKey: "b", Status: quota.StatusExhausted, RateLimitTier: "codex_pro_20x",
			Windows: map[quota.WindowName]quota.Window{quota.Window7Day: {ResetAtUnix: now.Add(4 * 24 * time.Hour).Unix()}}},
	}
	hist := &captureHistory{}
	runner := Runner{
		Clock: fixedClock(now), History: hist,
		Services:            map[provider.ID]provider.Services{provider.Codex: {Usage: &mockProvider{results: results}}},
		CodexAnnouncedReset: func(context.Context, time.Time) time.Time { return at },
	}
	report, err := runner.BuildReport(context.Background(), RunRequest{Providers: []provider.ID{provider.Codex}})
	if err != nil {
		t.Fatal(err)
	}
	got := report.Providers[0]
	if got.AnnouncedReset == nil || !got.AnnouncedReset.At.Equal(at) || got.AnnouncedReset.Source != "https://codex-resets.com" {
		t.Fatalf("missing announcement: %+v", got.AnnouncedReset)
	}
	for i, row := range got.Results {
		if row.BankedResets == nil || row.BankedResets.GlobalResetAtUnix != at.Unix() || row.Windows[quota.Window7Day] != results[i].Windows[quota.Window7Day] ||
			row.Status != results[i].Status || hist.results["codex"][i].BankedResets != nil {
			t.Fatalf("announcement changed observed quota or was missing: %+v", row)
		}
	}
	if w := got.Aggregate.Windows[quota.Window7Day]; w.AnnouncedResetAtUnix != at.Unix() || w.ScheduledResetCount != 0 {
		t.Fatalf("global reset missing or counted as a credit: %+v", w)
	}
}

func TestRunnerReportsSharedBudgetAggregatesByDefault(t *testing.T) {
	check := func(providerID string, windows ...quota.SharedBudgetWindow) SharedBudgetCheck {
		return SharedBudgetCheck{
			Report: quota.SharedBudgetReport{ProviderID: providerID},
			Fetch:  func(context.Context) []quota.SharedBudgetWindow { return windows },
		}
	}
	runner := Runner{
		Clock: fixedClock(time.Unix(1000, 0)),
		SharedBudgets: []SharedBudgetCheck{
			check("first", quota.SharedBudgetWindow{Name: "1mo", RemainingPct: 85, ResetAtUnix: 1400},
				quota.SharedBudgetWindow{Name: "7d", RemainingPct: 60},
				quota.SharedBudgetWindow{Name: "5h", RemainingPct: 0, ResetAtUnix: 4000},
				quota.SharedBudgetWindow{Name: "5h", RemainingPct: 80, ResetAtUnix: 1001}),
			check("second", quota.SharedBudgetWindow{Name: "5h", RemainingPct: 95, ResetAtUnix: 999}),
			check("first", quota.SharedBudgetWindow{Name: "5h", RemainingPct: 0.5, ResetAtUnix: 2000},
				quota.SharedBudgetWindow{Name: "7d", RemainingPct: 101},
				quota.SharedBudgetWindow{Name: "1mo", RemainingPct: 95, ResetAtUnix: 1000}),
			check("second", quota.SharedBudgetWindow{Name: "5h", RemainingPct: 45}),
			check("first"),
			check("single", quota.SharedBudgetWindow{Name: "5h", RemainingPct: 100}),
		},
	}
	report, err := runner.BuildReport(t.Context(), RunRequest{})
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	type window struct {
		Name          string  `json:"name"`
		MeanRemaining float64 `json:"mean_remaining_pct"`
		Reported      int     `json:"reported_accounts"`
		NonZero       int     `json:"non_zero_accounts"`
		NextReset     int64   `json:"next_reset_at_unix"`
	}
	var decoded struct {
		Subscriptions []quota.SharedBudgetReport `json:"shared_budget_subscriptions"`
		Aggregates    map[string]struct {
			AccountCount int      `json:"account_count"`
			Windows      []window `json:"windows"`
		} `json:"shared_budget_aggregates"`
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded.Subscriptions) != 6 || len(decoded.Aggregates) != 2 {
		t.Fatalf("unexpected shared-budget reports: %s", data)
	}
	first, second := decoded.Aggregates["first"], decoded.Aggregates["second"]
	if first.AccountCount != 3 || !slices.Equal(first.Windows, []window{{"5h", 0.25, 2, 1, 2000}, {"1mo", 47.5, 2, 2, 1400}}) {
		t.Errorf("first aggregate = %+v", first)
	}
	if second.AccountCount != 2 || !slices.Equal(second.Windows, []window{{"5h", 70, 2, 2, 0}}) {
		t.Errorf("second aggregate = %+v", second)
	}
}

func TestRunnerStartsAllProvidersBeforeWaiting(t *testing.T) {
	started := make(chan provider.ID, 3)
	release := make(chan struct{})
	ids := []provider.ID{provider.Claude, provider.Codex, provider.Gemini}
	services := make(map[provider.ID]provider.Services, len(ids))
	for _, id := range ids {
		services[id] = provider.Services{Usage: &blockingProvider{
			id:      id,
			started: started,
			release: release,
		}}
	}
	runner := &Runner{
		Clock:    fixedClock(time.Unix(1000, 0)),
		Services: services,
	}
	done := make(chan error, 1)
	go func() {
		_, err := runner.BuildReport(context.Background(), RunRequest{Providers: ids, Refresh: true})
		done <- err
	}()

	seen := make(map[provider.ID]bool, len(ids))
	for range ids {
		select {
		case id := <-started:
			seen[id] = true
		case <-time.After(time.Second):
			close(release)
			t.Fatal("providers did not all begin before one completed")
		}
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("BuildReport() error = %v", err)
	}
	for _, id := range ids {
		if !seen[id] {
			t.Fatalf("provider %q did not begin fetch", id)
		}
	}
}

func TestRunnerFetchErrorBecomesErrorResult(t *testing.T) {
	p := &mockProvider{
		id:  provider.Codex,
		err: errors.New("network failure"),
	}
	cr := &captureRenderer{}
	runner := &Runner{
		Clock: fixedClock(time.Unix(1000, 0)),
		Services: map[provider.ID]provider.Services{
			provider.Codex: {Usage: p},
		},
		Renderer: cr,
	}

	err := runner.Run(context.Background(), RunRequest{
		Providers: []provider.ID{provider.Codex},
	})
	if err != nil {
		t.Fatalf("Run returned unexpected error: %v", err)
	}
	results := cr.report.Providers[0].Results
	if len(results) != 1 {
		t.Fatalf("results len = %d, want 1", len(results))
	}
	if results[0].Status != quota.StatusError {
		t.Errorf("result status = %q, want %q", results[0].Status, quota.StatusError)
	}
	if results[0].Error == nil || results[0].Error.Code != "fetch_failed" {
		t.Errorf("unexpected error info: %+v", results[0].Error)
	}
}

func TestRunnerUnknownProviderErrors(t *testing.T) {
	runner := &Runner{
		Clock:    fixedClock(time.Unix(1000, 0)),
		Services: map[provider.ID]provider.Services{},
		Renderer: &captureRenderer{},
	}

	err := runner.Run(context.Background(), RunRequest{
		Providers: []provider.ID{provider.Codex},
	})
	if err == nil {
		t.Fatal("expected error for unknown provider, got nil")
	}
}

func TestRunnerUsesCache(t *testing.T) {
	cached := []quota.Result{{Status: quota.StatusOK}}
	p := &mockProvider{id: provider.Codex}
	cr := &captureRenderer{}
	h := &captureHistory{}
	runner := &Runner{
		Clock: fixedClock(time.Unix(1000, 0)),
		Cache: &mockCache{data: map[string][]quota.Result{
			string(provider.Codex): cached,
		}, ageVal: 15 * time.Second, ageOK: true},
		History: h,
		Services: map[provider.ID]provider.Services{
			provider.Codex: {Usage: p},
		},
		Renderer: cr,
	}

	err := runner.Run(context.Background(), RunRequest{
		Providers: []provider.ID{provider.Codex},
	})
	if err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if p.called {
		t.Error("provider was called despite cache hit")
	}
	if len(cr.report.Providers[0].Results) != 1 {
		t.Fatalf("results len = %d, want 1", len(cr.report.Providers[0].Results))
	}
	if got := cr.report.Providers[0].Results[0].CacheAge; got != 15 {
		t.Fatalf("CacheAge = %d, want 15", got)
	}
	if got := h.results[string(provider.Codex)][0].CacheAge; got != 15 {
		t.Fatalf("history CacheAge = %d, want 15", got)
	}
}

func TestRunnerUsesCacheAndMarksUncachedDiscoveredAccountUsageUnverified(t *testing.T) {
	cached := []quota.Result{{
		Status:    quota.StatusOK,
		AccountID: "acct-1",
		Email:     "cached@example.com",
		Plan:      "plus",
	}}
	p := &mockProvider{
		id: provider.Codex,
		discovered: []provider.Account{
			{AccountID: "acct-1", Email: "cached@example.com"},
			{AccountID: "acct-2", Email: "uncached@example.com"},
		},
	}
	cr := &captureRenderer{}
	runner := &Runner{
		Clock: fixedClock(time.Unix(1000, 0)),
		Cache: &mockCache{data: map[string][]quota.Result{
			string(provider.Codex): cached,
		}},
		Services: map[provider.ID]provider.Services{
			provider.Codex: {Usage: p},
		},
		Renderer: cr,
	}

	err := runner.Run(context.Background(), RunRequest{Providers: []provider.ID{provider.Codex}})
	if err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if p.called {
		t.Error("provider was called despite cache hit")
	}
	results := cr.report.Providers[0].Results
	if len(results) != 2 {
		t.Fatalf("results len = %d, want 2", len(results))
	}
	if results[1].Status != quota.StatusError {
		t.Fatalf("results[1].Status = %q, want error", results[1].Status)
	}
	if results[1].Error == nil || results[1].Error.Code != "usage_unverified" {
		t.Fatalf("results[1].Error = %+v, want usage_unverified", results[1].Error)
	}
	if want := "usage unknown — run cq check codex --refresh to check now"; results[1].Error.Message != want {
		t.Fatalf("results[1].Error.Message = %q, want %q", results[1].Error.Message, want)
	}
	if results[1].Email != "uncached@example.com" {
		t.Fatalf("results[1].Email = %q, want uncached@example.com", results[1].Email)
	}
	if results[1].AccountID != "acct-2" {
		t.Fatalf("results[1].AccountID = %q, want acct-2", results[1].AccountID)
	}
}

func TestRunnerUsesCacheAndMarksUncachedDiscoveredClaudeAccountUsageUnverified(t *testing.T) {
	cached := []quota.Result{{
		Status:    quota.StatusOK,
		AccountID: "claude-acct-1",
		Email:     "cached@example.com",
		Plan:      "max",
	}}
	p := &mockProvider{
		id: provider.Claude,
		discovered: []provider.Account{
			{AccountID: "claude-acct-1", Email: "cached@example.com"},
			{AccountID: "claude-acct-2", Email: "uncached@example.com"},
		},
	}
	cr := &captureRenderer{}
	runner := &Runner{
		Clock: fixedClock(time.Unix(1000, 0)),
		Cache: &mockCache{data: map[string][]quota.Result{
			string(provider.Claude): cached,
		}},
		Services: map[provider.ID]provider.Services{
			provider.Claude: {Usage: p},
		},
		Renderer: cr,
	}

	err := runner.Run(context.Background(), RunRequest{Providers: []provider.ID{provider.Claude}})
	if err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if p.called {
		t.Error("provider was called despite cache hit")
	}
	results := cr.report.Providers[0].Results
	if len(results) != 2 {
		t.Fatalf("results len = %d, want 2", len(results))
	}
	if results[0].Status != quota.StatusOK {
		t.Fatalf("results[0].Status = %q, want ok", results[0].Status)
	}
	if results[1].Error == nil || results[1].Error.Code != "usage_unverified" {
		t.Fatalf("results[1].Error = %+v, want usage_unverified", results[1].Error)
	}
	if want := "usage unknown — run cq check claude --refresh to check now"; results[1].Error.Message != want {
		t.Fatalf("results[1].Error.Message = %q, want %q", results[1].Error.Message, want)
	}
	if results[1].Email != "uncached@example.com" {
		t.Fatalf("results[1].Email = %q, want uncached@example.com", results[1].Email)
	}
	if results[1].AccountID != "claude-acct-2" {
		t.Fatalf("results[1].AccountID = %q, want claude-acct-2", results[1].AccountID)
	}
}

func TestRunnerUsesCacheAndMarksUncachedDiscoveredGeminiAccountUsageUnverified(t *testing.T) {
	p := &mockProvider{
		id:         provider.Gemini,
		discovered: []provider.Account{{Email: "gemini@example.com"}},
	}
	cr := &captureRenderer{}
	runner := &Runner{
		Clock: fixedClock(time.Unix(1000, 0)),
		Cache: &mockCache{data: map[string][]quota.Result{
			string(provider.Gemini): {},
		}},
		Services: map[provider.ID]provider.Services{
			provider.Gemini: {Usage: p},
		},
		Renderer: cr,
	}

	err := runner.Run(context.Background(), RunRequest{Providers: []provider.ID{provider.Gemini}})
	if err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if p.called {
		t.Error("provider was called despite cache hit")
	}
	results := cr.report.Providers[0].Results
	if len(results) != 1 {
		t.Fatalf("results len = %d, want 1", len(results))
	}
	if results[0].Status != quota.StatusError {
		t.Fatalf("results[0].Status = %q, want error", results[0].Status)
	}
	if results[0].Error == nil || results[0].Error.Code != "usage_unverified" {
		t.Fatalf("results[0].Error = %+v, want usage_unverified", results[0].Error)
	}
	if want := "usage unknown — run cq check gemini --refresh to check now"; results[0].Error.Message != want {
		t.Fatalf("results[0].Error.Message = %q, want %q", results[0].Error.Message, want)
	}
	if results[0].Email != "gemini@example.com" {
		t.Fatalf("results[0].Email = %q, want gemini@example.com", results[0].Email)
	}
}

func TestRunnerUsesCacheAndMarksSynthesisedDiscoveredAccountActive(t *testing.T) {
	p := &mockProvider{
		id:         provider.Gemini,
		discovered: []provider.Account{{Email: "active@example.com", Active: true}},
	}
	cr := &captureRenderer{}
	runner := &Runner{
		Clock: fixedClock(time.Unix(1000, 0)),
		Cache: &mockCache{data: map[string][]quota.Result{
			string(provider.Gemini): {},
		}},
		Services: map[provider.ID]provider.Services{
			provider.Gemini: {Usage: p},
		},
		Renderer: cr,
	}

	err := runner.Run(context.Background(), RunRequest{Providers: []provider.ID{provider.Gemini}})
	if err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	results := cr.report.Providers[0].Results
	if len(results) != 1 {
		t.Fatalf("results len = %d, want 1", len(results))
	}
	if !results[0].Active {
		t.Fatalf("results[0].Active = %v, want true", results[0].Active)
	}
}

func TestRunnerBypassesCacheOnRefresh(t *testing.T) {
	cached := []quota.Result{{Status: quota.StatusOK}}
	fresh := []quota.Result{{Status: quota.StatusOK, Plan: "pro"}}
	p := &mockProvider{id: provider.Codex, results: fresh}
	cr := &captureRenderer{}
	runner := &Runner{
		Clock: fixedClock(time.Unix(1000, 0)),
		Cache: &mockCache{data: map[string][]quota.Result{
			string(provider.Codex): cached,
		}},
		Services: map[provider.ID]provider.Services{
			provider.Codex: {Usage: p},
		},
		Renderer: cr,
	}

	err := runner.Run(context.Background(), RunRequest{
		Providers: []provider.ID{provider.Codex},
		Refresh:   true,
	})
	if err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if !p.called {
		t.Error("provider was not called despite refresh=true")
	}
	if cr.report.Providers[0].Results[0].Plan != "pro" {
		t.Errorf("expected fresh result with plan=pro, got %q", cr.report.Providers[0].Results[0].Plan)
	}
}

func TestRunnerCachePutErrorIsNonFatal(t *testing.T) {
	// A cache whose Put always fails must not prevent results from being returned.
	fresh := []quota.Result{{Status: quota.StatusOK, Plan: "pro"}}
	p := &mockProvider{id: provider.Codex, results: fresh}
	cr := &captureRenderer{}
	runner := &Runner{
		Clock: fixedClock(time.Unix(1000, 0)),
		Cache: &mockCache{
			data:   map[string][]quota.Result{},
			putErr: errors.New("disk full"),
		},
		Services: map[provider.ID]provider.Services{
			provider.Codex: {Usage: p},
		},
		Renderer: cr,
	}

	err := runner.Run(context.Background(), RunRequest{
		Providers: []provider.ID{provider.Codex},
	})
	if err != nil {
		t.Fatalf("Run returned unexpected error despite non-fatal cache put failure: %v", err)
	}
	results := cr.report.Providers[0].Results
	if len(results) != 1 || results[0].Status != quota.StatusOK {
		t.Errorf("expected one OK result, got %+v", results)
	}
}

// panicProvider implements provider.Provider by panicking on Fetch.
type panicProvider struct {
	id  provider.ID // used in struct literals for clarity; not part of the interface
	msg string
}

func (p *panicProvider) Fetch(_ context.Context, _ time.Time) ([]quota.Result, error) {
	panic(p.msg)
}

func TestRunnerPanicInProviderReturnsErrorResult(t *testing.T) {
	p := &panicProvider{id: provider.Codex, msg: "boom"}
	cr := &captureRenderer{}
	runner := &Runner{
		Clock: fixedClock(time.Unix(1000, 0)),
		Services: map[provider.ID]provider.Services{
			provider.Codex: {Usage: p},
		},
		Renderer: cr,
	}

	err := runner.Run(context.Background(), RunRequest{
		Providers: []provider.ID{provider.Codex},
	})
	if err != nil {
		t.Fatalf("Run returned unexpected top-level error after panic: %v", err)
	}
	results := cr.report.Providers[0].Results
	if len(results) != 1 {
		t.Fatalf("expected 1 error result, got %d", len(results))
	}
	if results[0].Status != quota.StatusError {
		t.Errorf("result status = %q, want %q", results[0].Status, quota.StatusError)
	}
	if results[0].Error == nil || results[0].Error.Code != "panic" {
		t.Errorf("expected error code %q, got %+v", "panic", results[0].Error)
	}
}

func TestRunnerEmptyResultsBecomesErrorResult(t *testing.T) {
	// A provider that returns an empty slice must produce an "empty_result" error.
	p := &mockProvider{id: provider.Codex, results: []quota.Result{}}
	cr := &captureRenderer{}
	runner := &Runner{
		Clock: fixedClock(time.Unix(1000, 0)),
		Services: map[provider.ID]provider.Services{
			provider.Codex: {Usage: p},
		},
		Renderer: cr,
	}

	err := runner.Run(context.Background(), RunRequest{
		Providers: []provider.ID{provider.Codex},
	})
	if err != nil {
		t.Fatalf("Run returned unexpected error: %v", err)
	}
	results := cr.report.Providers[0].Results
	if len(results) != 1 {
		t.Fatalf("expected 1 error result, got %d", len(results))
	}
	if results[0].Status != quota.StatusError {
		t.Errorf("result status = %q, want %q", results[0].Status, quota.StatusError)
	}
	if results[0].Error == nil || results[0].Error.Code != "empty_result" {
		t.Errorf("expected error code %q, got %+v", "empty_result", results[0].Error)
	}
}

func TestRunnerBackfillFromCacheOnError(t *testing.T) {
	// Provider returns one OK result and one error. Cache has a previous good
	// result for the errored account. The error should be replaced with cached data.
	okResult := quota.Result{
		Status:    quota.StatusOK,
		AccountID: "acct-1",
		Email:     "a@b.com",
		Plan:      "max",
		Windows:   map[quota.WindowName]quota.Window{quota.Window5Hour: {RemainingPct: 80}},
	}
	errResult := quota.Result{
		Status:    quota.StatusError,
		AccountID: "acct-2",
		Email:     "c@d.com",
		Error:     &quota.ErrorInfo{Code: "api_error", HTTPStatus: 429},
	}
	cachedGood := quota.Result{
		Status:    quota.StatusOK,
		AccountID: "acct-2",
		Email:     "c@d.com",
		Plan:      "pro",
		Windows:   map[quota.WindowName]quota.Window{quota.Window5Hour: {RemainingPct: 60}},
	}

	p := &mockProvider{id: provider.Claude, results: []quota.Result{okResult, errResult}}
	cr := &captureRenderer{}
	runner := &Runner{
		Clock: fixedClock(time.Unix(1000, 0)),
		Cache: &mockCache{
			data:   map[string][]quota.Result{string(provider.Claude): {okResult, cachedGood}},
			ageVal: 5 * time.Minute,
			ageOK:  true,
		},
		Services: map[provider.ID]provider.Services{
			provider.Claude: {Usage: p},
		},
		Renderer: cr,
	}

	err := runner.Run(context.Background(), RunRequest{
		Providers: []provider.ID{provider.Claude},
		Refresh:   true,
	})
	if err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	results := cr.report.Providers[0].Results
	if len(results) != 2 {
		t.Fatalf("results len = %d, want 2", len(results))
	}

	// Second result should be backfilled from cache.
	r := results[1]
	if r.Status != quota.StatusOK {
		t.Errorf("backfilled result status = %q, want %q", r.Status, quota.StatusOK)
	}
	if r.Plan != "pro" {
		t.Errorf("backfilled result plan = %q, want %q", r.Plan, "pro")
	}
	if r.CacheAge != 300 {
		t.Errorf("CacheAge = %d, want 300 (5 minutes)", r.CacheAge)
	}
	// Original error preserved on backfilled result for display.
	if r.Error == nil || r.Error.Code != "api_error" || r.Error.HTTPStatus != 429 {
		t.Errorf("expected original error preserved, got %+v", r.Error)
	}
}

func TestRunnerBackfillNoCache(t *testing.T) {
	// Provider returns an error but no cached data exists. Error passes through.
	errResult := quota.Result{
		Status:    quota.StatusError,
		AccountID: "acct-1",
		Email:     "a@b.com",
		Error:     &quota.ErrorInfo{Code: "api_error", HTTPStatus: 429},
	}
	p := &mockProvider{id: provider.Claude, results: []quota.Result{errResult}}
	cr := &captureRenderer{}
	runner := &Runner{
		Clock: fixedClock(time.Unix(1000, 0)),
		Cache: &mockCache{data: map[string][]quota.Result{}},
		Services: map[provider.ID]provider.Services{
			provider.Claude: {Usage: p},
		},
		Renderer: cr,
	}

	err := runner.Run(context.Background(), RunRequest{
		Providers: []provider.ID{provider.Claude},
		Refresh:   true,
	})
	if err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	results := cr.report.Providers[0].Results
	if len(results) != 1 {
		t.Fatalf("results len = %d, want 1", len(results))
	}
	if results[0].Status != quota.StatusError {
		t.Errorf("result status = %q, want error (no cache to backfill)", results[0].Status)
	}
}

func TestRunnerDoesNotCacheAllErrors(t *testing.T) {
	// If all results are errors, they should NOT be cached (would overwrite good data).
	errResult := quota.Result{
		Status: quota.StatusError,
		Error:  &quota.ErrorInfo{Code: "api_error", HTTPStatus: 429},
	}
	p := &mockProvider{id: provider.Claude, results: []quota.Result{errResult}}
	cr := &captureRenderer{}
	cache := &mockCache{data: map[string][]quota.Result{}}
	runner := &Runner{
		Clock:    fixedClock(time.Unix(1000, 0)),
		Cache:    cache,
		Services: map[provider.ID]provider.Services{provider.Claude: {Usage: p}},
		Renderer: cr,
	}

	_ = runner.Run(context.Background(), RunRequest{
		Providers: []provider.ID{provider.Claude},
		Refresh:   true,
	})
	if _, ok := cache.data[string(provider.Claude)]; ok {
		t.Error("all-error results should not be cached")
	}
}

func TestRunnerCachesOnlyUsableRows(t *testing.T) {
	// Provider returns one usable result and one auth_expired error.
	// The cache should only contain the usable result, not the error row.
	usable := quota.Result{
		Status:    quota.StatusOK,
		AccountID: "acct-good",
		Email:     "good@example.com",
		Plan:      "max",
		Windows:   map[quota.WindowName]quota.Window{quota.Window5Hour: {RemainingPct: 70}},
	}
	errRow := quota.Result{
		Status:    quota.StatusError,
		AccountID: "acct-expired",
		Email:     "expired@example.com",
		Error:     &quota.ErrorInfo{Code: "auth_expired"},
	}

	p := &mockProvider{id: provider.Claude, results: []quota.Result{usable, errRow}}
	cr := &captureRenderer{}
	cache := &mockCache{data: map[string][]quota.Result{}}
	runner := &Runner{
		Clock:    fixedClock(time.Unix(1000, 0)),
		Cache:    cache,
		Services: map[provider.ID]provider.Services{provider.Claude: {Usage: p}},
		Renderer: cr,
	}

	err := runner.Run(context.Background(), RunRequest{
		Providers: []provider.ID{provider.Claude},
		Refresh:   true,
	})
	if err != nil {
		t.Fatalf("Run returned error: %v", err)
	}

	// The renderer should see both results (error row is not filtered from display).
	if len(cr.report.Providers[0].Results) != 2 {
		t.Fatalf("renderer results len = %d, want 2", len(cr.report.Providers[0].Results))
	}

	// But the cache should only contain the usable row.
	cached, ok := cache.data[string(provider.Claude)]
	if !ok {
		t.Fatal("cache has no entry for Claude despite having a usable result")
	}
	for _, c := range cached {
		if !c.IsUsable() {
			t.Errorf("cache contains non-usable row: %+v", c)
		}
	}
	if len(cached) != 1 || cached[0].AccountID != "acct-good" {
		t.Errorf("cache = %+v, want only the usable result", cached)
	}
}

func TestRunnerCacheGetErrorFallsThroughToProvider(t *testing.T) {
	// A cache whose Get returns an error must not block the provider call.
	fresh := []quota.Result{{Status: quota.StatusOK, Plan: "fresh"}}
	p := &mockProvider{id: provider.Codex, results: fresh}
	cr := &captureRenderer{}
	runner := &Runner{
		Clock: fixedClock(time.Unix(1000, 0)),
		Cache: &mockCache{
			data:   map[string][]quota.Result{},
			getErr: errors.New("cache corrupted"),
			putErr: errors.New("disk full"), // also fail put to keep test simple
		},
		Services: map[provider.ID]provider.Services{
			provider.Codex: {Usage: p},
		},
		Renderer: cr,
	}

	err := runner.Run(context.Background(), RunRequest{
		Providers: []provider.ID{provider.Codex},
	})
	if err != nil {
		t.Fatalf("Run returned unexpected error: %v", err)
	}
	if !p.called {
		t.Error("provider was not called despite cache Get error")
	}
	results := cr.report.Providers[0].Results
	if len(results) != 1 || results[0].Plan != "fresh" {
		t.Errorf("expected fresh result from provider, got %+v", results)
	}
}

func TestDisconnectedProviderIgnoresCachedUsage(t *testing.T) {
	p := &mockProvider{}
	r := &Runner{
		Services: map[provider.ID]provider.Services{provider.Gemini: {Usage: p, Disabled: true}},
		Cache: &mockCache{data: map[string][]quota.Result{
			string(provider.Gemini): {{Status: quota.StatusOK, AccountID: "antigravity"}},
		}},
	}
	got := r.fetchOne(context.Background(), time.Time{}, false, provider.Gemini)
	if p.called || len(got) != 1 || got[0].Error == nil || got[0].Error.Code != "not_configured" {
		t.Fatalf("disconnected account fetched or displayed: %+v", got)
	}
}

func TestCachedCodexPaceSurvivesOrdinaryReport(t *testing.T) {
	now := time.Date(2026, 12, 30, 20, 0, 0, 0, time.UTC)
	reset := now.Add(6 * 24 * time.Hour)
	row := quota.Result{AccountKey: "account", Plan: "pro", RateLimitTier: "codex_pro_20x", Status: quota.StatusOK, Windows: map[quota.WindowName]quota.Window{
		quota.Window7Day: {RemainingPct: 40, ResetAtUnix: reset.Unix()},
	}}
	runner := &Runner{Clock: fixedClock(now), Services: map[provider.ID]provider.Services{provider.Codex: {Usage: &mockProvider{}}}}
	for _, test := range []struct {
		name                   string
		failed, redeemed, want bool
	}{
		{"report cache hit", false, false, true},
		{"failed lookup", true, false, false},
		{"refill after snapshot", false, true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			input := row
			if test.failed {
				input.Error = quota.ErrorResult("fetch_error", "unavailable", 0).Error
			}
			runner.Cache = &mockCache{ageVal: 5 * time.Second, ageOK: true, data: map[string][]quota.Result{"codex": {input}}}
			runner.CodexResetForecast = func(context.Context, time.Time, time.Time) map[string]quota.BankedResetForecast {
				if test.redeemed {
					return map[string]quota.BankedResetForecast{"account": {LastRedeemedAtUnix: now.Add(-time.Second).Unix()}}
				}
				return nil
			}
			got, err := runner.BuildReport(context.Background(), RunRequest{Providers: []provider.ID{provider.Codex}})
			if err != nil {
				t.Fatal(err)
			}
			pr := got.Providers[0]
			if pr.Results[0].CacheAge != 5 {
				t.Fatal("cache age lost")
			}
			w := pr.Aggregate.Windows[quota.Window7Day]
			if !test.want {
				if w.WeeklyPlan != nil || w.PaceTargetPct != nil {
					t.Fatal("invalid cache supplied a weekly decision")
				}
				return
			}
			fresh := buildReport(now.Add(-5*time.Second), []provider.ID{provider.Codex}, map[provider.ID][]quota.Result{provider.Codex: {row}}, nil).Providers[0].Aggregate.Windows[quota.Window7Day]
			if w.PaceTargetPct == nil || fresh.PaceTargetPct == nil || *w.PaceTargetPct != *fresh.PaceTargetPct || w.GapStartS != fresh.GapStartS-5 || w.Burndown != fresh.Burndown-5 {
				t.Fatalf("cached pace and gap diverged from fresh observation: cached=%+v fresh=%+v", w, fresh)
			}
		})
	}
}
