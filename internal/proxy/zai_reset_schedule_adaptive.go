package proxy

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/jacobcxdev/cq/internal/history"
	zaiprov "github.com/jacobcxdev/cq/internal/provider/zai"
	"github.com/jacobcxdev/cq/internal/quota"
)

const zaiAdaptiveRefresh = 45 * time.Second
const zaiAdaptiveProjectionHorizon = 30 * 24 * time.Hour

// ZAIAdaptiveResetPlan is an advisory snapshot, never an execution authority.
// An absent account or window has no confirmed inventory in this snapshot.
type ZAIAdaptiveResetPlan struct {
	AsOf     time.Time                 `json:"as_of"`
	Accounts []ZAIAdaptiveResetAccount `json:"accounts"`
}

type ZAIAdaptiveResetAccount struct {
	RoutingTier      string                                          `json:"routing_tier,omitempty"`
	RoutingTransport string                                          `json:"routing_transport,omitempty"`
	AccountID        string                                          `json:"account_id"`
	Windows          map[quota.WindowName]ZAIAdaptiveResetWindowPlan `json:"windows"`
}

type ZAIAdaptiveResetWindowPlan struct {
	Count              int        `json:"count"`
	NextExpiry         *time.Time `json:"next_expiry,omitempty"`
	PlannedAt          *time.Time `json:"planned_at,omitempty"`
	AtRisk             int        `json:"at_risk"`
	RecommendedPacePct *int       `json:"recommended_pace_pct,omitempty"`
	RoutingDeadline    *time.Time `json:"routing_deadline,omitempty"`
}

type zaiProjectedWindow struct {
	remaining float64
	rate      float64
	refill    time.Time
	period    time.Duration
}

func zaiAdaptiveWindowName(window string) quota.WindowName {
	if window == "5h" {
		return quota.Window5Hour
	}
	return quota.Window7Day
}

const zaiShortPerWeeklyPoint = 100 / quota.ZAIFiveHourWeeklyPoints

// Both windows measure the same work. Prefer the finer five-hour observation,
// including measured idle, before falling back to the weekly observation.
func zaiRecentShortRate(usage quota.Result) (float64, bool) {
	for _, name := range []quota.WindowName{quota.Window5Hour, quota.Window7Day} {
		if recent := usage.Windows[name].RecentBurnRate; recent != nil && *recent >= 0 && !math.IsInf(*recent, 0) {
			if name == quota.Window7Day {
				return *recent * zaiShortPerWeeklyPoint, true
			}
			return *recent, true
		}
	}
	return 0, false
}

func zaiAdaptiveWindows(now time.Time, usage quota.Result) map[quota.WindowName]zaiProjectedWindow {
	windows := make(map[quota.WindowName]zaiProjectedWindow, 2)
	for name, period := range map[quota.WindowName]time.Duration{quota.Window5Hour: 5 * time.Hour, quota.Window7Day: 7 * 24 * time.Hour} {
		window, exists := usage.Windows[name]
		if !exists {
			continue
		}
		remaining := window.RemainingPercent()
		if remaining < 0 || remaining > 100 || math.IsNaN(remaining) {
			continue
		}
		refill := time.Unix(window.ResetAtUnix, 0)
		rate, _ := window.PlanningBurnRate(int64(period/time.Second), now.Unix())
		windows[name] = zaiProjectedWindow{remaining: remaining, rate: rate, refill: refill, period: period}
	}
	short, weekly := windows[quota.Window5Hour], windows[quota.Window7Day]
	if short.refill.After(now) && weekly.refill.After(now) {
		if recent, ok := zaiRecentShortRate(usage); ok {
			short.rate = recent
		} else if short.rate == 0 {
			short.rate = weekly.rate * zaiShortPerWeeklyPoint
		}
		weekly.rate = short.rate / zaiShortPerWeeklyPoint
		windows[quota.Window5Hour], windows[quota.Window7Day] = short, weekly
	}
	return windows
}

// Weekly exhaustion strands any short allowance. Conversely, redeeming a
// short card while weekly is exhausted would restore no usable allowance.
func zaiAdaptiveBlockedWindow(windows map[quota.WindowName]zaiProjectedWindow) quota.WindowName {
	if window, ok := windows[quota.Window7Day]; ok && window.remaining == 0 {
		return quota.Window7Day
	}
	if window, ok := windows[quota.Window5Hour]; ok && window.remaining == 0 {
		return quota.Window5Hour
	}
	return ""
}

func zaiAdaptiveRefillKnown(windows map[quota.WindowName]zaiProjectedWindow, now time.Time) bool {
	for _, window := range windows {
		// A full unprimed window can coexist with a usable timed window. A
		// stale clock on a partially used window cannot establish depletion.
		if !window.refill.After(now) && window.remaining != 100 {
			return false
		}
	}
	return true
}

func zaiAdaptiveCanRedeem(now time.Time, windows map[quota.WindowName]zaiProjectedWindow, credit zaiprov.ResetCredit) bool {
	name := zaiAdaptiveWindowName(credit.Window)
	window, exists := windows[name]
	weekly, hasWeekly := windows[quota.Window7Day]
	return exists && (name == quota.Window7Day || hasWeekly && weekly.remaining > 0) && zaiAdaptiveBlockedWindow(windows) == name && zaiAdaptiveRefillKnown(windows, now) &&
		credit.ExpiresAt != nil && credit.ExpiresAt.After(now) && !credit.ExpiresAt.After(window.refill)
}

func planZAIAdaptiveAccount(now time.Time, usage quota.Result, cards []zaiprov.ResetCredit, entries []ZAIResetScheduleEntry, holdDuringPeak bool) (map[quota.WindowName]ZAIAdaptiveResetWindowPlan, zaiprov.ResetCredit) {
	observed := zaiAdaptiveWindows(now, usage)
	forecasts := make(map[quota.WindowName]ZAIAdaptiveResetWindowPlan, 2)
	cardEntries := make(map[string]ZAIResetScheduleEntry)
	fixedPending := false
	for _, entry := range entries {
		cardEntries[entry.CreditID] = entry
		fixedPending = fixedPending || entry.State == "running" || entry.State == "ambiguous" || !entry.Adaptive && entry.State == "pending"
	}
	eligible := make([]zaiprov.ResetCredit, 0, len(cards))
	for _, card := range cards {
		if !card.Available || (card.Window != "5h" && card.Window != "7d") || card.ExpiresAt != nil && !card.ExpiresAt.After(now) {
			continue
		}
		name := zaiAdaptiveWindowName(card.Window)
		summary := forecasts[name]
		summary.Count++
		if card.ExpiresAt != nil && (summary.NextExpiry == nil || card.ExpiresAt.Before(*summary.NextExpiry)) {
			summary.NextExpiry = card.ExpiresAt
		}
		entry := cardEntries[card.ID]
		if card.ExpiresAt != nil && (entry.ID == "" || entry.Adaptive && entry.State == "pending") {
			eligible = append(eligible, card)
		}
		forecasts[name] = summary
	}
	if fixedPending || !zaiAdaptiveRefillKnown(observed, now) {
		return forecasts, zaiprov.ResetCredit{}
	}
	slices.SortFunc(eligible, func(a, b zaiprov.ResetCredit) int {
		if byExpiry := a.ExpiresAt.Compare(*b.ExpiresAt); byExpiry != 0 {
			return byExpiry
		}
		return cmp.Compare(a.ID, b.ID)
	})
	planned, due := projectZAIAdaptiveResets(now, observed, eligible, holdDuringPeak)
	for _, card := range eligible {
		name := zaiAdaptiveWindowName(card.Window)
		summary := forecasts[name]
		if at, ok := planned[card.ID]; ok {
			if summary.PlannedAt == nil || at.Before(*summary.PlannedAt) {
				summary.PlannedAt = &at
			}
		} else if !card.ExpiresAt.After(now.Add(zaiAdaptiveProjectionHorizon)) {
			summary.AtRisk++
			if summary.RecommendedPacePct == nil {
				if pace := zaiAdaptiveExpiryPace(now, observed, card, holdDuringPeak); pace != nil {
					summary.RecommendedPacePct = pace
					summary.RoutingDeadline = card.ExpiresAt
				}
			}
		}
		forecasts[name] = summary
	}
	return forecasts, due
}

func projectZAIAdaptiveResets(now time.Time, observed map[quota.WindowName]zaiProjectedWindow, cards []zaiprov.ResetCredit, holdDuringPeak bool) (map[string]time.Time, zaiprov.ResetCredit) {
	plan := make(map[string]time.Time)
	if len(cards) == 0 || len(observed) == 0 {
		return plan, zaiprov.ResetCredit{}
	}
	windows := make(map[quota.WindowName]zaiProjectedWindow, len(observed))
	for name, window := range observed {
		windows[name] = window
	}
	var due zaiprov.ResetCredit
	horizon := now.Add(zaiAdaptiveProjectionHorizon)
	cursor := now
	for cursor.Before(horizon) && cursor.Before(*cards[len(cards)-1].ExpiresAt) {
		peak, boundary := zaiprov.CodingPeakAt(cursor)
		onHold := holdDuringPeak && peak
		for _, card := range cards {
			if _, used := plan[card.ID]; used || onHold || !zaiAdaptiveCanRedeem(cursor, windows, card) {
				continue
			}
			plan[card.ID] = cursor
			if cursor.Equal(now) {
				due = card
			}
			for name, window := range windows {
				if name == quota.Window5Hour || card.Window == "7d" {
					window.remaining, window.refill = 100, cursor.Add(window.period)
					windows[name] = window
				}
			}
			break
		}
		next := horizon
		if holdDuringPeak && boundary.Before(next) {
			next = boundary
		}
		burns := !onHold && zaiAdaptiveBlockedWindow(windows) == ""
		for _, window := range windows {
			if window.refill.After(cursor) && window.refill.Before(next) {
				next = window.refill
			}
			if burns && window.rate > 0 && window.remaining > 0 {
				seconds := window.remaining / window.rate
				if seconds < next.Sub(cursor).Seconds() {
					next = cursor.Add(max(time.Nanosecond, time.Duration(math.Round(seconds*float64(time.Second)))))
				}
			}
		}
		for name, window := range windows {
			if next.Equal(window.refill) {
				window.remaining, window.refill = 100, next.Add(window.period)
			} else if burns {
				window.remaining = max(0, window.remaining-window.rate*next.Sub(cursor).Seconds())
				if window.remaining < 1e-10 {
					window.remaining = 0
				}
			}
			windows[name] = window
		}
		cursor = next
	}
	return plan, due
}

func zaiAdaptiveExpiryPace(now time.Time, windows map[quota.WindowName]zaiProjectedWindow, card zaiprov.ResetCredit, holdDuringPeak bool) *int {
	name := zaiAdaptiveWindowName(card.Window)
	window, ok := windows[name]
	seconds := card.ExpiresAt.Sub(now).Seconds() - 1
	if holdDuringPeak {
		for cursor := now; cursor.Before(*card.ExpiresAt); {
			peak, boundary := zaiprov.CodingPeakAt(cursor)
			if peak {
				seconds -= min(boundary.Sub(cursor), card.ExpiresAt.Sub(cursor)).Seconds()
			}
			cursor = boundary
		}
	}
	_, hasWeekly := windows[quota.Window7Day]
	if !ok || !hasWeekly || seconds <= 0 || card.ExpiresAt.After(window.refill) || window.rate <= 0 || window.remaining <= 0 {
		return nil
	}
	pace := math.Ceil(100 * window.remaining / (window.rate * seconds))
	if pace <= 100 || pace > float64(math.MaxInt32) {
		return nil
	}
	for otherName, other := range windows {
		if otherName != name && (other.remaining == 0 || other.remaining < other.rate*seconds*pace/100) {
			return nil
		}
	}
	pct := int(pace)
	return &pct
}

func (s *ZAIResetScheduler) readAdaptiveQuota(ctx context.Context, accounts []zaiprov.Account, now time.Time) ([]quota.Result, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if s.Executor.Client.HTTP == nil {
		return nil, errors.New("Z.ai quota observation unavailable")
	}
	provider := zaiprov.NewAccounts(s.Executor.Client.HTTP, func() ([]zaiprov.Account, error) { return accounts, nil })
	return provider.Fetch(ctx, now)
}

var errZAIAdaptiveQuotaChanged = errors.New("Z.ai quota changed before adaptive reset")

func (s *ZAIResetScheduler) adaptivePeakHold() bool {
	return s.HoldDuringPeak != nil && s.HoldDuringPeak()
}

func (s *ZAIResetScheduler) checkAdaptiveQuota(ctx context.Context, account zaiprov.Account, credit zaiprov.ResetCredit) error {
	now := s.Executor.Now()
	results, err := s.readAdaptiveQuota(ctx, []zaiprov.Account{account}, now)
	if err != nil || len(results) != 1 || results[0].AccountID != account.ID || !zaiprov.IsCodingPlanQuota(results[0]) {
		return errors.New("fresh Z.ai quota unavailable before adaptive reset")
	}
	now = s.Executor.Now()
	peak, _ := zaiprov.CodingPeakAt(now)
	if s.adaptivePeakHold() && peak || !zaiAdaptiveCanRedeem(now, zaiAdaptiveWindows(now, results[0]), credit) {
		return errZAIAdaptiveQuotaChanged
	}
	return nil
}

type zaiAdaptiveObservation struct {
	cards []zaiprov.ResetCredit
	usage quota.Result
}

func zaiAdaptiveRefreshDue(state ZAIResetScheduleState, now time.Time) bool {
	if !state.Enabled || !state.Adaptive {
		return false
	}
	plan := state.AdaptivePlan
	if plan == nil || now.Before(plan.AsOf) || now.Sub(plan.AsOf) >= zaiAdaptiveRefresh {
		return true
	}
	for _, account := range plan.Accounts {
		for _, window := range account.Windows {
			if at := window.PlannedAt; at != nil && at.After(plan.AsOf) && !at.After(now) {
				return true
			}
		}
	}
	return false
}

func (s *ZAIResetScheduler) observeAdaptive(ctx context.Context, accounts []zaiprov.Account, now time.Time) (map[string]zaiAdaptiveObservation, error) {
	eligible := make([]zaiprov.Account, 0, len(accounts))
	for _, account := range accounts {
		if account.Transport != "zcode-start" && zaiPrimerAccountID(account.ID) {
			eligible = append(eligible, account)
		}
	}
	inventories := s.readAdaptiveInventories(ctx, eligible, now)
	byID := make(map[string]quota.Result, len(eligible))
	if len(eligible) > 0 {
		results, _ := s.readAdaptiveQuota(ctx, eligible, now)
		if s.ReadUsageEstimates != nil {
			estimates, _ := s.ReadUsageEstimates(map[string][]quota.Result{"zai": results}, now.Unix())
			for i := range results {
				for name, window := range results[i].Windows {
					key := history.BurnRateKey{ProviderID: "zai", AccountKey: results[i].AccountID, Window: string(name)}
					window.RecentBurnRate = estimates[key].RecentRatePctPerS
					results[i].Windows[name] = window
				}
			}
		}
		for _, result := range results {
			if zaiprov.IsCodingPlanQuota(result) {
				byID[result.AccountID] = result
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	observed := make(map[string]zaiAdaptiveObservation, len(eligible))
	for i, account := range eligible {
		if inventories[i] != nil {
			observed[account.ID] = zaiAdaptiveObservation{cards: inventories[i], usage: byID[account.ID]}
		}
	}
	return observed, nil
}

// planAdaptive records advisory forecasts and prepares only cards that the
// latest observation would redeem now. Future dates have no execute authority.
func (s *ZAIResetScheduler) planAdaptive(state *ZAIResetScheduleState, accounts []zaiprov.Account, observations map[string]zaiAdaptiveObservation, now time.Time) (map[string]string, error) {
	if observations == nil || !zaiAdaptiveRefreshDue(*state, now) {
		return nil, nil
	}
	entries := make(map[string][]ZAIResetScheduleEntry)
	for _, entry := range state.executionEntries() {
		entries[entry.AccountID] = append(entries[entry.AccountID], *entry)
	}
	poolRates := zaiAdaptivePoolRates(accounts, observations, now)
	plan := &ZAIAdaptiveResetPlan{AsOf: now.UTC(), Accounts: []ZAIAdaptiveResetAccount{}}
	due := make(map[string]string)
	holdDuringPeak := s.adaptivePeakHold()
	for _, account := range accounts {
		obs, exists := observations[account.ID]
		if !exists || account.Transport == "zcode-start" {
			continue
		}
		windows, card := planZAIAdaptiveAccount(now, obs.usage, obs.cards, entries[account.ID], holdDuringPeak)
		var routingTier string
		for name, window := range windows {
			if window.RoutingDeadline == nil {
				continue
			}
			key := zaiAdaptiveDemandKey{account.Transport, obs.usage.RateLimitTier, name}
			rate := zaiAdaptiveRecentRate(obs.usage, name, now)
			if rate <= 0 || poolRates[key] < rate*float64(*window.RecommendedPacePct)/100 {
				window.RoutingDeadline = nil
				windows[name] = window
			} else {
				routingTier = obs.usage.RateLimitTier
			}
		}
		for name := range zaiAdaptiveWindows(now, obs.usage) {
			if _, exists := windows[name]; !exists {
				windows[name] = ZAIAdaptiveResetWindowPlan{}
			}
		}
		if !zaiprov.IsCodingPlanQuota(obs.usage) {
			for name, window := range windows {
				window.AtRisk = 0
				windows[name] = window
			}
		}
		plan.Accounts = append(plan.Accounts, ZAIAdaptiveResetAccount{AccountID: account.ID, RoutingTier: routingTier, RoutingTransport: account.Transport, Windows: windows})
		if card.ID != "" && s.prepareAdaptiveEntry(state, account.ID, card, now) {
			due[account.ID] = card.ID
		}
	}
	state.AdaptivePlan = plan
	return due, s.Store.save(*state)
}

func (s *ZAIResetScheduler) readAdaptiveInventories(ctx context.Context, accounts []zaiprov.Account, now time.Time) [][]zaiprov.ResetCredit {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	inventories := make([][]zaiprov.ResetCredit, len(accounts))
	var group sync.WaitGroup
	for slot := range min(4, len(accounts)) {
		group.Go(func() {
			for i := slot; i < len(accounts); i += 4 {
				func() {
					defer func() { _ = recover() }()
					account := accounts[i]
					inventory, err := s.Executor.Client.ListAccount(ctx, &account, now)
					if err == nil {
						inventories[i] = append([]zaiprov.ResetCredit{}, inventory.Credits...)
					}
				}()
			}
		})
	}
	group.Wait()
	return inventories
}

func (s *ZAIResetScheduler) prepareAdaptiveEntry(state *ZAIResetScheduleState, accountID string, card zaiprov.ResetCredit, now time.Time) bool {
	for i := range state.AdaptiveEntries {
		entry := &state.AdaptiveEntries[i]
		if entry.AccountID == accountID && entry.CreditID == card.ID {
			if entry.Adaptive && entry.State == "pending" {
				entry.At, entry.ExpiresAt = now.UTC(), card.ExpiresAt
				return true
			}
			return false
		}
	}
	entry := ZAIResetScheduleEntry{ID: rand.Text(), AccountID: accountID, CreditID: card.ID, Window: card.Window, Adaptive: true, At: now.UTC(), ExpiresAt: card.ExpiresAt, State: "pending"}
	if !validZAIResetScheduleEntry(entry) {
		return false
	}
	state.AdaptiveEntries = append(state.AdaptiveEntries, entry)
	return true
}

type zaiAdaptiveDemandKey struct {
	transport string
	tier      string
	window    quota.WindowName
}

// Rates can be pooled only for comparable, healthy accounts. A cold-start
// cycle average may inform advice but cannot prove that rerouting will help.
func zaiAdaptivePoolRates(accounts []zaiprov.Account, observations map[string]zaiAdaptiveObservation, now time.Time) map[zaiAdaptiveDemandKey]float64 {
	rates := make(map[zaiAdaptiveDemandKey]float64)
	for _, account := range accounts {
		usage := observations[account.ID].usage
		if usage.RateLimitTier == "" || !zaiprov.IsCodingPlanQuota(usage) {
			continue
		}
		for _, name := range []quota.WindowName{quota.Window5Hour, quota.Window7Day} {
			key := zaiAdaptiveDemandKey{account.Transport, usage.RateLimitTier, name}
			rates[key] += zaiAdaptiveRecentRate(usage, name, now)
		}
	}
	return rates
}

func zaiAdaptiveRecentRate(usage quota.Result, name quota.WindowName, now time.Time) float64 {
	for _, name := range []quota.WindowName{quota.Window5Hour, quota.Window7Day} {
		window, ok := usage.Windows[name]
		if !ok || window.RemainingPercent() <= 0 || window.ResetAtUnix <= now.Unix() {
			return 0
		}
	}
	rate, _ := zaiRecentShortRate(usage)
	if name == quota.Window7Day {
		return rate / zaiShortPerWeeklyPoint
	}
	return rate
}
