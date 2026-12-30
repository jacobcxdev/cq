package app

import (
	"context"
	"fmt"
	"os"
	"runtime/debug"
	"slices"
	"sync"
	"time"

	"github.com/jacobcxdev/cq/internal/history"
	"github.com/jacobcxdev/cq/internal/provider"
	codexprov "github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/quota"
)

type Runner struct {
	Clock                     Clock
	Cache                     Cache   // nil = no caching
	History                   History // nil = cold-start, no burn-rate smoothing
	Services                  map[provider.ID]provider.Services
	Renderer                  Renderer
	SharedBudgets             []SharedBudgetCheck
	CodexSharedResetStatus    func(time.Time) *quota.SharedResetPlanStatus
	CodexResetForecast        func(context.Context, time.Time, time.Time) map[string]quota.BankedResetForecast
	CodexResetCreditInventory func(codexprov.AccountKey, time.Time) *quota.ResetCreditInventorySummary
	CodexAnnouncedReset       func(context.Context, time.Time) time.Time
}

type SharedBudgetCheck struct {
	BudgetID string // Opaque workspace identity; never displayed.
	Report   quota.SharedBudgetReport
	Fetch    func(context.Context) []quota.SharedBudgetWindow
}

func (r *Runner) Run(ctx context.Context, req RunRequest) error {
	report, err := r.BuildReport(ctx, req)
	if err != nil {
		return err
	}
	return r.Renderer.Render(ctx, report)
}

func (r *Runner) BuildReport(ctx context.Context, req RunRequest) (Report, error) {
	now := r.Clock.Now()

	// Validate all requested providers exist
	for _, id := range req.Providers {
		svc, ok := r.Services[id]
		if !ok || svc.Usage == nil {
			return Report{}, fmt.Errorf("unknown provider: %s", id)
		}
	}

	fetched := make(map[provider.ID][]quota.Result, len(req.Providers))
	var mu sync.Mutex
	var wg sync.WaitGroup

	for _, id := range req.Providers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				if rv := recover(); rv != nil {
					fmt.Fprintf(os.Stderr, "cq: panic in %s provider: %v\n%s\n", id, rv, debug.Stack())
					mu.Lock()
					fetched[id] = []quota.Result{quota.ErrorResult("panic", fmt.Sprintf("%v", rv), 0)}
					mu.Unlock()
				}
			}()
			results := r.fetchOne(ctx, now, req.Refresh, id)
			if enricher, ok := r.Services[id].Usage.(interface {
				EnrichResults(context.Context, []quota.Result) []quota.Result
			}); ok {
				results = enricher.EnrichResults(ctx, results)
			}
			mu.Lock()
			fetched[id] = results
			mu.Unlock()
		}()
	}
	var sharedBudgets []quota.SharedBudgetReport
	if len(r.SharedBudgets) != 0 {
		sharedBudgets = make([]quota.SharedBudgetReport, len(r.SharedBudgets))
	}
	for i, check := range r.SharedBudgets {
		sharedBudgets[i] = check.Report
		wg.Go(func() {
			defer func() {
				if recover() != nil {
					fmt.Fprintf(os.Stderr, "cq: panic in %s allowance check\n", check.Report.ProviderID)
				}
			}()
			sharedBudgets[i].Windows = check.Fetch(ctx)
		})
	}
	wg.Wait()

	var burnRates history.BurnRates
	var estimates history.RateEstimates
	if r.History != nil {
		var err error
		burnRates, estimates, err = r.History.UpdateAndGetEstimates(ctx, providerFetched(fetched), now.Unix())
		if err != nil {
			fmt.Fprintf(os.Stderr, "cq: history update failed: %v\n", err)
		}
	}

	attachRecentBurnRates(fetched, estimates)
	var announced time.Time
	var forecasts map[string]quota.BankedResetForecast
	if results := fetched[provider.Codex]; len(results) > 0 {
		if r.CodexAnnouncedReset != nil {
			announced = r.CodexAnnouncedReset(ctx, now)
			if !quota.UpcomingAnnouncedReset(now, announced) {
				announced = time.Time{}
			}
		}
		if r.CodexResetForecast != nil {
			forecasts = r.CodexResetForecast(ctx, now, announced)
		}
		if len(forecasts) > 0 || announced.After(now) {
			results = slices.Clone(results)
			for i := range results {
				result := &results[i]
				forecast, found := forecasts[result.AccountKey]
				if !result.IsUsable() {
					continue
				}
				// A cached balance from before a confirmed refill is not a
				// valid starting point for projecting the new allowance.
				if found && result.CacheAge > 0 && forecast.LastRedeemedAtUnix >= now.Unix()-result.CacheAge {
					result.CachedWeeklyBalance = false
					forecast, found = quota.BankedResetForecast{}, false
				}
				weekly, hasWeekly := result.Windows[quota.Window7Day]
				if hasWeekly && announced.After(now) {
					forecast.GlobalResetAtUnix = announced.Unix()
					found = true
				}
				if found {
					result.BankedResets = forecast.WithWeeklyUsage(weekly, now.Unix())
				}
			}
			fetched[provider.Codex] = results
		}
	}
	report := buildReport(now, req.Providers, fetched, burnRates)
	if len(fetched[provider.Codex]) != 0 {
		if source, ok := r.History.(interface {
			ReadWorkloadSummary(time.Time) (*history.WorkloadSummary, error)
		}); ok {
			workload, err := source.ReadWorkloadSummary(now)
			if err == nil {
				report.LocalWorkload = workload
			}
		}
	}
	if len(fetched[provider.Codex]) != 0 {
		for i := range report.Providers {
			pr := &report.Providers[i]
			if pr.ID != provider.Codex {
				continue
			}
			if r.CodexSharedResetStatus != nil {
				pr.SharedResetPlan = r.CodexSharedResetStatus(now)
			}
			if announced.After(now) {
				pr.AnnouncedReset = &CodexResetAnnouncement{At: announced, Source: codexprov.ResetAnnouncementSourceURL}
			}
			attachCodexResetCreditInventory(pr, now, forecasts, r.CodexResetCreditInventory)
			break
		}
	}
	report.SharedBudgetSubscriptions = sharedBudgets
	report.SharedBudgetAggregates = aggregateSharedBudgets(r.sharedBudgetWorkspaces(ctx, sharedBudgets, now), now.Unix())
	return report, nil
}

func attachCodexResetCreditInventory(pr *ProviderReport, now time.Time, forecasts map[string]quota.BankedResetForecast, lookup func(codexprov.AccountKey, time.Time) *quota.ResetCreditInventorySummary) {
	var total int
	var next time.Time
	complete := len(pr.Results) != 0
	staleSharedInventory := false
	seen := make(map[string]bool, len(pr.Results))
	var sharedInventory map[string]quota.ResetCreditInventorySummary
	if pr.SharedResetPlan != nil && pr.SharedResetPlan.State != "roster_mismatch" {
		sharedInventory = pr.SharedResetPlan.AccountCreditInventory
	}
	if lookup != nil || len(sharedInventory) != 0 {
		pr.Results = slices.Clone(pr.Results)
	}
	for i := range pr.Results {
		r := &pr.Results[i]
		var forecast quota.BankedResetForecast
		if r.BankedResets != nil {
			forecast = *r.BankedResets
		}
		lastRedeemed := max(forecast.LastRedeemedAtUnix, forecasts[r.AccountKey].LastRedeemedAtUnix)
		var latest *quota.ResetCreditInventorySummary
		if r.AccountKey != "" && lookup != nil {
			latest = lookup(codexprov.AccountKey(r.AccountKey), now)
		}
		if latest != nil && lastRedeemed != 0 && latest.ObservedAt.Unix() <= lastRedeemed {
			latest = nil
		}
		if shared, found := sharedInventory[r.AccountKey]; found {
			if shared.ObservedAt.Unix() <= lastRedeemed {
				staleSharedInventory = true
			} else if shared.Fresh(now) && (latest == nil || shared.ObservedAt.After(latest.ObservedAt)) {
				latest = &shared
			}
		}
		if latest != nil {
			forecast.CreditInventory = latest
			r.BankedResets = &forecast
		}
		if r.AccountKey != "" && seen[r.AccountKey] {
			continue
		}
		seen[r.AccountKey] = true
		known := forecast.CreditInventory
		if r.AccountKey == "" || known == nil || known.Count == nil {
			complete = false
		} else {
			total += *known.Count
		}
		if known != nil && known.NextExpiry.After(now) && (next.IsZero() || known.NextExpiry.Before(next)) {
			next = known.NextExpiry
		}
	}
	if staleSharedInventory {
		updated := *pr.SharedResetPlan
		updated.AccountCreditInventory = nil
		updated.BankedCredits = nil
		updated.NextCreditExpiry = time.Time{}
		pr.SharedResetPlan = &updated
	}
	if complete || !next.IsZero() {
		pr.CodexResetCreditInventory = &quota.ResetCreditInventorySummary{NextExpiry: next}
		if complete {
			pr.CodexResetCreditInventory.Count = &total
		}
	}
}

func (r *Runner) fetchOne(ctx context.Context, now time.Time, refresh bool, id provider.ID) []quota.Result {
	if r.Services[id].Disabled {
		return []quota.Result{quota.ErrorResult("not_configured", "account disconnected from CQ", 0)}
	}
	if !refresh && r.Cache != nil {
		if cached, ok, err := r.Cache.Get(ctx, string(id)); err == nil && ok {
			cached = markCachedResults(cached, r.cacheAge(ctx, id))
			return r.enrichCachedWithDiscovered(ctx, id, cached)
		}
	}

	p := r.Services[id].Usage
	results, err := p.Fetch(ctx, now)
	if err != nil {
		return []quota.Result{quota.ErrorResult("fetch_failed", err.Error(), 0)}
	}
	if len(results) == 0 {
		return []quota.Result{quota.ErrorResult("empty_result", "provider returned no results", 0)}
	}

	// Backfill transient errors from cache: if an individual account failed
	// but we have a recent cached result for the same account, use it.
	if r.Cache != nil {
		results = r.backfillFromCache(ctx, id, results)
	}

	// Only cache usable rows. This prevents auth_expired and other transient
	// error rows from polluting the cache and being served as stale data.
	if r.Cache != nil {
		var usable []quota.Result
		for _, res := range results {
			if res.IsUsable() {
				usable = append(usable, res)
			}
		}
		if len(usable) > 0 {
			if err := r.Cache.Put(ctx, string(id), usable); err != nil {
				fmt.Fprintf(os.Stderr, "cq: cache put %s: %v\n", id, err)
			}
		}
	}
	return results
}

func (r *Runner) cacheAge(ctx context.Context, id provider.ID) int64 {
	age := int64(1)
	if duration, ok := r.Cache.Age(ctx, string(id)); ok && duration > 0 {
		age = max(int64(duration.Seconds()), 1)
	}
	return age
}

func markCachedResults(results []quota.Result, age int64) []quota.Result {
	marked := append([]quota.Result(nil), results...)
	for index := range marked {
		// Only a normal cache hit can supply a read-only estimate. Backfills
		// can themselves have been saved by a later refresh.
		marked[index].CachedWeeklyBalance = results[index].CacheAge == 0 && results[index].Error == nil
		marked[index].CacheAge = max(marked[index].CacheAge, age, 1)
	}
	return marked
}

// enrichCachedWithDiscovered takes cached results and merges in locally discovered
// accounts. For each discovered account:
//   - if a cached usable row already matches, keep it as-is
//   - if no cached row exists, emit an unverified row so the account remains visible
//
// Discovery alone does not prove that an account's credentials expired.
func (r *Runner) enrichCachedWithDiscovered(ctx context.Context, id provider.ID, cached []quota.Result) []quota.Result {
	svc := r.Services[id]
	disc, ok := svc.Usage.(provider.Discoverer)
	if !ok {
		// Provider doesn't support discovery — return cache as-is.
		return cached
	}
	accounts, err := disc.DiscoverAccounts(ctx)
	if err != nil || len(accounts) == 0 {
		return cached
	}

	// Index cached rows by account identity.
	byID := make(map[string]bool)
	byEmail := make(map[string]bool)
	for _, c := range cached {
		if c.IsUsable() {
			if c.AccountID != "" {
				byID[c.AccountID] = true
			}
			if c.Email != "" {
				byEmail[c.Email] = true
			}
		}
	}

	out := make([]quota.Result, len(cached))
	copy(out, cached)

	for _, acct := range accounts {
		if acct.AccountID != "" && byID[acct.AccountID] {
			continue // already represented by a usable cached row
		}
		if acct.Email != "" && byEmail[acct.Email] {
			continue
		}
		// No usable cached row and no provider contact — keep the account visible
		// without claiming that its credentials expired.
		message := fmt.Sprintf("usage unknown — run cq check %s --refresh to check now", id)
		row := quota.ErrorResult("usage_unverified", message, 0)
		row.AccountID = acct.AccountID
		row.Email = acct.Email
		row.Active = acct.Active
		if id == provider.Codex {
			row.Plan = acct.Label
			row.RateLimitTier = acct.RateLimitTier
		}
		out = append(out, row)
	}
	return out
}

// backfillFromCache replaces error results with cached usable results for the
// same account (matched by AccountID or Email). This handles transient failures
// like 429 rate limits — the user sees stale-but-usable data instead of an error.
func (r *Runner) backfillFromCache(ctx context.Context, id provider.ID, results []quota.Result) []quota.Result {
	cached, ok, err := r.Cache.Get(ctx, string(id))
	if err != nil || !ok {
		return results
	}
	ageS := r.cacheAge(ctx, id)

	// Index cached results by account identity.
	byID := make(map[string]quota.Result)
	byEmail := make(map[string]quota.Result)
	for _, c := range cached {
		if !c.IsUsable() {
			continue
		}
		if c.AccountID != "" {
			byID[c.AccountID] = c
		}
		if c.Email != "" {
			byEmail[c.Email] = c
		}
	}

	out := make([]quota.Result, len(results))
	copy(out, results)
	for i, res := range out {
		if res.IsUsable() {
			continue
		}
		var found quota.Result
		var ok bool
		if res.AccountID != "" {
			found, ok = byID[res.AccountID]
		}
		if !ok && res.Email != "" {
			found, ok = byEmail[res.Email]
		}
		if ok {
			found.CacheAge = ageS
			found.Error = res.Error // preserve original error for display
			out[i] = found
		}
	}
	return out
}

// Copy provider-owned slices/maps before adding report-only forecasts. Proxy
// subset aggregates then receive the same rates as account and total views.
func attachRecentBurnRates(results map[provider.ID][]quota.Result, estimates history.RateEstimates) {
	for id, fetched := range results {
		copied := append([]quota.Result(nil), fetched...)
		for i, result := range copied {
			windows := make(map[quota.WindowName]quota.Window, len(result.Windows))
			account := result.AccountID
			if account == "" {
				account = result.Email
			}
			for name, window := range result.Windows {
				estimate, _ := estimates.Get(history.BurnRateKey{ProviderID: string(id), AccountKey: account, Window: string(name)})
				window.RecentBurnRate = estimate.RecentRatePctPerS
				window.WorkloadForecast = estimate.WorkloadForecast
				if name == quota.Window7Day {
					copied[i].WeeklyEligibleAccounts = estimate.EligibleAccounts
				}
				windows[name] = window
			}
			if result.Windows != nil {
				copied[i].Windows = windows
			}
		}
		if id == provider.Codex {
			// The same rows are later filtered into overlapping report views.
			// Keep the origins of work that can enter each account's view.
			sources := map[string][]string{}
			for _, r := range copied {
				w := r.Windows[quota.Window7Day]
				if w.RecentBurnRate == nil || *w.RecentBurnRate <= 0 || r.AccountKey == "" {
					continue
				}
				for _, eligible := range r.WeeklyEligibleAccounts {
					if eligible != r.AccountKey {
						sources[eligible] = append(sources[eligible], r.AccountKey)
					}
				}
			}
			for i, r := range copied {
				copied[i].WeeklyWorkloadSources = sources[r.AccountKey]
			}
		}
		results[id] = copied
	}
}
