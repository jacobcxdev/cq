package app

import (
	"bytes"
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/history"
	"github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/quota"
	"github.com/jacobcxdev/cq/internal/resetcoord"
)

func TestSharedHintMatchesStandaloneCapture(t *testing.T) {
	svc, backend, usage, _ := automationFixture(t)
	now := svc.now()
	historySource := &hintHistory{ordinary: make(map[history.BurnRateKey]float64)}
	historySource.estimates = make(history.RateEstimates)
	svc.History = historySource
	var logical []codex.LogicalAccount
	for i, account := range backend.snapshot.Accounts {
		logical = append(logical, codex.LogicalAccount{Key: account.AccountKey,
			Identity: codex.AccountIdentity{AccountID: account.AccountID, UserID: "test"}})
		usage.results[i].RateLimitTier = "pro_2x"
		key := history.BurnRateKey{ProviderID: "codex", AccountKey: account.AccountID, Window: "7d"}
		recent := float64(i) / time.Hour.Seconds()
		historySource.estimates[key] = history.RateEstimate{RecentRatePctPerS: &recent, Samples: 4,
			WorkloadForecast: &quota.WorkloadForecast{Rate: recent * 2, Until: now.Add(5 * time.Minute)}}
		historySource.ordinary[key] = 1 / time.Hour.Seconds()
	}
	ids, err := resetcoord.NewIdentityMap(bytes.Repeat([]byte{4}, 32), logical)
	if err != nil {
		t.Fatal(err)
	}
	local, err := svc.SetDemandHint(t.Context(), 2, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	inputs, err := svc.readResetRecommendation(t.Context(), false, now, nil)
	if err != nil {
		t.Fatal(err)
	}
	state := resetcoord.State{Now: now.Unix(), Observations: sharedObservations(inputs, ids, historySource)}
	for _, observed := range state.Observations {
		state.Accounts = append(state.Accounts, observed.Account)
	}
	if len(state.Accounts) != len(logical) {
		t.Fatal("fixture omitted physical account")
	}
	shared, err := captureSharedDemandHint(state, 2, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	decoded := sharedHintForLocal(shared, ids, now)
	if decoded == nil || !reflect.DeepEqual(local.AccountRates, decoded.AccountRates) ||
		!reflect.DeepEqual(local.OrdinaryAccountRates, decoded.OrdinaryAccountRates) ||
		math.Abs(local.ReferenceRate-decoded.ReferenceRate) > 1e-10 ||
		math.Abs(local.OrdinaryRate-decoded.OrdinaryRate) > 1e-10 || !local.Until.Equal(decoded.Until) {
		t.Fatalf("equivalent measurements captured different workload: local %+v, shared %+v", local, decoded)
	}
}

func TestSharedHintCapturesWeightedDemandOncePerPhysicalAccount(t *testing.T) {
	now := time.Unix(1000, 0).UTC()
	ordinary := 0.001
	state := resetcoord.State{Now: now.Unix(), Accounts: []string{"a", "b"}, Hint: &quota.DemandHint{
		Start: now.Add(-time.Minute), Until: now.Add(time.Hour), Multiplier: 4, ReferenceRate: 1,
	}}
	observe := func(account string, at time.Time, rate float64, multiplier int) resetcoord.Observation {
		return resetcoord.Observation{Account: account, ObservedAt: at.Unix(), ResetAt: at.Add(time.Hour).Unix(), Multiplier: multiplier,
			Windows: map[string]resetcoord.ObservedWindow{"7d": {
				ResetAt: at.Add(time.Hour).Unix(), BurnPctPerSecond: rate, RecentPctPerSecond: &rate, OrdinaryPctPerSecond: &ordinary, RateSource: "observed", EligibleAccounts: []string{"a", "b"},
			}},
		}
	}
	state.Observations = []resetcoord.Observation{
		observe("a", now.Add(-time.Second), .002, 20),
		observe("a", now, .003, 20),
		observe("b", now, 0, 5),
	}
	hint, err := captureSharedDemandHint(state, 2, 30*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(hint.ReferenceRate-.06) > 1e-10 || math.Abs(hint.OrdinaryRate-.025) > 1e-10 ||
		hint.Multiplier != 2 || len(hint.Workloads) != 1 || !hint.Until.Equal(now.Add(30*time.Minute)) {
		t.Fatalf("expected one current and ordinary observation per account, got %+v", hint)
	}
	state.Accounts = append(state.Accounts, "missing")
	if _, err := captureSharedDemandHint(state, 2, time.Minute); err == nil {
		t.Fatal("a missing physical account cannot mean observed idle")
	}
}
