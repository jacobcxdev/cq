package main

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/app"
	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/history"
	"github.com/jacobcxdev/cq/internal/output"
	"github.com/jacobcxdev/cq/internal/provider"
	codex "github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/proxy"
	"github.com/jacobcxdev/cq/internal/quota"
)

// Each consumer opens the persisted decision against the same provider readings.
// Inputs are quota snapshots, grant inventory and sampled rates; no advice,
// account priority or redemption time is supplied by the fixture.
type agreementPortfolio struct {
	codexResetCLIFixture
	estimates   history.RateEstimates
	reservePath string
}

func newAgreementPortfolio(t *testing.T, balances, dailyRates []int, untilFree, untilExpiry time.Duration) *agreementPortfolio {
	t.Helper()
	f := &agreementPortfolio{codexResetCLIFixture: newCodexResetCLIFixture(nil), estimates: make(history.RateEstimates)}
	if len(balances) == 2 {
		configureTwoAccountCodexResetFixture(&f.codexResetCLIFixture)
	}
	now := f.deps.App.Clock.Now()
	expiry := now.Add(untilExpiry)
	for i, account := range f.backend.snapshot.Accounts {
		// Reverse lexical order to expose accidental account-key tie breaks.
		oldKey := account.AccountKey
		account.AccountKey = []codex.AccountKey{"z-smaller", "a-larger"}[i]
		account.Active = false
		f.backend.snapshot.Accounts[i] = account
		f.backend.credits[account.AccountKey] = f.backend.credits[oldKey]
		delete(f.backend.credits, oldKey)
		logical := &f.backend.snapshot.Inventory.Accounts[i]
		logical.Key, logical.Routable = account.AccountKey, true
		logical.Identity.UserID, logical.Identity.PlanType = "user-"+account.AccountID, "pro"
		logical.Candidates = []codex.CredentialCandidate{{
			Ref:      codex.CandidateRef{AccountKey: account.AccountKey, CandidateID: "managed"},
			Revision: "v1", Source: codex.SourceManaged, Routable: true,
		}}
		f.usage.results[i] = codexResetCLIUsageResult(account.AccountID, account.Email, 100, balances[i], now)
		usage := &f.usage.results[i]
		usage.AccountKey = string(account.AccountKey)
		delete(usage.Windows, quota.Window5Hour)
		usage.Windows[quota.Window7Day] = quota.Window{RemainingPct: balances[i], ResetAtUnix: now.Add(untilFree).Unix()}
		inventory := f.backend.credits[account.AccountKey]
		inventory.Credits[0].ExpiresAt = &expiry
		f.backend.credits[account.AccountKey] = inventory
		rate := float64(dailyRates[i]) / (24 * time.Hour).Seconds()
		f.estimates[history.BurnRateKey{ProviderID: string(provider.Codex), AccountKey: account.AccountID, Window: string(quota.Window7Day)}] = history.RateEstimate{
			RatePctPerS: rate, RecentRatePctPerS: &rate, Samples: 6, LastSeenUnix: now.Unix(),
		}
	}
	f.deps.App.History = staticCodexResetCLIHistory{estimates: f.estimates}
	f.deps.App.Schedule = newResetTestSchedule(t, "schedule.json")
	return f
}

func (f *agreementPortfolio) accept(t *testing.T) codex.ResetAutomationState {
	t.Helper()
	plan, err := f.deps.App.PrepareSchedule(t.Context(), app.CodexResetScheduleChange{Action: "accept", Mode: codex.ResetAutomationAdaptive})
	if err != nil {
		t.Fatal(err)
	}
	state, err := f.deps.App.ApplySchedule(t.Context(), plan)
	if err != nil {
		t.Fatal(err)
	}
	if !state.PlanValid || !state.Enabled {
		t.Fatalf("adaptive schedule unavailable: %+v", state)
	}
	return state
}

// A signal after StepSchedule plus the real admission barrier lets the test
// read the published worker snapshot without sleeping or polling.
func (f *agreementPortfolio) withWorker(t *testing.T, check func(*proxy.CodexResetScheduler)) {
	t.Helper()
	now := f.deps.App.Clock.Now()
	completed := make(chan error, 1)
	scheduler := proxy.NewCodexResetScheduler(func(ctx context.Context) error {
		err := f.deps.App.StepSchedule(ctx)
		select {
		case completed <- err:
		default:
		}
		return err
	}, func() time.Time { return now })
	scheduler.LoadSchedule = codex.NewResetAutomationStore(f.deps.App.Schedule.FS, f.deps.App.Schedule.Path).Load
	gate := proxy.NewRuntimeUpgradeAdmission()
	if err := scheduler.Activate(t.Context(), gate); err != nil {
		t.Fatal(err)
	}
	defer scheduler.Stop()
	select {
	case err := <-completed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reset scheduler heartbeat missing")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := gate.AwaitQuiescence(ctx); err != nil {
		t.Fatal(err)
	}
	check(scheduler)
}

func (f *agreementPortfolio) routeLedger(t *testing.T, inventory codex.Inventory) *proxy.CodexCapacityLedger {
	t.Helper()
	now := f.deps.App.Clock.Now
	ledger := proxy.NewCodexCapacityLedger(now, time.Hour)
	for _, usage := range f.usage.results {
		ledger.ObserveQuotaSnapshot(codex.AccountKey(usage.AccountKey), proxy.QuotaSnapshot{FetchedAt: now(), Result: usage})
	}
	if f.reservePath != "" {
		reserve, err := proxy.OpenCodexReserve(f.deps.App.Schedule.FS, f.reservePath, ledger, &staticProxyCodexStartupInventory{inventory: inventory}, now)
		if err != nil {
			t.Fatal(err)
		}
		reserve.Schedule = f.deps.App.Schedule.Load
		ledger.Reserve = reserve
	}
	return ledger
}

func (f *agreementPortfolio) choose(t *testing.T, worker *proxy.CodexResetScheduler, inventory codex.Inventory, bound codex.AccountKey) codex.AccountKey {
	t.Helper()
	now := f.deps.App.Clock.Now()
	ledger := f.routeLedger(t, inventory)
	ledger.ResetCreditExpiry = worker.CreditExpiry
	ledger.WeeklyRoutePriority = worker.WeeklyRoutePriority
	candidates, err := proxy.ProjectCodexRoutePolicyCandidates(inventory, ledger, proxy.CodexRouteRequirements{RequestedModel: "gpt-5.3-codex"}, nil, now)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := proxy.BuildCodexRoutePlan(t.Context(), candidates, proxy.CodexRoutePolicyHints{DefaultAccountKey: inventory.Accounts[len(inventory.Accounts)-1].Key, BoundAccountKey: bound})
	if err != nil {
		t.Fatal(err)
	}
	if choices := plan.Choices(); len(choices) > 0 {
		return choices[0].AccountKey
	}
	t.Fatalf("no account eligible: %s", plan.Status())
	return ""
}

func (f *agreementPortfolio) report(t *testing.T, worker *proxy.CodexResetScheduler, eligible func(quota.Result) bool) (app.Report, string) {
	t.Helper()
	// Reopen through the same adapter runCheck uses. The executor status is
	// obtained from the active scheduler at its control-socket boundary.
	store := codex.NewResetAutomationStore(f.deps.App.Schedule.FS, f.deps.App.Schedule.Path)
	runner := app.Runner{
		Clock: f.deps.App.Clock, History: f.deps.App.History,
		CodexAnnouncedReset: f.deps.App.AnnouncedReset,
		Services:            map[provider.ID]provider.Services{provider.Codex: {Usage: f.usage}},
		CodexResetForecast: func(ctx context.Context, now, announced time.Time) map[string]quota.BankedResetForecast {
			return codexResetForecastFrom(ctx, now, announced, store, func(context.Context) proxy.CodexResetSchedulerStatus {
				return worker.Status()
			})
		},
	}
	report, err := runner.BuildReport(t.Context(), app.RunRequest{Providers: []provider.ID{provider.Codex}, Refresh: true})
	if err != nil {
		t.Fatal(err)
	}
	if eligible != nil {
		app.AddProxyPool(&report, provider.Codex, "Cyber", eligible)
	}
	var tty, wire bytes.Buffer
	if err := (&output.TTYRenderer{W: &tty, Now: runner.Clock.Now()}).Render(t.Context(), report); err != nil {
		t.Fatal(err)
	}
	if err := (&output.JSONRenderer{W: &wire}).Render(t.Context(), report); err != nil {
		t.Fatal(err)
	}
	var decoded app.Report
	if err := json.Unmarshal(wire.Bytes(), &decoded); err != nil {
		t.Fatal(err)
	}
	return decoded, tty.String()
}

type agreementHistory struct {
	staticCodexResetCLIHistory
	ordinary  float64
	workloads *history.Store
}

func (h agreementHistory) ReadWorkloadSummary(now time.Time) (*history.WorkloadSummary, error) {
	return h.workloads.ReadWorkloadSummary(now)
}

func (h agreementHistory) ReadUsageEstimates(map[string][]quota.Result, int64) (history.RateEstimates, error) {
	return h.estimates, nil
}

func (h agreementHistory) OrdinaryWorkloadRate(history.BurnRateKey, time.Time) (float64, bool) {
	return h.ordinary, true
}

func TestQuotaPlanningAgreement(t *testing.T) {
	t.Run("system reserve with no eligible credit", testAgreementProtectedReserve)
	t.Run("unchanged burn redeems once and replaces weekly epoch", testAgreementUnchangedBurn)
	t.Run("refilled account yields to other expiring credit", testAgreementAfterRedemption)
	t.Run("global reset holds surviving credit", testAgreementAnnounced)
	t.Run("time limited batch with automation off", testAgreementBatch)
	t.Run("free weekly refill or conditional credit", func(t *testing.T) {
		f := newAgreementPortfolio(t, []int{30}, []int{20}, 48*time.Hour, 21*24*time.Hour)
		now := f.deps.App.Clock.Now()
		state := f.accept(t)
		if len(state.Entries) != 1 {
			t.Fatalf("expected one authorised credit, got %+v", state.Entries)
		}
		f.withWorker(t, func(worker *proxy.CodexResetScheduler) {
			r, tty := f.report(t, worker, nil)
			if r.Providers[0].Aggregate == nil {
				t.Fatalf("single-account weekly advice missing from report: %s", tty)
			}
			w := r.Providers[0].Aggregate.Windows[quota.Window7Day]
			p := w.WeeklyPlan
			if w.RemainingPct != 30 || w.NextScheduledResetAtUnix != now.Add(36*time.Hour).Unix() || p == nil || p.TargetPct == nil || *p.TargetPct != 75 || p.Advice != quota.PaceSlowDown ||
				!p.Until.Equal(now.Add(48*time.Hour)) || !p.CreditAt.Equal(now.Add(36*time.Hour)) || p.FreeGapDuration != 12*time.Hour ||
				!strings.Contains(tty, "75%") || !strings.Contains(tty, "1d 12h") {
				t.Fatalf("want 75%% to free refill, 12h gap or credit at +36h; JSON %+v, TTY %s", p, tty)
			}
			if p.Revision != state.Revision {
				t.Fatalf("reported revision %d, accepted %d", p.Revision, state.Revision)
			}
			if target := f.choose(t, worker, f.backend.snapshot.Inventory, ""); target != "z-smaller" {
				t.Fatalf("route=%s", target)
			}
		})
		// At the predicted redemption instant, live weekly balance under
		// the advised pace is still positive. The flexible date must move.
		f.deps.App.Clock = codexResetCLIClock{now.Add(36 * time.Hour)}
		w := f.usage.results[0].Windows[quota.Window7Day]
		exact := 7.5
		w.RemainingPct, w.RemainingPctExact = 8, &exact
		f.usage.results[0].Windows[quota.Window7Day] = w
		if err := f.deps.App.StepSchedule(t.Context()); err != nil {
			t.Fatal(err)
		}
		if f.backend.consumeCalls != 0 {
			t.Fatalf("spent credit with 7.5 points left: %d consumes", f.backend.consumeCalls)
		}
		// This branch receives the original free refill.
		refill := now.Add(48 * time.Hour)
		f.deps.App.Clock = codexResetCLIClock{refill}
		f.usage.results[0].Windows[quota.Window7Day] = quota.Window{RemainingPct: 100, ResetAtUnix: refill.Add(7 * 24 * time.Hour).Unix()}
		f.withWorker(t, func(worker *proxy.CodexResetScheduler) {
			r, _ := f.report(t, worker, nil)
			result := r.Providers[0].Aggregate.Windows[quota.Window7Day]
			if p := result.WeeklyPlan; p == nil || !p.Until.Equal(refill.Add(7*24*time.Hour)) || result.RemainingPct != 100 || f.backend.consumeCalls != 0 {
				t.Fatalf("preserved branch missed free refill: %+v, consumes=%d", result, f.backend.consumeCalls)
			}
		})
	})
	t.Run("competing deadlines and eligible routes", func(t *testing.T) {
		f := newAgreementPortfolio(t, []int{20, 70}, []int{24, 24}, 5*24*time.Hour, 48*time.Hour)
		f.accept(t)
		f.withWorker(t, func(worker *proxy.CodexResetScheduler) {
			r, tty := f.report(t, worker, func(r quota.Result) bool { return r.AccountKey == "a-larger" })
			w := r.Providers[0].Aggregate.Windows[quota.Window7Day]
			if p := w.WeeklyPlan; p == nil || p.PriorityAccount != "z-smaller" || p.Advice != quota.PaceKeep ||
				p.Event != "credit_expiry" || !p.Until.Equal(f.deps.App.Clock.Now().Add(48*time.Hour)) || p.Shortfall != 0 ||
				p.ObservedRate*(24*time.Hour).Seconds() != 48 || !strings.Contains(tty, "󰾅       —") || !strings.Contains(tty, "󰻢      2d") {
				t.Fatalf("want smaller drain first: plan=%+v, TTY %s", p, tty)
			}
			if got := f.choose(t, worker, f.backend.snapshot.Inventory, ""); got != "z-smaller" {
				t.Fatalf("portable route %s", got)
			}
			if got := f.choose(t, worker, f.backend.snapshot.Inventory, "a-larger"); got != "a-larger" {
				t.Fatalf("bound route %s", got)
			}
			// Only the large account belongs to this eligible subset.
			restricted := f.backend.snapshot.Inventory
			restricted.Accounts = restricted.Accounts[1:]
			if got := f.choose(t, worker, restricted, ""); got != "a-larger" {
				t.Fatalf("restricted route %s", got)
			}
			if pools := r.Providers[0].ProxyPools; len(pools) != 1 || pools[0].Aggregate == nil || pools[0].Aggregate.Windows[quota.Window7Day].RemainingPct != 70 {
				t.Fatalf("restricted pool counted ineligible balance: %+v", pools)
			}
		})
	})
	t.Run("another account refills before a binding credit deadline", func(t *testing.T) {
		f := newAgreementPortfolio(t, []int{0, 100}, []int{20, 20}, 5*24*time.Hour, 48*time.Hour)
		now := f.deps.App.Clock.Now()
		delete(f.backend.credits, f.backend.snapshot.Accounts[0].AccountKey)
		f.usage.results[0].Windows[quota.Window7Day] = quota.Window{RemainingPct: 0, ResetAtUnix: now.Add(25 * time.Hour).Unix()}
		// No grant can be used at the current rate. Enabling adaptive
		// enrolment must still expose the work its deadline will require.
		for _, change := range []app.CodexResetScheduleChange{{Action: "mode", Mode: codex.ResetAutomationAdaptive}, {Action: "enable"}} {
			next, err := f.deps.App.PrepareSchedule(t.Context(), change)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.deps.App.ApplySchedule(t.Context(), next); err != nil {
				t.Fatal(err)
			}
		}
		f.withWorker(t, func(worker *proxy.CodexResetScheduler) {
			r, tty := f.report(t, worker, nil)
			p := r.Providers[0].Aggregate.Windows[quota.Window7Day].WeeklyPlan
			if p == nil || p.PriorityAccount != "a-larger" || p.Advice != quota.PaceBurnHarder || p.TargetPct == nil || *p.TargetPct != 126 ||
				math.Abs(p.Shortfall-20) > 1e-9 || !p.Until.Equal(now.Add(48*time.Hour)) || !strings.Contains(tty, "126%") {
				t.Fatalf("unrelated free refill hid B's credit deadline: %+v, %s", p, tty)
			}
			if got := f.choose(t, worker, f.backend.snapshot.Inventory, ""); got != "a-larger" {
				t.Fatalf("work routed to %q before B's binding expiry", got)
			}
		})
	})
	t.Run("two day credit shortfall", func(t *testing.T) {
		f := newAgreementPortfolio(t, []int{20, 70}, []int{20, 20}, 5*24*time.Hour, 48*time.Hour)
		f.accept(t)
		f.withWorker(t, func(worker *proxy.CodexResetScheduler) {
			r, tty := f.report(t, worker, nil)
			p := r.Providers[0].Aggregate.Windows[quota.Window7Day].WeeklyPlan
			if p == nil || math.Abs(p.Shortfall-10) > 1e-9 || p.TargetPct == nil || *p.TargetPct != 113 || p.Advice != quota.PaceBurnHarder ||
				p.Event != "credit_expiry" || !strings.Contains(tty, "113%") || !strings.Contains(tty, "󰻢      2d") {
				t.Fatalf("want 10-unit shortfall, 113%%, got %+v, TTY %s", p, tty)
			}
		})
	})
}

// The fake provider moves the weekly clock only when it receives the exact
// idempotency key for the exhausted account's available grant.
func (f *agreementPortfolio) expectRedemption(t *testing.T, usage *quota.Result) string {
	t.Helper()
	key := codex.AccountKey(usage.AccountKey)
	id := f.backend.credits[key].Credits[0].ID
	f.backend.consumeFunc = func(requestID string) (codex.ConsumeResetResult, error) {
		if requestID != codex.ResetIdempotencyKey(key, id) {
			t.Errorf("unexpected provider receipt %q for %s", requestID, key)
		}
		usage.Windows[quota.Window7Day] = quota.Window{
			RemainingPct: 100, ResetAtUnix: f.deps.App.Clock.Now().Add(7 * 24 * time.Hour).Unix(),
		}
		delete(f.backend.credits, key)
		return codex.ConsumeResetResult{Outcome: codex.ConsumeReset, WindowsReset: 1}, nil
	}
	return id
}

func testAgreementUnchangedBurn(t *testing.T) {
	f := newAgreementPortfolio(t, []int{30}, []int{20}, 48*time.Hour, 21*24*time.Hour)
	f.accept(t)
	start := f.deps.App.Clock.Now()
	depletes := start.Add(36 * time.Hour)
	before := depletes.Add(-time.Minute)
	usage := &f.usage.results[0]
	w := usage.Windows[quota.Window7Day]
	lastMinute := 20.0 / (24 * 60)
	w.RemainingPct, w.RemainingPctExact = 0, &lastMinute
	usage.Windows[quota.Window7Day] = w
	f.deps.App.Clock = codexResetCLIClock{before}
	if err := f.deps.App.StepSchedule(t.Context()); err != nil || f.backend.consumeCalls != 0 {
		t.Fatalf("last minute of weekly quota: err=%v, consumes=%d", err, f.backend.consumeCalls)
	}
	f.deps.App.Clock = codexResetCLIClock{depletes}
	w.RemainingPctExact = nil
	usage.Windows[quota.Window7Day] = w
	f.expectRedemption(t, usage)
	key := codex.AccountKey(usage.AccountKey)
	got, err := f.deps.App.RedeemScheduledReset(t.Context(), []codex.AccountKey{key})
	if err != nil || got != key || f.backend.consumeCalls != 1 {
		t.Fatalf("request recovery at exhaustion: got=%q, err=%v, consumes=%d", got, err, f.backend.consumeCalls)
	}
	// At the former natural refill, twelve hours of continued burn have
	// used ten points from the new allowance. No second refill is due.
	f.deps.App.Clock = codexResetCLIClock{start.Add(48 * time.Hour)}
	w = usage.Windows[quota.Window7Day]
	w.RemainingPct = 90
	usage.Windows[quota.Window7Day] = w
	f.withWorker(t, func(worker *proxy.CodexResetScheduler) {
		r, tty := f.report(t, worker, nil)
		result := r.Providers[0].Aggregate.Windows[quota.Window7Day]
		if p := result.WeeklyPlan; p == nil || result.RemainingPct != 90 || !p.Until.Equal(depletes.Add(7*24*time.Hour)) || !p.CreditAt.IsZero() {
			t.Fatalf("displaced natural refill or phantom credit: %+v, %s", result, tty)
		}
	})
}

func testAgreementAfterRedemption(t *testing.T) {
	f := newAgreementPortfolio(t, []int{20, 70}, []int{24, 24}, 5*24*time.Hour, 48*time.Hour)
	f.accept(t)
	// Confirm the provider effect through an explicit redemption here. A
	// compatible fallback on the other account would otherwise preserve A's
	// credit. Automatic HTTP/WS recovery is exercised at the proxy boundary.
	now := f.deps.App.Clock.Now().Add(10 * time.Hour)
	f.deps.App.Clock = codexResetCLIClock{now}
	usage := &f.usage.results[0]
	w := usage.Windows[quota.Window7Day]
	w.RemainingPct = 0
	usage.Windows[quota.Window7Day] = w
	id := f.expectRedemption(t, usage)
	use, err := f.deps.App.PrepareUse(t.Context(), usage.Email, id)
	if err != nil {
		t.Fatal(err)
	}
	confirmed, err := f.deps.App.ExecuteUse(t.Context(), use)
	if err != nil || confirmed.Outcome != codex.ConsumeReset {
		t.Fatalf("redemption=%+v, err=%v", confirmed, err)
	}
	f.withWorker(t, func(worker *proxy.CodexResetScheduler) {
		if got := f.choose(t, worker, f.backend.snapshot.Inventory, ""); got != "a-larger" {
			t.Fatalf("restored account stole route: %s", got)
		}
		r, _ := f.report(t, worker, nil)
		p := r.Providers[0].Aggregate.Windows[quota.Window7Day].WeeklyPlan
		if p == nil || p.PriorityAccount != "a-larger" || !p.ResetAt["z-smaller"].Equal(now.Add(7*24*time.Hour)) {
			t.Fatalf("stale account priority or refill clock: %+v", p)
		}
	})
	if f.backend.consumeCalls != 1 {
		t.Fatalf("unexpected number of consumes after first refill: %d", f.backend.consumeCalls)
	}
	// The remaining 70 points take 35 h at 48 points/day. With three
	// hours left to expiry, the second account is now genuinely empty.
	second := &f.usage.results[1]
	depletes := now.Add(35 * time.Hour)
	expires := *f.backend.credits[codex.AccountKey(second.AccountKey)].Credits[0].ExpiresAt
	f.deps.App.Clock = codexResetCLIClock{depletes}
	w = second.Windows[quota.Window7Day]
	w.RemainingPct = 0
	second.Windows[quota.Window7Day] = w
	f.expectRedemption(t, second)
	if err := f.deps.App.StepSchedule(t.Context()); err != nil {
		t.Fatal(err)
	}
	// The restored account can serve portable traffic in the meantime.
	// If the worker defers this purchase, follow its actual scheduled
	// instant and prove the purchase is still made strictly before expiry.
	if f.backend.consumeCalls == 1 {
		state, err := f.deps.App.Schedule.Load()
		if err != nil {
			t.Fatal(err)
		}
		var due time.Time
		for _, entry := range state.Entries {
			if entry.AccountKey == codex.AccountKey(second.AccountKey) && entry.State == codex.ResetAutomationPending && entry.At != nil {
				due = *entry.At
			}
		}
		if !due.After(depletes) || !due.Before(expires) {
			t.Fatalf("drained second account never scheduled before %v: %+v", expires, state.Entries)
		}
		f.deps.App.Clock = codexResetCLIClock{due}
		if err := f.deps.App.StepSchedule(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if f.backend.consumeCalls != 2 || len(f.backend.consumeIDs) != 2 || f.backend.consumeIDs[0] == f.backend.consumeIDs[1] || !f.deps.App.Clock.Now().Before(expires) {
		state, err := f.deps.App.Schedule.Load()
		t.Fatalf("second expiring credit not redeemed at %v before %v: entries=%+v receipts=%v err=%v", f.deps.App.Clock.Now(), expires, state.Entries, f.backend.consumeIDs, err)
	}
}

func testAgreementProtectedReserve(t *testing.T) {
	f := newAgreementPortfolio(t, []int{5, 70}, []int{24, 24}, 5*24*time.Hour, 48*time.Hour)
	f.backend.snapshot.Accounts[0].Active = true
	f.backend.snapshot.Inventory.Accounts[0].Active = true
	delete(f.backend.credits, f.backend.snapshot.Accounts[0].AccountKey)
	f.reservePath = filepath.Join(filepath.Dir(f.deps.App.Schedule.Path), "reserve.json")
	if err := fsutil.EnsureSecureDirectory(f.deps.App.Schedule.FS, filepath.Dir(f.reservePath)); err != nil {
		t.Fatal(err)
	}
	ledger := f.routeLedger(t, f.backend.snapshot.Inventory)
	if _, err := ledger.Reserve.Control("set", quota.Window7Day, 5); err != nil {
		t.Fatal(err)
	}
	f.deps.App.Reserve = func(_ context.Context, snapshot codex.ResetAccountSnapshot, usage []quota.Result, now time.Time) (quota.ReservePolicy, error) {
		return readCodexResetReserve(f.deps.App.Schedule.FS, f.reservePath, snapshot, usage, now)
	}
	f.accept(t)
	f.withWorker(t, func(worker *proxy.CodexResetScheduler) {
		r, _ := f.report(t, worker, nil)
		p := r.Providers[0].Aggregate.Windows[quota.Window7Day].WeeklyPlan
		if p == nil || p.PriorityAccount != "a-larger" || f.choose(t, worker, f.backend.snapshot.Inventory, "") != "a-larger" {
			t.Fatalf("reachable expiring credit should take priority over the system reserve: %+v", p)
		}
		if blocked, _ := ledger.Reserve.Blocked("z-smaller"); !blocked || f.backend.consumeCalls != 0 {
			t.Fatalf("system quota at its protected floor was exposed: blocked=%t consumes=%d", blocked, f.backend.consumeCalls)
		}
	})
}

func testAgreementAnnounced(t *testing.T) {
	f := newAgreementPortfolio(t, []int{30}, []int{20}, 48*time.Hour, 21*24*time.Hour)
	now := f.deps.App.Clock.Now()
	revision := f.accept(t).Revision
	announced := now.Add(12 * time.Hour)
	f.deps.App.AnnouncedReset = func(context.Context, time.Time) time.Time { return announced }
	f.withWorker(t, func(worker *proxy.CodexResetScheduler) {
		r, tty := f.report(t, worker, nil)
		if r.Providers[0].Aggregate == nil {
			t.Fatalf("global weekly advice missing: %s", tty)
		}
		w := r.Providers[0].Aggregate.Windows[quota.Window7Day]
		if p := w.WeeklyPlan; p == nil || p.Event != "global_weekly" || !p.Until.Equal(announced) || (!p.CreditAt.IsZero() && p.CreditAt.Before(announced)) || !strings.Contains(tty, "    ~12h") {
			t.Fatalf("surviving grant must wait for global reset: %+v, %s", p, tty)
		}
		if p := w.WeeklyPlan; p.Revision <= revision {
			t.Fatalf("announcement did not publish a replacement for revision %d: %+v", revision, p)
		}
		revision = w.WeeklyPlan.Revision
		q := f.usage.results[0].Windows[quota.Window7Day]
		q.RemainingPct = 0
		f.usage.results[0].Windows[quota.Window7Day] = q
		got, err := f.deps.App.RedeemScheduledReset(t.Context(), []codex.AccountKey{"z-smaller"})
		if got != "" || err != nil || f.backend.consumeCalls != 0 {
			t.Fatalf("held credit consumed: account=%s, err=%v, calls=%d", got, err, f.backend.consumeCalls)
		}
	})
	// New evidence invalidates the old horizon even between scheduled ticks.
	f.usage.results[0].Windows[quota.Window7Day] = quota.Window{RemainingPct: 30, ResetAtUnix: now.Add(48 * time.Hour).Unix()}
	for _, change := range []struct {
		announcement time.Time
		event        string
		horizon      time.Duration
	}{
		{now.Add(6 * time.Hour), "global_weekly", 6 * time.Hour},
		{time.Time{}, "natural_weekly", 48 * time.Hour},
	} {
		announced = change.announcement
		f.withWorker(t, func(worker *proxy.CodexResetScheduler) {
			r, _ := f.report(t, worker, nil)
			p := r.Providers[0].Aggregate.Windows[quota.Window7Day].WeeklyPlan
			if p == nil || p.Event != change.event || !p.Until.Equal(now.Add(change.horizon)) || p.Revision <= revision || f.backend.consumeCalls != 0 {
				t.Fatalf("announcement change=%v, previous revision=%d, got %+v, consumes=%d", announced, revision, p, f.backend.consumeCalls)
			}
			revision = p.Revision
		})
	}
}

func testAgreementBatch(t *testing.T) {
	f := newAgreementPortfolio(t, []int{30}, []int{144}, 8*time.Hour, 21*24*time.Hour)
	now := f.deps.App.Clock.Now()
	workloads, err := history.New(fsutil.OSFileSystem{}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	recorder := workloads.NewWorkloadRecorder(now)
	for _, session := range []string{"one", "two", "three", "four"} {
		recorder.Start(now, history.WorkloadTurn{Provider: "codex", Model: "gpt-5.3-codex", Account: "z-smaller", Session: session, Turn: session})
	}
	if err := recorder.Flush(now); err != nil {
		t.Fatal(err)
	}
	f.deps.App.History = agreementHistory{staticCodexResetCLIHistory{f.estimates}, 2 / time.Hour.Seconds(), workloads}
	hint, err := f.deps.App.SetDemandHint(t.Context(), 1, 2*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if !hint.Until.Equal(now.Add(2 * time.Hour)) {
		t.Errorf("hint=%+v", hint)
	}
	f.withWorker(t, func(worker *proxy.CodexResetScheduler) {
		r, tty := f.report(t, worker, nil)
		if r.LocalWorkload == nil || r.LocalWorkload.ActiveSessions != 4 || r.LocalWorkload.ActiveTurns != 4 {
			t.Fatalf("observed batch missing from report: %+v", r.LocalWorkload)
		}
		if r.Providers[0].Aggregate == nil {
			t.Fatalf("hint missing from single-account report: %s", tty)
		}
		p := r.Providers[0].Aggregate.Windows[quota.Window7Day].WeeklyPlan
		if p == nil || !p.HintUntil.Equal(hint.Until) || p.RemainingAtRefill < 5.9999 || p.RemainingAtRefill > 6.0001 || !p.CreditAt.IsZero() || !strings.Contains(tty, "6%") {
			t.Fatalf("two-hour batch should leave six points at free refill: %+v, %s", p, tty)
		}
	})
	// The batch continued. At the exact expiry fresh readings show eighteen
	// points and six more hours until the refill. At six points/hour they
	// last only three hours, so the free bridge requires half the burn.
	f.deps.App.Clock = codexResetCLIClock{hint.Until}
	w := f.usage.results[0].Windows[quota.Window7Day]
	w.RemainingPct = 18
	f.usage.results[0].Windows[quota.Window7Day] = w
	f.withWorker(t, func(worker *proxy.CodexResetScheduler) {
		r, tty := f.report(t, worker, nil)
		p := r.Providers[0].Aggregate.Windows[quota.Window7Day].WeeklyPlan
		if p == nil || !p.HintUntil.IsZero() || p.TargetPct == nil || *p.TargetPct != 50 || p.FreeGapDuration != 3*time.Hour || !strings.Contains(tty, "50%") {
			t.Fatalf("expired batch hint overrode fresh usage: %+v, %s", p, tty)
		}
	})
	state, err := f.deps.App.Schedule.Load()
	if err != nil || state.Enabled || f.backend.consumeCalls != 0 {
		t.Fatalf("hint changed credit authority: %+v %v", state, err)
	}
}
