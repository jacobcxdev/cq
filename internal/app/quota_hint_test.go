package app

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/history"
	"github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/quota"
)

type hintHistory struct {
	recordingResetHistory
	ordinary map[history.BurnRateKey]float64
}

func (h *hintHistory) ReadUsageEstimates(_ map[string][]quota.Result, _ int64) (history.RateEstimates, error) {
	return h.estimates, nil
}
func (h *hintHistory) OrdinaryWorkloadRate(key history.BurnRateKey, _ time.Time) (float64, bool) {
	r, ok := h.ordinary[key]
	return r, ok
}

func TestDemandHintCapturesOnceWithoutCreditAuthority(t *testing.T) {
	svc, backend, usage, _ := automationFixture(t)
	h := &hintHistory{ordinary: map[history.BurnRateKey]float64{}}
	h.estimates = history.RateEstimates{}
	svc.History = h
	for i := range usage.results {
		result := &usage.results[i]
		result.RateLimitTier = "pro_2x"
		r := float64(i) / time.Hour.Seconds()
		k := history.BurnRateKey{ProviderID: "codex", AccountKey: result.AccountID, Window: "7d"}
		h.estimates[k] = history.RateEstimate{Samples: 4, RecentRatePctPerS: &r}
		h.ordinary[k] = 1.0 / (3 * time.Hour.Seconds())
	}
	ctx := context.Background()
	got, err := svc.SetDemandHint(ctx, 2, 2*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if got.ReferenceRate*time.Hour.Seconds() != 6 || !got.OrdinaryKnown || got.OrdinaryRate*time.Hour.Seconds() != 2 || !got.Until.Equal(svc.now().Add(2*time.Hour)) {
		t.Fatalf("wrong captured baseline: %+v", got)
	}
	state, err := svc.Schedule.Load()
	if err != nil || state.Enabled || state.PlanValid || state.DemandHint == nil || !state.DemandHint.Active(svc.now()) || backend.consumeCalls != 0 {
		t.Fatalf("hint changed authority or did not persist: %+v, %v", state, err)
	}
	delete(h.estimates, history.BurnRateKey{ProviderID: "codex", AccountKey: usage.results[0].AccountID, Window: "7d"})
	if _, err := svc.SetDemandHint(ctx, 1, time.Minute); err == nil {
		t.Fatal("unknown reference unexpectedly replaced active hint")
	}
	preserved, _ := svc.Schedule.Load()
	if preserved.Revision != state.Revision || preserved.DemandHint.Multiplier != 2 {
		t.Fatal("invalid replacement changed saved hint")
	}
	if err := svc.ClearDemandHint(ctx); err != nil {
		t.Fatal(err)
	}
	cleared, _ := svc.Schedule.Load()
	if cleared.DemandHint != nil || cleared.Enabled || h.calls != 0 {
		t.Fatalf("unexpected history or authority after clear: %+v, calls=%d", cleared, h.calls)
	}
}

func TestDemandHintIsInBothPlannerInputsUntilExpiry(t *testing.T) {
	svc, _, _, _ := automationFixture(t)
	now := svc.now()
	hint := &quota.DemandHint{Start: now, Until: now.Add(time.Hour), Multiplier: 2, ReferenceRate: 6}
	if err := svc.replaceDemandHint(context.Background(), hint); err != nil {
		t.Fatal(err)
	}
	state, err := svc.Schedule.Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, adaptive := range []*codex.ResetAutomationState{nil, &state} {
		for _, at := range []time.Time{now, hint.Until} {
			in, err := svc.readResetRecommendation(context.Background(), false, at, adaptive)
			if err != nil || (in.portfolio.DemandHint != nil) != at.Before(hint.Until) {
				t.Fatalf("at=%s adaptive=%t hint=%+v err=%v", at, adaptive != nil, in.portfolio.DemandHint, err)
			}
		}
	}
}

func TestClearMissingDemandHintKeepsActivePlan(t *testing.T) {
	svc, _, _, _ := automationFixture(t)
	state, err := svc.Schedule.Update(context.Background(), func(s *codex.ResetAutomationState) error {
		s.Mode = codex.ResetAutomationAdaptive
		s.AutoEnrol = true
		s.Enabled = true
		s.PlanValid = true
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.ClearDemandHint(context.Background()); err != nil {
		t.Fatal(err)
	}
	next, err := svc.Schedule.Load()
	if err != nil || next.Revision != state.Revision || !next.PlanValid {
		t.Fatalf("clear without a hint invalidated plan: %+v, %v", next, err)
	}
}

func TestFirstScheduleAcceptanceAfterDemandHint(t *testing.T) {
	for _, action := range []string{"retain", "clear", "disable"} {
		t.Run(action, func(t *testing.T) {
			svc, _, _, _ := automationFixture(t)
			now := svc.now()
			ctx := context.Background()
			hint := &quota.DemandHint{Start: now, Until: now.Add(time.Hour), Multiplier: 1, ReferenceRate: 1}
			if err := svc.replaceDemandHint(ctx, hint); err != nil {
				t.Fatal(err)
			}
			switch action {
			case "clear":
				if err := svc.ClearDemandHint(ctx); err != nil {
					t.Fatal(err)
				}
			case "disable":
				automationChange(t, svc, CodexResetScheduleChange{Action: "disable"})
			}
			state := automationChange(t, svc, CodexResetScheduleChange{Action: "accept"})
			if state.Enabled != (action != "disable") {
				t.Fatalf("enabled=%t after %s then accept", state.Enabled, action)
			}
		})
	}
}

func TestDemandHintCapturesCurrentAutomaticWorkload(t *testing.T) {
	svc, _, usage, _ := automationFixture(t)
	h := &hintHistory{}
	h.estimates = history.RateEstimates{}
	svc.History = h
	now := svc.now()
	zero := 0.0
	for _, r := range usage.results {
		key := history.BurnRateKey{ProviderID: "codex", AccountKey: r.AccountID, Window: "7d"}
		h.estimates[key] = history.RateEstimate{Samples: 4, RecentRatePctPerS: &zero}
	}
	hint, err := svc.SetDemandHint(t.Context(), 2, time.Hour)
	if err != nil || hint.ReferenceRate != 0 {
		t.Fatalf("observed idle should be a known zero: %+v %v", hint, err)
	}
	key := history.BurnRateKey{ProviderID: "codex", AccountKey: usage.results[0].AccountID, Window: "7d"}
	h.estimates[key] = history.RateEstimate{Samples: 4, RecentRatePctPerS: &zero, WorkloadForecast: &quota.WorkloadForecast{Rate: 6 / time.Hour.Seconds(), Until: now.Add(5 * time.Minute)}}
	hint, err = svc.SetDemandHint(t.Context(), 2, time.Hour)
	if err != nil || hint.ReferenceRate*time.Hour.Seconds() != float64(6*quota.ExtractMultiplier(usage.results[0].RateLimitTier)) {
		t.Fatalf("hint did not capture current automatic reference: %+v %v", hint, err)
	}
}

type capturedMixHistory struct {
	*hintHistory
	store *history.Store
}

func (h capturedMixHistory) ReadWorkload(at time.Time) (history.WorkloadSnapshot, error) {
	return h.store.ReadWorkload(at)
}

func TestDemandHintPersistsObservedEligibilityAtCapture(t *testing.T) {
	svc, backend, usage, _ := automationFixture(t)
	backend.snapshot.Accounts = backend.snapshot.Accounts[:2]
	usage.results = usage.results[:2]
	store, err := history.New(fsutil.NewMemFS(), "/history")
	if err != nil {
		t.Fatal(err)
	}
	h := &hintHistory{}
	h.estimates = make(history.RateEstimates)
	svc.History = capturedMixHistory{h, store}
	now := svc.now()
	writer := store.NewWorkloadRecorder(now.Add(-5 * time.Minute))
	for i, acct := range backend.snapshot.Accounts {
		class := []string{"account-a", "account-b"}
		if i == 1 {
			class = class[1:]
		}
		writer.Start(now.Add(-5*time.Minute), history.WorkloadTurn{Provider: "codex", Model: "test", Account: string(acct.AccountKey), EligibleAccounts: class})
		rate := float64(i+1) / time.Hour.Seconds()
		h.estimates[history.BurnRateKey{ProviderID: "codex", AccountKey: acct.AccountID, Window: "7d"}] = history.RateEstimate{Samples: 4, RecentRatePctPerS: &rate}
	}
	if err := writer.Flush(now); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SetDemandHint(t.Context(), 1, time.Hour); err != nil {
		t.Fatal(err)
	}
	reopened := codex.NewResetAutomationStore(svc.Schedule.FS, svc.Schedule.Path)
	state, err := reopened.Load()
	if err != nil {
		t.Fatal(err)
	}
	hint := state.DemandHint
	if hint == nil || len(hint.Workloads) != 2 || !slices.Equal(hint.Workloads[0].EligibleAccounts, []string{"account-a", "account-b"}) || !slices.Equal(hint.Workloads[1].EligibleAccounts, []string{"account-b"}) {
		t.Fatalf("saved mixed workload: %+v", hint)
	}
	for _, work := range hint.Workloads {
		if work.BurnUnitsPerS != hint.AccountRates[work.AccountKey] {
			t.Fatalf("capture mismatch: %+v", hint)
		}
	}
}
