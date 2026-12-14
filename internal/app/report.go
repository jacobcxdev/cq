package app

import (
	"context"
	"slices"
	"strconv"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jacobcxdev/cq/internal/aggregate"
	"github.com/jacobcxdev/cq/internal/history"
	"github.com/jacobcxdev/cq/internal/provider"
	"github.com/jacobcxdev/cq/internal/quota"
)

func capitalise(s string) string {
	if s == "" {
		return ""
	}
	r, size := utf8.DecodeRuneInString(s)
	return string(unicode.ToUpper(r)) + s[size:]
}

type Clock interface {
	Now() time.Time
}

type Cache interface {
	Get(ctx context.Context, id string) ([]quota.Result, bool, error)
	Put(ctx context.Context, id string, results []quota.Result) error
	Delete(ctx context.Context, id string) error
	Age(ctx context.Context, id string) (time.Duration, bool)
}

// History abstracts persistent burn rates for forecasts and gauge warnings.
// Without history, the runner uses whole-window averages.
type History interface {
	UpdateAndGetEstimates(ctx context.Context, results map[string][]quota.Result, nowEpoch int64) (history.BurnRates, history.RateEstimates, error)
}

type Renderer interface {
	Render(ctx context.Context, report Report) error
}

type RunRequest struct {
	Providers []provider.ID
	Refresh   bool
}

type Report struct {
	LocalWorkload             *history.WorkloadSummary               `json:"local_workload,omitempty"`
	GeneratedAt               time.Time                              `json:"generated_at"`
	Providers                 []ProviderReport                       `json:"providers"`
	SharedBudgetSubscriptions []quota.SharedBudgetReport             `json:"shared_budget_subscriptions,omitempty"`
	SharedBudgetAggregates    map[string]SharedBudgetAggregateReport `json:"shared_budget_aggregates,omitempty"`
}

type ProviderReport struct {
	ID                 provider.ID                                          `json:"id"`
	Name               string                                               `json:"name"`
	Availability       ProviderAvailability                                 `json:"availability"`
	Results            []quota.Result                                       `json:"results"`
	Aggregate          *AggregateReport                                     `json:"aggregate,omitempty"`
	ProxyEligibility   *ProxyEligibilityReport                              `json:"proxy_eligibility,omitempty"`
	ProxyPools         []ProxyPoolReport                                    `json:"proxy_pools,omitempty"`
	SharedResetPlan    *quota.SharedResetPlanStatus                         `json:"shared_reset_plan,omitempty"`
	AnnouncedReset     *CodexResetAnnouncement                              `json:"announced_reset,omitempty"`
	ZAIResetAccounts   map[string]map[quota.WindowName]ZAIResetWindowReport `json:"zai_reset_accounts,omitempty"`
	ZAIPeakHoldEnabled bool                                                 `json:"-"`
	// CodexResetCreditInventory is presentation metadata for the visible roster.
	CodexResetCreditInventory *quota.ResetCreditInventorySummary `json:"-"`
	CodexAPICredits           *CodexAPICreditDisplay             `json:"-"`

	// DisplayAccountValues maps result indexes to known pool values. It is
	// presentation metadata, not routing input or part of the JSON report.
	DisplayAccountValues map[int]uint32 `json:"-"`
	// DisplayActiveAccounts carries fresh credential defaults for cached rows.
	DisplayActiveAccounts map[int]bool `json:"-"`
}

// CodexAPICreditDisplay holds verified Platform balances for the visible roster.
// Accounts is keyed by canonical email. Total counts each organisation once.
type CodexAPICreditDisplay struct {
	Accounts map[string]CodexAPICreditBalance
	Total    CodexAPICreditBalance
}

type CodexAPICreditBalance struct {
	AvailableMicros int64
	GrantedMicros   int64
}

// ZAIResetWindowReport describes verified cards and the local schedule for one account window.
type ZAIResetWindowReport struct {
	Count              *int       `json:"count,omitempty"`
	NextExpiry         *time.Time `json:"next_expiry,omitempty"`
	PlannedAt          *time.Time `json:"planned_at,omitempty"`
	PinnedAt           *time.Time `json:"pinned_at,omitempty"`
	RecommendedPacePct *int       `json:"recommended_pace_pct,omitempty"`
	AtRisk             int        `json:"at_risk,omitempty"`
}

type CodexResetAnnouncement struct {
	At     time.Time `json:"at"`
	Source string    `json:"source"`
}

type ProviderAvailabilityState string

const (
	ProviderAvailabilityAvailable ProviderAvailabilityState = "available"
	ProviderAvailabilityLimited   ProviderAvailabilityState = "limited"
	ProviderAvailabilityExhausted ProviderAvailabilityState = "exhausted"
)

type ProviderAvailability struct {
	State           ProviderAvailabilityState `json:"state"`
	Guidance        string                    `json:"guidance"`
	Reason          string                    `json:"reason"`
	MinRemainingPct int                       `json:"min_remaining_pct"`
	ResetsInSeconds int64                     `json:"resets_in_s,omitempty"`
}

type AggregateReport struct {
	ProviderID provider.ID                                `json:"provider_id"`
	Kind       string                                     `json:"kind"`
	Summary    aggregate.AccountSummary                   `json:"summary"`
	Windows    map[quota.WindowName]quota.AggregateResult `json:"windows"`
}

type ProxyEligibilityReport struct {
	DiscoveredCount int              `json:"discovered_count"`
	EligibleCount   int              `json:"eligible_count"`
	ExcludedCount   int              `json:"excluded_count"`
	Aggregate       *AggregateReport `json:"aggregate,omitempty"`
}

type ProxyPoolReport struct {
	Name string `json:"name"`
	ProxyEligibilityReport
}

const providerLimitedThresholdPct = 5

func providerAvailability(results []quota.Result, now time.Time) ProviderAvailability {
	best := ProviderAvailability{
		State:           ProviderAvailabilityExhausted,
		Guidance:        "Provider cannot currently be assessed or used because all results are errors.",
		Reason:          "unavailable",
		MinRemainingPct: -1,
	}
	foundUsable := false
	for _, result := range results {
		if !result.IsUsable() {
			continue
		}
		minPct := result.MinRemainingPct()
		if result.Status == quota.StatusExhausted {
			minPct = 0
		}
		resetIn := resetHorizonSeconds(result.Windows, minPct, now)
		if result.Status == quota.StatusExhausted && resetIn == 0 {
			resetIn = soonestResetHorizonSeconds(result.Windows, now)
		}
		availability := availabilityForMargin(minPct, resetIn)
		if !foundUsable || availabilityRank(availability.State) > availabilityRank(best.State) {
			best = availability
			foundUsable = true
		}
	}
	return best
}

func availabilityForMargin(minPct int, resetIn int64) ProviderAvailability {
	if minPct < 0 {
		return ProviderAvailability{
			State:           ProviderAvailabilityAvailable,
			Guidance:        "Provider is available for normal work. Quota margin is currently unknown.",
			Reason:          "unknown_quota",
			MinRemainingPct: -1,
			ResetsInSeconds: resetIn,
		}
	}
	if minPct == 0 {
		return ProviderAvailability{
			State:           ProviderAvailabilityExhausted,
			Guidance:        guidanceWithReset("Provider is exhausted or unavailable for new work. Do not select it unless the user explicitly overrides this decision.", resetIn),
			Reason:          "exhausted_quota",
			MinRemainingPct: 0,
			ResetsInSeconds: resetIn,
		}
	}
	if minPct <= providerLimitedThresholdPct {
		return ProviderAvailability{
			State:           ProviderAvailabilityLimited,
			Guidance:        guidanceWithReset("Provider is available but quota is low. Use only for small, necessary, or user-approved work; prefer another available provider for broad exploration or verification.", resetIn),
			Reason:          "low_remaining_quota",
			MinRemainingPct: minPct,
			ResetsInSeconds: resetIn,
		}
	}
	return ProviderAvailability{
		State:           ProviderAvailabilityAvailable,
		Guidance:        guidanceWithReset("Provider is available for normal work.", resetIn),
		Reason:          "healthy_quota",
		MinRemainingPct: minPct,
		ResetsInSeconds: resetIn,
	}
}

func availabilityRank(state ProviderAvailabilityState) int {
	switch state {
	case ProviderAvailabilityAvailable:
		return 3
	case ProviderAvailabilityLimited:
		return 2
	case ProviderAvailabilityExhausted:
		return 1
	default:
		return 0
	}
}

func resetHorizonSeconds(windows map[quota.WindowName]quota.Window, minPct int, now time.Time) int64 {
	if minPct < 0 {
		return 0
	}
	var soonest int64
	for _, window := range windows {
		if window.RemainingPct != minPct || window.ResetAtUnix <= 0 {
			continue
		}
		resetIn := max(window.ResetAtUnix-now.Unix(), 0)
		if soonest == 0 || resetIn < soonest {
			soonest = resetIn
		}
	}
	return soonest
}

func soonestResetHorizonSeconds(windows map[quota.WindowName]quota.Window, now time.Time) int64 {
	var soonest int64
	for _, window := range windows {
		if window.ResetAtUnix <= 0 {
			continue
		}
		resetIn := max(window.ResetAtUnix-now.Unix(), 0)
		if soonest == 0 || resetIn < soonest {
			soonest = resetIn
		}
	}
	return soonest
}

func guidanceWithReset(guidance string, resetIn int64) string {
	if resetIn <= 0 {
		return guidance
	}
	minutes := (resetIn + 59) / 60
	return guidance + " The limiting window resets in about " + strconv.FormatInt(minutes, 10) + " minutes."
}

func providerFetched(fetched map[provider.ID][]quota.Result) map[string][]quota.Result {
	out := make(map[string][]quota.Result, len(fetched))
	for id, results := range fetched {
		out[string(id)] = results
	}
	return out
}

func naturalSpend(id provider.ID, result quota.Result, now time.Time) *quota.NaturalSpend {
	if !result.IsUsable() || len(result.Windows) == 0 {
		return nil
	}
	depleted := func(name quota.WindowName) bool {
		w, ok := result.Windows[name]
		return ok && w.RemainingPercent() == 0 && (w.ResetAtUnix == 0 || w.ResetAtUnix > now.Unix())
	}
	// Compare weekly allowances when available. A short window still constrains
	// spending. Scoped allowances (such as Z.ai MCP) cannot block general usage.
	_, weekly := result.Windows[quota.Window7Day]
	_, short := result.Windows[quota.Window5Hour]
	if weekly || short {
		windows := []quota.WindowName{quota.Window7Day, quota.Window5Hour}
		for _, name := range windows {
			if depleted(name) {
				return &quota.NaturalSpend{Reason: "depleted", Windows: []quota.WindowName{name}}
			}
		}
		if id == provider.ZAI && (!weekly || !short) {
			return &quota.NaturalSpend{Reason: "unknown"}
		}
		d := quota.NaturalSpendDeadline(result, now, windows...)
		if d.IsZero() {
			return &quota.NaturalSpend{Reason: "unknown"}
		}
		primary := quota.Window7Day
		if !weekly || short && d.Unix() == result.Windows[quota.Window5Hour].ResetAtUnix && d.Unix() != result.Windows[quota.Window7Day].ResetAtUnix {
			primary = quota.Window5Hour
		}
		return &quota.NaturalSpend{DeadlineUnix: d.Unix(), Windows: []quota.WindowName{primary}}
	}
	// Independent model pools have no common blocking window.
	spend := &quota.NaturalSpend{}
	var earliest time.Time
	var empty []quota.WindowName
	for name := range result.Windows {
		if depleted(name) {
			empty = append(empty, name)
			continue
		}
		deadline := quota.NaturalSpendDeadline(result, now, name)
		if deadline.IsZero() {
			continue
		}
		if quota.SpendDeadlineBefore(deadline, earliest) {
			earliest = deadline
			spend.Windows = nil
		}
		if deadline.Equal(earliest) {
			spend.Windows = append(spend.Windows, name)
		}
	}
	if len(empty) == len(result.Windows) {
		slices.Sort(empty)
		return &quota.NaturalSpend{Reason: "depleted", Windows: empty}
	}
	if earliest.IsZero() {
		return &quota.NaturalSpend{Reason: "unknown"}
	}
	spend.DeadlineUnix = earliest.Unix()
	slices.Sort(spend.Windows)
	return spend
}

// buildReport is a pure function that assembles a Report from fetched results.
func buildReport(now time.Time, ordered []provider.ID, fetched map[provider.ID][]quota.Result, burnRates history.BurnRates) Report {
	ordered = slices.Clone(ordered)
	slices.Sort(ordered)
	report := Report{
		GeneratedAt: now,
		Providers:   make([]ProviderReport, 0, len(ordered)),
	}
	for _, id := range ordered {
		results := slices.Clone(fetched[id])
		if id == provider.Codex {
			results = aggregate.ReconcileWeeklyObservations(results, now)
		}
		for i := range results {
			results[i].NaturalSpend = naturalSpend(id, results[i], now)
		}
		pr := ProviderReport{
			ID:           id,
			Name:         capitalise(string(id)),
			Availability: providerAvailability(results, now),
			Results:      results,
		}
		if id == provider.ZAI {
			pr.Name = "Z.ai"
		}
		if windows, summary := aggregate.Compute(results, now.Unix(), string(id), burnRates); len(windows) > 0 && summary != nil {
			pr.Aggregate = &AggregateReport{
				ProviderID: id,
				Kind:       "weighted_pace",
				Summary:    *summary,
				Windows:    windows,
			}
		}
		report.Providers = append(report.Providers, pr)
	}
	return report
}

// AddProxyEligibility adds a proxy-scoped capacity view without changing the
// provider-wide aggregate or the configured routing allowlist.
func AddProxyEligibility(report *Report, id provider.ID, eligible func(quota.Result) bool) {
	if report == nil || eligible == nil {
		return
	}
	for i := range report.Providers {
		pr := &report.Providers[i]
		if pr.ID != id {
			continue
		}
		eligibility := buildProxyEligibilityReport(pr.Results, report.GeneratedAt, id, "proxy_eligible_weighted_pace", eligible)
		pr.ProxyEligibility = &eligibility
		return
	}
}

// AddProxyPool adds one named, bound routing-pool capacity view when it is a
// strict subset of the provider's discovered accounts.
func AddProxyPool(report *Report, id provider.ID, name string, eligible func(quota.Result) bool) {
	if report == nil || name == "" || eligible == nil {
		return
	}
	for i := range report.Providers {
		pr := &report.Providers[i]
		if pr.ID != id {
			continue
		}
		eligibility := buildProxyEligibilityReport(pr.Results, report.GeneratedAt, id, "proxy_pool_weighted_pace", eligible)
		if eligibility.ExcludedCount == 0 {
			return
		}
		pr.ProxyPools = append(pr.ProxyPools, ProxyPoolReport{
			Name:                   name,
			ProxyEligibilityReport: eligibility,
		})
		return
	}
}

func buildProxyEligibilityReport(results []quota.Result, generatedAt time.Time, id provider.ID, kind string, eligible func(quota.Result) bool) ProxyEligibilityReport {
	eligibleResults := make([]quota.Result, 0, len(results))
	for _, result := range results {
		if eligible(result) {
			eligibleResults = append(eligibleResults, result)
		}
	}
	report := ProxyEligibilityReport{
		DiscoveredCount: len(results),
		EligibleCount:   len(eligibleResults),
		ExcludedCount:   len(results) - len(eligibleResults),
	}
	if windows, summary := aggregate.Compute(eligibleResults, generatedAt.Unix(), string(id), nil); len(windows) > 0 && summary != nil {
		report.Aggregate = &AggregateReport{
			ProviderID: id,
			Kind:       kind,
			Summary:    *summary,
			Windows:    windows,
		}
	}
	return report
}
