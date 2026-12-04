package app

import (
	"context"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/history"
	"github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/quota"
)

type weeklyPoolHistory struct {
	recordingResetHistory
	*history.Store
}

func (h *weeklyPoolHistory) UpdateAndGetEstimates(ctx context.Context, usage map[string][]quota.Result, now int64) (history.BurnRates, history.RateEstimates, error) {
	rates, estimates, err := h.recordingResetHistory.UpdateAndGetEstimates(ctx, usage, now)
	if err != nil {
		return nil, nil, err
	}
	at := time.Unix(now, 0).UTC()
	snap, err := h.ReadWorkload(at)
	for _, r := range usage["codex"] {
		key := history.BurnRateKey{ProviderID: "codex", AccountKey: r.AccountID, Window: "7d"}
		if e, ok := estimates[key]; ok {
			e.EligibleAccounts = snap.CodexEligibleAccounts(r.AccountKey, at)
			estimates[key] = e
		}
	}
	return rates, estimates, err
}

func TestAdaptiveInputsUseObservedWeeklyRoutingEligibility(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 5, 0, 0, time.UTC)
	svc, backend, usage, _ := completeResetApp(now)
	backend.snapshot.Accounts = backend.snapshot.Accounts[:2]
	usage.results = usage.results[:2]
	store, err := history.New(fsutil.NewMemFS(), "/cache")
	if err != nil {
		t.Fatal(err)
	}
	h := &weeklyPoolHistory{Store: store}
	h.estimates = make(history.RateEstimates)
	svc.History = h
	from := now.Add(-5 * time.Minute)
	writer := store.NewWorkloadRecorder(from)
	for i, a := range backend.snapshot.Accounts {
		key := string(a.AccountKey)
		eligible := []string{key}
		if i == 0 {
			eligible = []string{"account-a", "account-b"}
		}
		writer.Start(from, history.WorkloadTurn{Provider: "codex", Model: "model", Account: key, EligibleAccounts: eligible})
		usage.results[i].AccountKey = key
		rate := []float64{5, 43}[i] / 86400
		h.estimates[history.BurnRateKey{ProviderID: "codex", AccountKey: a.AccountID, Window: "7d"}] = history.RateEstimate{RecentRatePctPerS: &rate, Samples: 3}
		usage.results[i].RateLimitTier = []string{"default", "default_pro_5x"}[i]
	}
	if err := writer.Flush(now); err != nil {
		t.Fatal(err)
	}
	inputs, err := svc.readResetRecommendation(t.Context(), true, now, &codex.ResetAutomationState{})
	if err != nil {
		t.Fatal(err)
	}
	classes := inputs.portfolio.Workloads
	if len(classes) != 2 || !slices.Equal(classes[0].EligibleAccounts, []string{"account-a", "account-b"}) || !slices.Equal(classes[1].EligibleAccounts, []string{"account-b"}) ||
		math.Abs(classes[0].BurnUnitsPerS*86400-5) > 1e-9 || math.Abs(classes[1].BurnUnitsPerS*86400-215) > 1e-9 {
		t.Fatalf("measured demand by eligible accounts = %+v", classes)
	}
	delete(h.estimates, history.BurnRateKey{ProviderID: "codex", AccountKey: "acct-b", Window: "7d"})
	inputs, err = svc.readResetRecommendation(t.Context(), true, now, &codex.ResetAutomationState{})
	if err != nil || len(inputs.portfolio.Workloads) != 0 {
		t.Fatalf("partial attribution replaced the pooled baseline with %+v, err %v", inputs.portfolio.Workloads, err)
	}
}
