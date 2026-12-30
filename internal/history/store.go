// Package history persists per-(account, window) exponentially weighted
// moving averages of the observed burn rate (percentage-points consumed per
// second). These rates drive the phase-invariant gauge severity math in
// internal/aggregate — see computeGaugeInfo for the consumer. A separate,
// shorter recent rate drives exhaustion forecasts; see recent.go.
//
// The store uses a delta-based EWMA: each call computes the change in
// remaining percentage within a single window, divides it by elapsed time,
// and blends it with the prior rate using a window-specific
// half-life. First observations seed state without producing a rate;
// subsequent observations update it. Exhausted-zero samples are censored
// (the EWMA is frozen, not driven toward zero by artificial quiescence).
//
// Anonymous results (empty AccountID and empty Email) bypass the store —
// they have no stable identity across runs and always cold-start.
//
// The store is expected to be invoked from serial code. internal/app.Runner
// calls UpdateAndGetBurnRates from buildReport AFTER wg.Wait() completes all
// provider goroutines, so no mutex is needed on Store internals.
package history

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"time"

	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/provider"
	"github.com/jacobcxdev/cq/internal/quota"
)

// schemaVersion is the on-disk BurnState schema version. Any mismatch on
// load is treated as cold start (empty state).
const schemaVersion = 2

// stateFileName is the sidecar file name under the cache/history directory.
const stateFileName = "burn_state_v2.json"

// BurnRateKey identifies a single (provider, account, window) burn-rate entry.
// All fields are value types so the struct is comparable and usable as a map
// key.
type BurnRateKey struct {
	ProviderID string
	AccountKey string
	Window     string // quota.WindowName as string
}

// BurnRates is the read-side snapshot returned by the store after processing
// a batch of results. Nil-safe: a nil BurnRates returns (0, false) for any
// Get, which downstream code treats as cold-start.
type BurnRates map[BurnRateKey]float64

// Get returns the EWMA rate in own-pct/s for the given key, or (0, false)
// if no rate is available (cold start, insufficient samples, or nil map).
func (b BurnRates) Get(k BurnRateKey) (float64, bool) {
	if b == nil {
		return 0, false
	}
	r, ok := b[k]
	return r, ok
}

// RateEstimate includes reset recommendation metadata and a recent ETA rate.
// RecentRatePctPerS and its measured interval are populated for a matching,
// fresh observation after warmup. LastSeenUnix dates the latest quota reading.
type RateEstimate struct {
	RatePctPerS       float64
	Samples           int
	LastSeenUnix      int64
	RecentRatePctPerS *float64
	RecentFromUnix    int64
	RecentThroughUnix int64
	WorkloadForecast  *quota.WorkloadForecast
	EligibleAccounts  []string // Observed eligible routes for a homogeneous weekly workload.
	WorkloadActive    *bool    // Nil when local activity cannot be established.
}

// RateEstimates is the rich read-side snapshot for burn-rate consumers.
type RateEstimates map[BurnRateKey]RateEstimate

func (r RateEstimates) Get(k BurnRateKey) (RateEstimate, bool) {
	if r == nil {
		return RateEstimate{}, false
	}
	estimate, ok := r[k]
	return estimate, ok
}

// BurnState is the on-disk persistence schema.
type BurnState struct {
	Version  int                      `json:"version"`
	Accounts map[string]*AccountState `json:"accounts"`
}

// AccountState holds all window states for a single (provider, account).
type AccountState struct {
	ProviderID          string                  `json:"provider_id"`
	AccountKey          string                  `json:"account_key"`
	AllowanceMultiplier int                     `json:"allowance_multiplier,omitempty"`
	Windows             map[string]*WindowState `json:"windows"` // key = window name
}

// WindowState captures the EWMA plus the minimum metadata needed to compute
// the next delta sample.
type WindowState struct {
	Workload                 *workloadSampleHistory `json:"workload,omitempty"`
	EWMARatePctPerS          float64                `json:"ewma_rate_pct_per_s"`
	AllowanceBaselinePending bool                   `json:"allowance_baseline_pending,omitempty"`
	LastSeenUnix             int64                  `json:"last_seen_unix"`
	LastRemainingPct         int                    `json:"last_remaining_pct"`
	LastRemainingPctExact    *float64               `json:"last_remaining_pct_exact,omitempty"`
	LastResetAtUnix          int64                  `json:"last_reset_at_unix"`
	Samples                  int                    `json:"samples"`
	Recent                   *recentBurnState       `json:"recent,omitempty"`
}

// Store persists EWMA burn state using fsutil.FileSystem for dependency
// injection. The tmp+rename pattern mirrors internal/cache.Cache.Put.
type Store struct {
	fs   fsutil.FileSystem
	dir  string
	path string
}

// New creates a history store rooted at dir. The directory is created with
// 0o700 if it does not exist. Callers that pass a nil store into
// internal/app.Runner get cold-start behaviour throughout the gauge math.
func New(fs fsutil.FileSystem, dir string) (*Store, error) {
	if err := fs.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create history dir: %w", err)
	}
	return &Store{
		fs:   fs,
		dir:  dir,
		path: filepath.Join(dir, stateFileName),
	}, nil
}

// load reads the on-disk BurnState. Missing file, corrupt JSON, or a schema
// version mismatch all return an empty (but non-nil) BurnState — cold start.
// I/O errors other than NotExist are surfaced so callers can log them.
func (s *Store) load() (*BurnState, error) {
	data, err := s.fs.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return emptyState(), nil
		}
		return emptyState(), fmt.Errorf("read history: %w", err)
	}
	var state BurnState
	if err := json.Unmarshal(data, &state); err != nil {
		// Corrupt file: degrade to cold start rather than failing.
		fmt.Fprintf(os.Stderr, "cq: history file corrupt, starting fresh: %v\n", err)
		return emptyState(), nil
	}
	if state.Version != schemaVersion {
		return emptyState(), nil
	}
	if state.Accounts == nil {
		state.Accounts = make(map[string]*AccountState)
	}
	return &state, nil
}

// save writes state to disk using the atomic tmp+rename pattern so readers
// never see a torn file.
func (s *Store) save(state *BurnState) error {
	state.Version = schemaVersion
	data, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("marshal history: %w", err)
	}
	tmp := s.path + ".tmp"
	if err := s.fs.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("write history tmp: %w", err)
	}
	if err := s.fs.Rename(tmp, s.path); err != nil {
		s.fs.Remove(tmp)
		return fmt.Errorf("rename history: %w", err)
	}
	return nil
}

// UpdateAndGetBurnRates processes the current batch of results, updates the
// persistent EWMA state, writes it atomically, and returns the current rates.
// Results that are not usable, backfilled from stale cache (CacheAge > 0), or
// anonymous (no AccountID and no Email) are skipped.
//
// The returned BurnRates only contains entries with Samples >= 2, i.e. at
// least one delta has been observed. First observations seed state but
// produce no rate, so downstream code cold-starts for that account+window
// until the next run.
//
// Must be called from serial code.
func (s *Store) UpdateAndGetBurnRates(
	ctx context.Context,
	providerResults map[string][]quota.Result,
	nowEpoch int64,
) (BurnRates, error) {
	rates, _, err := s.UpdateAndGetEstimates(ctx, providerResults, nowEpoch)
	return rates, err
}

// UpdateAndGetEstimates updates history and returns burn rates with confidence metadata.
func (s *Store) UpdateAndGetEstimates(
	ctx context.Context,
	providerResults map[string][]quota.Result,
	nowEpoch int64,
) (BurnRates, RateEstimates, error) {
	_ = ctx // reserved for future cancellation support

	state, err := s.load()
	if err != nil {
		// load already degraded to empty on parse/missing errors, so a
		// non-nil error here means a real I/O failure. Keep going with the
		// empty state and surface the error to the caller for logging.
		state = emptyState()
	}

	observedAt := time.Unix(nowEpoch, 0).UTC()
	workload := s.workloadForResults(providerResults, observedAt)

	for providerID, results := range providerResults {
		if providerID == "" {
			continue
		}
		for _, r := range results {
			if !r.IsUsable() || len(r.Windows) == 0 {
				continue
			}
			// Backfilled-from-stale-cache results would poison the EWMA: a tiny
			// Δt over data that's actually hours old.
			if r.CacheAge > 0 {
				continue
			}
			accountKey := r.AccountID
			if accountKey == "" {
				accountKey = r.Email
			}
			if accountKey == "" {
				continue
			}
			accountFullKey := providerID + "\x00" + accountKey
			acct, ok := state.Accounts[accountFullKey]
			if !ok {
				acct = &AccountState{ProviderID: providerID, AccountKey: accountKey, Windows: make(map[string]*WindowState)}
				state.Accounts[accountFullKey] = acct
			} else if acct.Windows == nil {
				acct.Windows = make(map[string]*WindowState)
			}
			normaliseAccountAllowance(acct, providerID, r.Plan, r.RateLimitTier)

			for winName, w := range r.Windows {
				windowKey := string(winName)
				prev, have := acct.Windows[windowKey]
				if !have {
					// First observation: seed state, no rate sample yet.
					acct.Windows[windowKey] = &WindowState{
						EWMARatePctPerS:       0,
						LastSeenUnix:          nowEpoch,
						LastRemainingPct:      w.RemainingPct,
						LastRemainingPctExact: cloneExact(w.RemainingPctExact),
						LastResetAtUnix:       w.ResetAtUnix,
						Samples:               1,
						Recent:                newRecentBurnState(w, nowEpoch),
					}
					continue
				}
				dt := nowEpoch - prev.LastSeenUnix
				if dt <= 0 {
					// Clock went backward or duplicate observation — preserve
					// prior state unchanged. This is deliberately strict: even
					// a zero-delta would produce a divide-by-zero below.
					continue
				}
				period := int64(quota.PeriodFor(winName).Seconds())
				if period > 0 && dt > period {
					// A gap longer than the window cannot distinguish suspended or
					// unobserved resets from actual consumption. Cold-start instead.
					*prev = WindowState{
						LastSeenUnix:          nowEpoch,
						LastRemainingPct:      w.RemainingPct,
						LastRemainingPctExact: cloneExact(w.RemainingPctExact),
						LastResetAtUnix:       w.ResetAtUnix,
						Samples:               1,
						Recent:                newRecentBurnState(w, nowEpoch),
					}
					continue
				}
				if prev.AllowanceBaselinePending {
					prev.LastSeenUnix = nowEpoch
					prev.LastRemainingPct = w.RemainingPct
					prev.LastRemainingPctExact = cloneExact(w.RemainingPctExact)
					prev.LastResetAtUnix = w.ResetAtUnix
					prev.Recent = newRecentBurnState(w, nowEpoch)
					prev.AllowanceBaselinePending = false
					continue
				}
				updateRecentBurn(prev, w, nowEpoch)
				if providerID == "codex" && winName == quota.Window7Day {
					prev.observeWorkloadWindow(r.AccountKey, workload, w, observedAt)
				}
				if w.ResetAtUnix != prev.LastResetAtUnix || remainingIncreased(prev, w) {
					// A replacement can discard any residual quota. Start a new
					// interval here and preserve the last measured historical rate.
					prev.LastSeenUnix = nowEpoch
					prev.LastRemainingPct = w.RemainingPct
					prev.LastRemainingPctExact = cloneExact(w.RemainingPctExact)
					prev.LastResetAtUnix = w.ResetAtUnix
					continue
				}
				deltaPct := prev.LastRemainingPct - w.RemainingPct

				// Censor negative deltas (the API occasionally reports a small
				// upward adjustment on refresh).
				if deltaPct < 0 {
					deltaPct = 0
				}

				// Exhaustion censoring: if the account is sitting at zero and
				// was at zero before, this sample is censored data, not evidence
				// of zero demand. Freeze the EWMA and update only LastSeenUnix.
				if w.RemainingPct == 0 && deltaPct == 0 && prev.LastRemainingPct == 0 {
					prev.LastSeenUnix = nowEpoch
					prev.LastRemainingPctExact = cloneExact(w.RemainingPctExact)
					prev.LastResetAtUnix = w.ResetAtUnix
					continue
				}

				instantRate := float64(deltaPct) / float64(dt)
				halfLife := halfLifeFor(winName)
				alpha := 1.0 - math.Pow(2.0, -float64(dt)/halfLife)
				prev.EWMARatePctPerS = alpha*instantRate + (1-alpha)*prev.EWMARatePctPerS
				prev.LastSeenUnix = nowEpoch
				prev.LastRemainingPct = w.RemainingPct
				prev.LastRemainingPctExact = cloneExact(w.RemainingPctExact)
				prev.LastResetAtUnix = w.ResetAtUnix
				prev.Samples++
			}
		}
	}

	// Persist — log and continue on write failure so this run's gauge still
	// benefits from the in-memory state.
	var saveErr error
	if err := s.save(state); err != nil {
		saveErr = err
	}

	// Cached snapshots cannot advance persisted observations, but returned rates
	// must still use the allowance basis shown by that snapshot.
	normaliseAllowances(state, providerResults)
	rates, estimates := usageEstimates(state, providerResults, workload, nowEpoch, false)
	return rates, estimates, saveErr
}

// ReadUsageEstimates matches existing burn observations to a fresh usage snapshot.
// Capturing forecast inputs must never advance persisted burn history.
func (s *Store) ReadUsageEstimates(providerResults map[string][]quota.Result, nowEpoch int64) (RateEstimates, error) {
	state, err := s.load()
	if err != nil {
		return nil, err
	}
	normaliseAllowances(state, providerResults)
	workload := s.workloadForResults(providerResults, time.Unix(nowEpoch, 0).UTC())
	_, estimates := usageEstimates(state, providerResults, workload, nowEpoch, true)
	return estimates, nil
}

func normaliseAllowances(state *BurnState, providerResults map[string][]quota.Result) {
	for providerID, results := range providerResults {
		for _, result := range results {
			if !result.IsUsable() || len(result.Windows) == 0 {
				continue
			}
			accountKey := result.AccountID
			if accountKey == "" {
				accountKey = result.Email
			}
			account := state.Accounts[providerID+"\x00"+accountKey]
			if account != nil {
				normaliseAccountAllowance(account, providerID, result.Plan, result.RateLimitTier)
			}
		}
	}
}

func normaliseAccountAllowance(account *AccountState, providerID, plan, tier string) {
	multiplier, known := quota.ParseMultiplier(tier)
	if providerID == string(provider.Codex) {
		multiplier, known = provider.CodexUsageMultiplier(plan, tier)
	}
	if !known {
		return
	}
	if account.AllowanceMultiplier == 0 {
		if len(account.Windows) > 0 {
			account.Windows = make(map[string]*WindowState)
		}
	} else if account.AllowanceMultiplier != multiplier {
		scale := float64(account.AllowanceMultiplier) / float64(multiplier)
		for _, window := range account.Windows {
			window.EWMARatePctPerS *= scale
			window.Recent = nil
			window.Workload = nil
			window.AllowanceBaselinePending = true
		}
	}
	account.AllowanceMultiplier = multiplier
}

func (s *Store) workloadForResults(results map[string][]quota.Result, now time.Time) WorkloadSnapshot {
	if len(results["codex"]) == 0 {
		return WorkloadSnapshot{}
	}
	snap, _ := s.ReadWorkload(now) // Missing workload evidence preserves the measured baseline.
	return snap
}

func usageEstimates(state *BurnState, providerResults map[string][]quota.Result, workload WorkloadSnapshot, nowEpoch int64, preview bool) (BurnRates, RateEstimates) {
	rates := make(BurnRates)
	estimates := make(RateEstimates)
	for _, acct := range state.Accounts {
		if acct == nil {
			continue
		}
		for windowKey, ws := range acct.Windows {
			if ws == nil || ws.Samples < 2 {
				continue
			}
			key := BurnRateKey{
				ProviderID: acct.ProviderID,
				AccountKey: acct.AccountKey,
				Window:     windowKey,
			}
			rates[key] = ws.EWMARatePctPerS
			estimates[key] = RateEstimate{
				RatePctPerS:  ws.EWMARatePctPerS,
				Samples:      ws.Samples,
				LastSeenUnix: ws.LastSeenUnix,
			}
		}
	}

	// Only attach recent rates to matching, sufficiently fresh input snapshots.
	// Cached reads may reuse a forecast but never advance its observations.
	for providerID, results := range providerResults {
		for _, result := range results {
			if !result.IsUsable() || result.Error != nil || result.CacheAge > recentFreshSeconds {
				continue
			}
			accountKey := result.AccountID
			if accountKey == "" {
				accountKey = result.Email
			}
			account := state.Accounts[providerID+"\x00"+accountKey]
			if account == nil {
				continue
			}
			for name, window := range result.Windows {
				key := BurnRateKey{ProviderID: providerID, AccountKey: accountKey, Window: string(name)}
				estimate, ok := estimates[key]
				if !ok {
					continue
				}
				state := account.Windows[string(name)]
				// ReadUsageEstimates owns a private in-memory snapshot. Incorporate a
				// newer provider reading there, even when burn moved since the last poll.
				if preview && result.CacheAge == 0 && nowEpoch > state.LastSeenUnix {
					if state.AllowanceBaselinePending {
						state.Recent = newRecentBurnState(window, nowEpoch)
						state.AllowanceBaselinePending = false
					} else {
						updateRecentBurn(state, window, nowEpoch)
					}
					state.LastSeenUnix = nowEpoch
					state.LastResetAtUnix = window.ResetAtUnix
					state.LastRemainingPct = window.RemainingPct
					state.LastRemainingPctExact = cloneExact(window.RemainingPctExact)
				}
				estimate.RecentRatePctPerS = recentBurnRate(state, window, nowEpoch)
				if providerID == "codex" && name == quota.Window7Day && (result.CacheAge == 0 || result.CachedWeeklyBalance) {
					at := time.Unix(nowEpoch, 0).UTC()
					keys, active := workload.codexWorkloadScope(result.AccountKey, at)
					estimate.WorkloadActive = active
					if estimate.RecentRatePctPerS != nil {
						estimate.EligibleAccounts = keys
						if h := state.Workload; result.CacheAge == 0 && h != nil && h.Route == result.AccountKey && h.Epoch == window.ResetAtUnix {
							estimate.WorkloadForecast = h.forecast(workload, at, *estimate.RecentRatePctPerS)
						}
					}
				}
				if estimate.RecentRatePctPerS != nil {
					estimate.RecentFromUnix = state.Recent.StartedAtUnix
					estimate.RecentThroughUnix = state.Recent.SampleAtUnix
				}
				estimates[key] = estimate
			}
		}
	}
	return rates, estimates
}

func remainingIncreased(prev *WindowState, current quota.Window) bool {
	if prev.LastRemainingPctExact != nil && current.RemainingPctExact != nil {
		return *current.RemainingPctExact > *prev.LastRemainingPctExact
	}
	return current.RemainingPct > prev.LastRemainingPct
}

func cloneExact(value *float64) *float64 {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

// halfLifeFor returns the EWMA half-life in seconds for the given window.
// These are hand-picked ergonomic values, not derived from first principles:
//   - 5h window: 30 minutes — adapts within a single session
//   - 7d window:  6 hours — smooths across sessions but reacts to genuine
//     workload shifts within a fraction of a day
//
// Tuning is an open question; revisit after observing real-world usage.
func halfLifeFor(win quota.WindowName) float64 {
	switch quota.BaseWindow(win) {
	case quota.Window5Hour:
		return 30 * 60 // 1800s
	case quota.Window7Day:
		return 6 * 3600 // 21600s
	default:
		return 30 * 60
	}
}

// HalfLifeForTesting exposes the half-life table for cross-package tests.
// Not part of the public API.
func HalfLifeForTesting(win quota.WindowName) float64 { return halfLifeFor(win) }

func emptyState() *BurnState {
	return &BurnState{
		Version:  schemaVersion,
		Accounts: make(map[string]*AccountState),
	}
}
