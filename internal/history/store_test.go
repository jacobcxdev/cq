package history

import (
	"context"
	"encoding/json"
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/quota"
)

func updateTestBurnRates(s *Store, ctx context.Context, results []quota.Result, now int64) (BurnRates, error) {
	return s.UpdateAndGetBurnRates(ctx, map[string][]quota.Result{"test": results}, now)
}

func TestBurnRatesRemainScopedAcrossProvidersWithSharedAccountIdentity(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	window := func(remaining int) []quota.Result {
		return []quota.Result{{Status: quota.StatusOK, AccountID: "shared", Windows: map[quota.WindowName]quota.Window{quota.Window5Hour: {RemainingPct: remaining, ResetAtUnix: 18_000}}}}
	}
	if _, err := s.UpdateAndGetBurnRates(ctx, map[string][]quota.Result{"claude": window(100), "codex": window(100)}, 100); err != nil {
		t.Fatal(err)
	}
	rates, err := s.UpdateAndGetBurnRates(ctx, map[string][]quota.Result{"claude": window(90), "codex": window(80)}, 110)
	if err != nil {
		t.Fatal(err)
	}
	claudeRate, claudeOK := rates.Get(BurnRateKey{ProviderID: "claude", AccountKey: "shared", Window: "5h"})
	codexRate, codexOK := rates.Get(BurnRateKey{ProviderID: "codex", AccountKey: "shared", Window: "5h"})
	if !claudeOK || !codexOK || claudeRate <= 0 || codexRate <= claudeRate {
		t.Fatalf("rates = claude %v/%v codex %v/%v", claudeRate, claudeOK, codexRate, codexOK)
	}
}

const testDir = "/cache/cq"

// newTestStore returns a fresh Store backed by a MemFS.
func newTestStore(t *testing.T) (*Store, *fsutil.MemFS) {
	t.Helper()
	fs := fsutil.NewMemFS()
	s, err := New(fs, testDir)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s, fs
}

func makeResult(accountID string, windows map[quota.WindowName]quota.Window) quota.Result {
	return quota.Result{
		AccountID: accountID,
		Status:    quota.StatusOK,
		Windows:   windows,
	}
}

func TestStoreFirstObservationNoRate(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	now := int64(1_000_000)

	results := []quota.Result{
		makeResult("acct1", map[quota.WindowName]quota.Window{
			quota.Window5Hour: {RemainingPct: 80, ResetAtUnix: now + 9_000},
		}),
	}
	rates, err := updateTestBurnRates(s, ctx, results, now)
	if err != nil {
		t.Fatalf("UpdateAndGetBurnRates: %v", err)
	}
	if len(rates) != 0 {
		t.Errorf("first observation produced rates = %v, want empty", rates)
	}

	// Verify the state was persisted with Samples=1.
	state, err := s.load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	acct := state.Accounts["test\x00acct1"]
	if acct == nil {
		t.Fatal("expected acct1 entry in state")
	}
	w := acct.Windows["5h"]
	if w == nil {
		t.Fatal("expected 5h window state")
	}
	if w.Samples != 1 {
		t.Errorf("Samples = %d, want 1", w.Samples)
	}
	if w.LastRemainingPct != 80 {
		t.Errorf("LastRemainingPct = %d, want 80", w.LastRemainingPct)
	}
}

func TestStoreSecondObservationEWMAUpdate(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	now := int64(1_000_000)
	reset := now + 9_000

	// First observation: seed.
	_, err := updateTestBurnRates(s, ctx, []quota.Result{
		makeResult("acct1", map[quota.WindowName]quota.Window{
			quota.Window5Hour: {RemainingPct: 100, ResetAtUnix: reset},
		}),
	}, now)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}

	// Second observation 60s later: consumed 5 percentage points.
	dt := int64(60)
	rates, err := updateTestBurnRates(s, ctx, []quota.Result{
		makeResult("acct1", map[quota.WindowName]quota.Window{
			quota.Window5Hour: {RemainingPct: 95, ResetAtUnix: reset},
		}),
	}, now+dt)
	if err != nil {
		t.Fatalf("second obs: %v", err)
	}

	// α = 1 - 2^(-60/1800) ≈ 0.02284
	// ewma = α * (5/60) + (1-α)*0 = α * 0.08333 ≈ 0.001903
	key := BurnRateKey{ProviderID: "test", AccountKey: "acct1", Window: "5h"}
	got, ok := rates.Get(key)
	if !ok {
		t.Fatal("expected rate after second observation")
	}
	alpha := 1.0 - math.Pow(2, -float64(dt)/halfLifeFor(quota.Window5Hour))
	want := alpha * (5.0 / 60.0)
	if math.Abs(got-want) > 1e-9 {
		t.Errorf("ewma = %.9f, want %.9f", got, want)
	}
}

func TestStoreRescalesBurnRateWhenAllowanceChanges(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	now := int64(1_000_000)
	reset := now + int64((7 * 24 * time.Hour).Seconds())
	key := BurnRateKey{ProviderID: "codex", AccountKey: "acct1", Window: "7d"}
	observe := func(at, resetAt int64, remaining int, plan, tier string) RateEstimate {
		t.Helper()
		_, estimates, err := s.UpdateAndGetEstimates(ctx, map[string][]quota.Result{"codex": {{
			AccountID: "acct1", Plan: plan, RateLimitTier: tier, Status: quota.StatusOK,
			Windows: map[quota.WindowName]quota.Window{
				quota.Window7Day: {RemainingPct: remaining, ResetAtUnix: resetAt},
			},
		}}}, at)
		if err != nil {
			t.Fatal(err)
		}
		return estimates[key]
	}

	observe(now, reset, 100, "pro", "codex_pro_20x")
	before := observe(now+3600, reset, 90, "pro", "codex_pro_20x")
	after := observe(now+7200, reset+int64((7*24*time.Hour).Seconds()), 100, "promax", "codex_promax_50x")

	// The same absolute demand consumes 20/50 as many percentage points on
	// the larger allowance. The planner multiplies this rate by the current
	// allowance, so the weighted demand must remain unchanged.
	want := before.RatePctPerS * 20.0 / 50.0
	if math.Abs(after.RatePctPerS-want) > 1e-12 {
		t.Fatalf("50x rate = %.12g, want %.12g from 20x history", after.RatePctPerS, want)
	}
}

func TestReadUsageEstimatesRescalesChangedAllowanceWithoutPersisting(t *testing.T) {
	s, fsys := newTestStore(t)
	ctx := context.Background()
	now := int64(1_000_000)
	reset := now + int64((7 * 24 * time.Hour).Seconds())
	key := BurnRateKey{ProviderID: "codex", AccountKey: "acct1", Window: "7d"}
	result := func(remaining int, tier string) map[string][]quota.Result {
		return map[string][]quota.Result{"codex": {{
			AccountID: "acct1", RateLimitTier: tier, Status: quota.StatusOK,
			Windows: map[quota.WindowName]quota.Window{
				quota.Window7Day: {RemainingPct: remaining, ResetAtUnix: reset},
			},
		}}}
	}

	if _, _, err := s.UpdateAndGetEstimates(ctx, result(100, "codex_pro_20x"), now); err != nil {
		t.Fatal(err)
	}
	_, before, err := s.UpdateAndGetEstimates(ctx, result(90, "codex_pro_20x"), now+3600)
	if err != nil {
		t.Fatal(err)
	}
	persistedBefore, _ := fsys.ReadFile(s.path)

	preview, err := s.ReadUsageEstimates(result(100, "codex_promax_50x"), now+7200)
	if err != nil {
		t.Fatal(err)
	}
	want := before[key].RatePctPerS * 20.0 / 50.0
	if got := preview[key]; math.Abs(got.RatePctPerS-want) > 1e-12 || got.RecentRatePctPerS != nil {
		t.Fatalf("preview after 20x to 50x = %+v, want rate %.12g with fresh recent baseline", got, want)
	}
	persistedAfter, _ := fsys.ReadFile(s.path)
	if string(persistedBefore) != string(persistedAfter) {
		t.Fatal("allowance-normalised preview changed stored burn history")
	}
}

func TestReadUsageEstimatesUsesCodexPlanWhenTierIsEmpty(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	now := int64(1_000_000)
	reset := now + int64((7 * 24 * time.Hour).Seconds())
	result := func(remaining int, plan, tier string) map[string][]quota.Result {
		return map[string][]quota.Result{"codex": {{
			AccountID: "acct1", Plan: plan, RateLimitTier: tier, Status: quota.StatusOK,
			Windows: map[quota.WindowName]quota.Window{
				quota.Window7Day: {RemainingPct: remaining, ResetAtUnix: reset},
			},
		}}}
	}
	key := BurnRateKey{ProviderID: "codex", AccountKey: "acct1", Window: "7d"}

	if _, _, err := s.UpdateAndGetEstimates(ctx, result(100, "pro", "codex_pro_20x"), now); err != nil {
		t.Fatal(err)
	}
	_, before, err := s.UpdateAndGetEstimates(ctx, result(90, "pro", "codex_pro_20x"), now+3600)
	if err != nil {
		t.Fatal(err)
	}
	preview, err := s.ReadUsageEstimates(result(100, "plus", ""), now+7200)
	if err != nil {
		t.Fatal(err)
	}
	want := before[key].RatePctPerS * 20
	if got := preview[key]; math.Abs(got.RatePctPerS-want) > 1e-12 || got.RecentRatePctPerS != nil {
		t.Fatalf("preview after 20x to Plus = %+v, want rate %.12g with fresh recent baseline", got, want)
	}
}

func TestUpdateReturnsRateNormalisedToCachedSnapshotWithoutPersistingIt(t *testing.T) {
	s, fsys := newTestStore(t)
	ctx := context.Background()
	now := int64(1_000_000)
	reset := now + int64((7 * 24 * time.Hour).Seconds())
	result := func(remaining int, tier string, cacheAge int64) map[string][]quota.Result {
		return map[string][]quota.Result{"codex": {{
			AccountID: "acct1", RateLimitTier: tier, Status: quota.StatusOK, CacheAge: cacheAge,
			Windows: map[quota.WindowName]quota.Window{
				quota.Window7Day: {RemainingPct: remaining, ResetAtUnix: reset},
			},
		}}}
	}
	key := BurnRateKey{ProviderID: "codex", AccountKey: "acct1", Window: "7d"}

	if _, _, err := s.UpdateAndGetEstimates(ctx, result(100, "codex_pro_20x", 0), now); err != nil {
		t.Fatal(err)
	}
	_, before, err := s.UpdateAndGetEstimates(ctx, result(90, "codex_pro_20x", 0), now+3600)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.UpdateAndGetEstimates(ctx, result(100, "codex_promax_50x", 0), now+7200); err != nil {
		t.Fatal(err)
	}
	persisted50x, _ := fsys.ReadFile(s.path)

	_, cached20x, err := s.UpdateAndGetEstimates(ctx, result(90, "codex_pro_20x", 60), now+7260)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := cached20x[key].RatePctPerS, before[key].RatePctPerS; math.Abs(got-want) > 1e-12 {
		t.Fatalf("cached 20x snapshot rate = %.12g, want %.12g", got, want)
	}
	persistedAfter, _ := fsys.ReadFile(s.path)
	if string(persisted50x) != string(persistedAfter) {
		t.Fatal("cached snapshot allowance changed stored burn history")
	}
}

func TestStoreReanchorsWindowOmittedDuringAllowanceChange(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	now := int64(1_000_000)
	reset5h := now + int64((5 * time.Hour).Seconds())
	reset7d := now + int64((7 * 24 * time.Hour).Seconds())
	key5h := BurnRateKey{ProviderID: "codex", AccountKey: "acct1", Window: "5h"}
	observe := func(at int64, tier string, remaining5h *int, remaining7d int) RateEstimates {
		t.Helper()
		windows := map[quota.WindowName]quota.Window{
			quota.Window7Day: {RemainingPct: remaining7d, ResetAtUnix: reset7d},
		}
		if remaining5h != nil {
			windows[quota.Window5Hour] = quota.Window{RemainingPct: *remaining5h, ResetAtUnix: reset5h}
		}
		_, estimates, err := s.UpdateAndGetEstimates(ctx, map[string][]quota.Result{"codex": {{
			AccountID: "acct1", RateLimitTier: tier, Status: quota.StatusOK, Windows: windows,
		}}}, at)
		if err != nil {
			t.Fatal(err)
		}
		return estimates
	}

	full := 100
	tenBurned := 90
	observe(now, "codex_pro_20x", &full, 100)
	before := observe(now+3600, "codex_pro_20x", &tenBurned, 90)
	observe(now+7200, "codex_promax_50x", nil, 88)
	twentyRemaining := 80
	reappeared := observe(now+10800, "codex_promax_50x", &twentyRemaining, 85)
	scaled := before[key5h].RatePctPerS * 20.0 / 50.0
	if got := reappeared[key5h].RatePctPerS; math.Abs(got-scaled) > 1e-12 {
		t.Fatalf("omitted 5h window blended old allowance: got %.12g, want %.12g", got, scaled)
	}

	nineteenRemaining := 79
	after := observe(now+14400, "codex_promax_50x", &nineteenRemaining, 84)
	alpha := 1.0 - math.Pow(2, -3600/halfLifeFor(quota.Window5Hour))
	want := alpha*(1.0/3600.0) + (1-alpha)*scaled
	if got := after[key5h].RatePctPerS; math.Abs(got-want) > 1e-12 {
		t.Fatalf("first post-change 5h sample = %.12g, want %.12g from new baseline", got, want)
	}
}

func TestStoreColdStartsChangedAllowanceWindowAfterLongAbsence(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	now := int64(1_000_000)
	reset5h := now + int64((5 * time.Hour).Seconds())
	reset7d := now + int64((7 * 24 * time.Hour).Seconds())
	observe := func(at int64, tier string, remaining5h *int) RateEstimates {
		t.Helper()
		windows := map[quota.WindowName]quota.Window{
			quota.Window7Day: {RemainingPct: 90, ResetAtUnix: reset7d},
		}
		if remaining5h != nil {
			windows[quota.Window5Hour] = quota.Window{RemainingPct: *remaining5h, ResetAtUnix: reset5h}
		}
		_, estimates, err := s.UpdateAndGetEstimates(ctx, map[string][]quota.Result{"codex": {{
			AccountID: "acct1", RateLimitTier: tier, Status: quota.StatusOK, Windows: windows,
		}}}, at)
		if err != nil {
			t.Fatal(err)
		}
		return estimates
	}

	full := 100
	ninety := 90
	observe(now, "codex_pro_20x", &full)
	observe(now+3600, "codex_pro_20x", &ninety)
	observe(now+7200, "codex_promax_50x", nil)
	eighty := 80
	estimates := observe(now+8*3600, "codex_promax_50x", &eighty)
	key := BurnRateKey{ProviderID: "codex", AccountKey: "acct1", Window: "5h"}
	if _, ok := estimates[key]; ok {
		t.Fatal("5h rate survived an observation gap longer than its window")
	}
}

func TestStoreColdStartsLegacyRateWithoutAllowance(t *testing.T) {
	s, _ := newTestStore(t)
	now := int64(1_000_000)
	reset := now + int64((7 * 24 * time.Hour).Seconds())
	key := BurnRateKey{ProviderID: "codex", AccountKey: "acct1", Window: "7d"}
	state := emptyState()
	state.Accounts["codex\x00acct1"] = &AccountState{
		ProviderID: "codex", AccountKey: "acct1",
		Windows: map[string]*WindowState{"7d": {
			EWMARatePctPerS: 0.01, LastSeenUnix: now - 60, LastRemainingPct: 50,
			LastResetAtUnix: reset, Samples: 3,
		}},
	}
	if err := s.save(state); err != nil {
		t.Fatal(err)
	}

	_, estimates, err := s.UpdateAndGetEstimates(context.Background(), map[string][]quota.Result{"codex": {{
		AccountID: "acct1", Plan: "promax", RateLimitTier: "codex_promax_50x", Status: quota.StatusOK,
		Windows: map[quota.WindowName]quota.Window{
			quota.Window7Day: {RemainingPct: 50, ResetAtUnix: reset},
		},
	}}}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := estimates[key]; ok {
		t.Fatal("legacy rate with unknown allowance remained eligible for planning")
	}
	persisted, err := s.load()
	if err != nil {
		t.Fatal(err)
	}
	account := persisted.Accounts["codex\x00acct1"]
	window := account.Windows["7d"]
	if account.AllowanceMultiplier != 50 || window.Samples != 1 || window.EWMARatePctPerS != 0 {
		t.Fatalf("legacy history was not cold-started on 50x: account=%+v window=%+v", account, window)
	}
}

func TestStoreReseedsAfterObservationGapExceedsWindowPeriod(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	now := int64(1_000_000)
	period := int64(quota.PeriodFor(quota.Window5Hour).Seconds())
	reset := now + 9_000

	_, err := updateTestBurnRates(s, ctx, []quota.Result{
		makeResult("acct1", map[quota.WindowName]quota.Window{
			quota.Window5Hour: {RemainingPct: 80, ResetAtUnix: reset},
		}),
	}, now)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}

	rates, err := updateTestBurnRates(s, ctx, []quota.Result{
		makeResult("acct1", map[quota.WindowName]quota.Window{
			quota.Window5Hour: {RemainingPct: 70, ResetAtUnix: reset + period},
		}),
	}, now+period+60)
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if _, ok := rates.Get(BurnRateKey{ProviderID: "test", AccountKey: "acct1", Window: "5h"}); ok {
		t.Fatal("stale observation produced burn rate after period-sized gap")
	}

	state, err := s.load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	w := state.Accounts["test\x00acct1"].Windows["5h"]
	if w.Samples != 1 || w.EWMARatePctPerS != 0 || w.LastRemainingPct != 70 {
		t.Fatalf("reseeded state = %#v, want fresh sample at 70%%", w)
	}
}

func TestRefillWithUnusedQuotaDoesNotInventBurn(t *testing.T) {
	s, _ := newTestStore(t)
	now := int64(1_000_000)
	period := int64(quota.PeriodFor(quota.Window7Day).Seconds())
	reset := now + 120
	key := BurnRateKey{ProviderID: "test", AccountKey: "acct1", Window: "7d"}
	observe := func(at, epoch int64, remaining int) float64 {
		t.Helper()
		rates, err := updateTestBurnRates(s, context.Background(), []quota.Result{
			makeResult("acct1", map[quota.WindowName]quota.Window{
				quota.Window7Day: {RemainingPct: remaining, ResetAtUnix: epoch},
			}),
		}, at)
		if err != nil {
			t.Fatal(err)
		}
		rate, _ := rates.Get(key)
		return rate
	}
	observe(now, reset, 90)
	before := observe(now+60, reset, 80)
	if before <= 0 {
		t.Fatalf("expected measured consumption before refill, got %g", before)
	}
	if after := observe(reset+1, reset+period, 100); after != before {
		t.Fatalf("80%% to 100%% at refill changed historical burn from %g to %g", before, after)
	}
	if after := observe(reset+61, reset+period, 95); after <= before {
		t.Fatalf("first comparable post-refill sample did not increase historical burn: %g", after)
	}
}

func TestStoreResetAmbiguousReseed(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	now := int64(1_000_000)
	reset := now + 3_600

	_, _ = updateTestBurnRates(s, ctx, []quota.Result{
		makeResult("acct1", map[quota.WindowName]quota.Window{
			quota.Window5Hour: {RemainingPct: 80, ResetAtUnix: reset},
		}),
	}, now)

	// Reset moved by a non-clean multiple (1 hour ≠ period).
	_, _ = updateTestBurnRates(s, ctx, []quota.Result{
		makeResult("acct1", map[quota.WindowName]quota.Window{
			quota.Window5Hour: {RemainingPct: 60, ResetAtUnix: reset + 3_600},
		}),
	}, now+60)

	state, _ := s.load()
	w := state.Accounts["test\x00acct1"].Windows["5h"]
	if w.EWMARatePctPerS != 0 {
		t.Errorf("ambiguous reset produced EWMA = %v, want 0 (reseed)", w.EWMARatePctPerS)
	}
	if w.Samples != 1 {
		t.Errorf("Samples = %d, want 1 (reseed resets sample count)", w.Samples)
	}
}

func TestStoreExhaustionCensoring(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	now := int64(1_000_000)
	reset := now + 9_000

	// Seed at 10%, then burn down to 0, then stay at 0.
	_, _ = updateTestBurnRates(s, ctx, []quota.Result{
		makeResult("acct1", map[quota.WindowName]quota.Window{
			quota.Window5Hour: {RemainingPct: 10, ResetAtUnix: reset},
		}),
	}, now)
	_, _ = updateTestBurnRates(s, ctx, []quota.Result{
		makeResult("acct1", map[quota.WindowName]quota.Window{
			quota.Window5Hour: {RemainingPct: 0, ResetAtUnix: reset},
		}),
	}, now+60)

	// Capture EWMA after the 10→0 delta.
	state, _ := s.load()
	ewmaBefore := state.Accounts["test\x00acct1"].Windows["5h"].EWMARatePctPerS
	if ewmaBefore <= 0 {
		t.Fatalf("expected positive EWMA before censoring, got %v", ewmaBefore)
	}

	// Now sit at 0 for another observation — should freeze EWMA.
	_, _ = updateTestBurnRates(s, ctx, []quota.Result{
		makeResult("acct1", map[quota.WindowName]quota.Window{
			quota.Window5Hour: {RemainingPct: 0, ResetAtUnix: reset},
		}),
	}, now+120)

	state, _ = s.load()
	ewmaAfter := state.Accounts["test\x00acct1"].Windows["5h"].EWMARatePctPerS
	if ewmaAfter != ewmaBefore {
		t.Errorf("EWMA changed during exhaustion censoring: before=%v after=%v", ewmaBefore, ewmaAfter)
	}
}

func TestStoreSkipsBackfilledResults(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	now := int64(1_000_000)

	// CacheAge > 0 signals backfill from stale cache — should be skipped.
	results := []quota.Result{
		{
			AccountID: "acct1",
			Status:    quota.StatusOK,
			CacheAge:  3600,
			Windows: map[quota.WindowName]quota.Window{
				quota.Window5Hour: {RemainingPct: 50, ResetAtUnix: now + 9_000},
			},
		},
	}
	_, err := updateTestBurnRates(s, ctx, results, now)
	if err != nil {
		t.Fatalf("UpdateAndGetBurnRates: %v", err)
	}

	state, _ := s.load()
	if _, ok := state.Accounts["test\x00acct1"]; ok {
		t.Error("backfilled result should not create state entry")
	}
}

func TestStoreAnonymousSkipped(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	now := int64(1_000_000)

	results := []quota.Result{
		{
			Status: quota.StatusOK,
			Windows: map[quota.WindowName]quota.Window{
				quota.Window5Hour: {RemainingPct: 50, ResetAtUnix: now + 9_000},
			},
		},
	}
	_, err := updateTestBurnRates(s, ctx, results, now)
	if err != nil {
		t.Fatalf("UpdateAndGetBurnRates: %v", err)
	}
	state, _ := s.load()
	if len(state.Accounts) != 0 {
		t.Errorf("anonymous result produced %d accounts, want 0", len(state.Accounts))
	}
}

func TestStoreCorruptFileRecovery(t *testing.T) {
	fs := fsutil.NewMemFS()
	// Pre-populate the store path with garbage.
	_ = fs.WriteFile(filepath.Join(testDir, stateFileName), []byte("{not json"), 0o600)

	s, err := New(fs, testDir)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()
	now := int64(1_000_000)

	// Should not fail — corrupt load degrades to cold start.
	_, err = updateTestBurnRates(s, ctx, []quota.Result{
		makeResult("acct1", map[quota.WindowName]quota.Window{
			quota.Window5Hour: {RemainingPct: 80, ResetAtUnix: now + 9_000},
		}),
	}, now)
	if err != nil {
		t.Fatalf("expected success after corrupt load, got %v", err)
	}

	// Verify the file is now valid JSON.
	data, _ := fs.ReadFile(filepath.Join(testDir, stateFileName))
	var state BurnState
	if err := json.Unmarshal(data, &state); err != nil {
		t.Errorf("state file still corrupt after recovery: %v", err)
	}
	if state.Version != schemaVersion {
		t.Errorf("Version = %d, want %d", state.Version, schemaVersion)
	}
}

func TestStoreSchemaVersionMismatch(t *testing.T) {
	fs := fsutil.NewMemFS()
	bogus := BurnState{
		Version: 99,
		Accounts: map[string]*AccountState{
			"ghost": {Windows: map[string]*WindowState{
				"5h": {EWMARatePctPerS: 42, Samples: 5},
			}},
		},
	}
	data, _ := json.Marshal(bogus)
	_ = fs.WriteFile(filepath.Join(testDir, stateFileName), data, 0o600)

	s, err := New(fs, testDir)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	state, err := s.load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(state.Accounts) != 0 {
		t.Errorf("version mismatch should produce empty state, got %d accounts", len(state.Accounts))
	}
}

func TestStoreAtomicWrite(t *testing.T) {
	s, fs := newTestStore(t)
	ctx := context.Background()
	now := int64(1_000_000)

	_, err := updateTestBurnRates(s, ctx, []quota.Result{
		makeResult("acct1", map[quota.WindowName]quota.Window{
			quota.Window5Hour: {RemainingPct: 80, ResetAtUnix: now + 9_000},
		}),
	}, now)
	if err != nil {
		t.Fatalf("UpdateAndGetBurnRates: %v", err)
	}

	// Verify the final file exists and no .tmp leftover.
	if _, err := fs.Stat(filepath.Join(testDir, stateFileName)); err != nil {
		t.Errorf("expected state file: %v", err)
	}
	if _, err := fs.Stat(filepath.Join(testDir, stateFileName+".tmp")); err == nil {
		t.Error("leftover .tmp file after atomic write")
	}
}

func TestStoreHalfLifeTable(t *testing.T) {
	if halfLifeFor(quota.Window5Hour) != 1800 {
		t.Errorf("5h half-life = %v, want 1800", halfLifeFor(quota.Window5Hour))
	}
	if halfLifeFor(quota.Window7Day) != 21600 {
		t.Errorf("7d half-life = %v, want 21600", halfLifeFor(quota.Window7Day))
	}
	if halfLifeFor(quota.WindowName("5h:gpt-5.3-codex-spark")) != 1800 {
		t.Errorf("5h:gpt-5.3-codex-spark half-life = %v, want 1800", halfLifeFor(quota.WindowName("5h:gpt-5.3-codex-spark")))
	}
	if halfLifeFor(quota.WindowName("7d:sonnet")) != 21600 {
		t.Errorf("7d:sonnet half-life = %v, want 21600", halfLifeFor(quota.WindowName("7d:sonnet")))
	}
}

func TestStoreClockBackward(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	now := int64(1_000_000)
	reset := now + 9_000

	_, _ = updateTestBurnRates(s, ctx, []quota.Result{
		makeResult("acct1", map[quota.WindowName]quota.Window{
			quota.Window5Hour: {RemainingPct: 100, ResetAtUnix: reset},
		}),
	}, now)

	stateBefore, _ := s.load()
	samplesBefore := stateBefore.Accounts["test\x00acct1"].Windows["5h"].Samples

	// Call again with an earlier now — Δt ≤ 0.
	_, _ = updateTestBurnRates(s, ctx, []quota.Result{
		makeResult("acct1", map[quota.WindowName]quota.Window{
			quota.Window5Hour: {RemainingPct: 90, ResetAtUnix: reset},
		}),
	}, now-10)

	stateAfter, _ := s.load()
	samplesAfter := stateAfter.Accounts["test\x00acct1"].Windows["5h"].Samples
	if samplesAfter != samplesBefore {
		t.Errorf("Samples changed on clock-backward: before=%d after=%d", samplesBefore, samplesAfter)
	}
}

func TestStoreCoalescesMultipleWindows(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	now := int64(1_000_000)
	r5 := now + 9_000
	r7 := now + 302_400

	_, _ = updateTestBurnRates(s, ctx, []quota.Result{
		makeResult("acct1", map[quota.WindowName]quota.Window{
			quota.Window5Hour: {RemainingPct: 100, ResetAtUnix: r5},
			quota.Window7Day:  {RemainingPct: 100, ResetAtUnix: r7},
		}),
	}, now)

	dt := int64(60)
	rates, _ := updateTestBurnRates(s, ctx, []quota.Result{
		makeResult("acct1", map[quota.WindowName]quota.Window{
			quota.Window5Hour: {RemainingPct: 95, ResetAtUnix: r5},
			quota.Window7Day:  {RemainingPct: 99, ResetAtUnix: r7},
		}),
	}, now+dt)

	r5Key := BurnRateKey{ProviderID: "test", AccountKey: "acct1", Window: "5h"}
	r7Key := BurnRateKey{ProviderID: "test", AccountKey: "acct1", Window: "7d"}
	if _, ok := rates.Get(r5Key); !ok {
		t.Error("missing 5h rate")
	}
	if _, ok := rates.Get(r7Key); !ok {
		t.Error("missing 7d rate")
	}

	// Rates should differ because half-lives differ.
	alpha5 := 1.0 - math.Pow(2, -float64(dt)/halfLifeFor(quota.Window5Hour))
	alpha7 := 1.0 - math.Pow(2, -float64(dt)/halfLifeFor(quota.Window7Day))
	if alpha5 == alpha7 {
		t.Fatal("expected different α for the two windows")
	}
}

func TestStoreUnknownAccountAbsentFromRates(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	now := int64(1_000_000)

	rates, _ := updateTestBurnRates(s, ctx, nil, now)
	if len(rates) != 0 {
		t.Errorf("empty results produced rates = %v, want empty", rates)
	}
}

func TestBurnRatesNilSafe(t *testing.T) {
	var rates BurnRates
	if _, ok := rates.Get(BurnRateKey{ProviderID: "test", AccountKey: "x", Window: "5h"}); ok {
		t.Error("nil BurnRates.Get should return ok=false")
	}
}

func TestStoreNewCreatesDir(t *testing.T) {
	fs := fsutil.NewMemFS()
	if _, err := New(fs, "/var/data/cq"); err != nil {
		t.Fatalf("New: %v", err)
	}
}

// Guard against a class of bug where schemaVersion drifts silently.
func TestStoreWrittenFileVersion(t *testing.T) {
	s, fs := newTestStore(t)
	ctx := context.Background()
	_, _ = updateTestBurnRates(s, ctx, []quota.Result{
		makeResult("acct1", map[quota.WindowName]quota.Window{
			quota.Window5Hour: {RemainingPct: 80, ResetAtUnix: 2_000_000},
		}),
	}, 1_000_000)

	data, err := fs.ReadFile(filepath.Join(testDir, stateFileName))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	want := `"version":` + strconv.Itoa(schemaVersion)
	if !strings.Contains(string(data), want) {
		t.Errorf("written file missing %s — got %s", want, string(data))
	}
}

func TestStoreBankedResetPreservesRateAndSamples(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	now := int64(1_000_000)
	reset := now + 9_000

	_, _ = updateTestBurnRates(s, ctx, []quota.Result{makeResult("acct1", map[quota.WindowName]quota.Window{
		quota.Window5Hour: {RemainingPct: 80, ResetAtUnix: reset},
	})}, now)
	_, _ = updateTestBurnRates(s, ctx, []quota.Result{makeResult("acct1", map[quota.WindowName]quota.Window{
		quota.Window5Hour: {RemainingPct: 70, ResetAtUnix: reset},
	})}, now+60)

	before, _ := s.load()
	beforeWindow := *before.Accounts["test\x00acct1"].Windows["5h"]
	_, estimates, err := s.UpdateAndGetEstimates(ctx, map[string][]quota.Result{"test": {makeResult("acct1", map[quota.WindowName]quota.Window{
		quota.Window5Hour: {RemainingPct: 95, ResetAtUnix: reset},
	})}}, now+120)
	if err != nil {
		t.Fatal(err)
	}
	after, _ := s.load()
	afterWindow := after.Accounts["test\x00acct1"].Windows["5h"]
	if afterWindow.EWMARatePctPerS != beforeWindow.EWMARatePctPerS || afterWindow.Samples != beforeWindow.Samples {
		t.Fatalf("rate/sample changed across banked reset: before=%#v after=%#v", beforeWindow, afterWindow)
	}
	if afterWindow.LastSeenUnix != now+120 || afterWindow.LastRemainingPct != 95 || afterWindow.LastResetAtUnix != reset {
		t.Fatalf("snapshot not advanced after banked reset: %#v", afterWindow)
	}
	estimate, ok := estimates.Get(BurnRateKey{ProviderID: "test", AccountKey: "acct1", Window: "5h"})
	if !ok || estimate.RatePctPerS != beforeWindow.EWMARatePctPerS || estimate.Samples != beforeWindow.Samples || estimate.LastSeenUnix != now+120 {
		t.Fatalf("estimate = %#v, %v", estimate, ok)
	}
}

func TestStoreUpwardCorrectionUsesExactPercentage(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	now := int64(1_000_000)
	reset := now + 9_000
	exact90 := 90.0
	exact898 := 89.8
	exact899 := 89.9

	_, _ = updateTestBurnRates(s, ctx, []quota.Result{makeResult("acct1", map[quota.WindowName]quota.Window{
		quota.Window5Hour: {RemainingPct: 90, RemainingPctExact: &exact90, ResetAtUnix: reset},
	})}, now)
	_, _ = updateTestBurnRates(s, ctx, []quota.Result{makeResult("acct1", map[quota.WindowName]quota.Window{
		quota.Window5Hour: {RemainingPct: 89, RemainingPctExact: &exact898, ResetAtUnix: reset},
	})}, now+60)
	before, _ := s.load()
	beforeWindow := *before.Accounts["test\x00acct1"].Windows["5h"]

	_, _, err := s.UpdateAndGetEstimates(ctx, map[string][]quota.Result{"test": {makeResult("acct1", map[quota.WindowName]quota.Window{
		quota.Window5Hour: {RemainingPct: 89, RemainingPctExact: &exact899, ResetAtUnix: reset},
	})}}, now+120)
	if err != nil {
		t.Fatal(err)
	}
	after, _ := s.load()
	afterWindow := after.Accounts["test\x00acct1"].Windows["5h"]
	if afterWindow.Samples != beforeWindow.Samples || afterWindow.EWMARatePctPerS != beforeWindow.EWMARatePctPerS {
		t.Fatalf("exact upward correction changed estimate: before=%#v after=%#v", beforeWindow, afterWindow)
	}
	if afterWindow.LastRemainingPctExact == nil || *afterWindow.LastRemainingPctExact != exact899 {
		t.Fatalf("last exact remaining = %v, want %v", afterWindow.LastRemainingPctExact, exact899)
	}
}

func TestRateEstimatesNilSafe(t *testing.T) {
	var estimates RateEstimates
	if _, ok := estimates.Get(BurnRateKey{ProviderID: "test", AccountKey: "x", Window: "5h"}); ok {
		t.Error("nil RateEstimates.Get should return ok=false")
	}
}
