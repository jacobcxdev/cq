package history

import (
	"context"
	"fmt"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/quota"
)

func TestStoredWorkloadForecastUsesComparableHistory(t *testing.T) {
	for _, fixture := range []struct {
		name       string
		partial    bool
		quotaDelay time.Duration
	}{
		{name: "continuous observations"},
		{name: "quota poll and proxy flush run separately", quotaDelay: 13 * time.Second},
		{name: "one minute visible per five-minute observation", partial: true},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			fs := fsutil.NewMemFS()
			store, err := New(fs, "/cache")
			if err != nil {
				t.Fatal(err)
			}
			start := time.Date(2026, 12, 4, 14, 0, 0, 0, time.UTC)
			window := 5 * time.Minute
			key := BurnRateKey{ProviderID: "codex", AccountKey: "id-a", Window: "7d"}
			rec := store.NewWorkloadRecorder(start)
			eligible := []string{"route-a", "route-b"}
			remaining := 90.0
			var lastEstimate RateEstimate
			var inputs map[string][]quota.Result
			post := func(now time.Time) {
				t.Helper()
				w := quota.Window{RemainingPct: int(remaining), RemainingPctExact: &remaining, ResetAtUnix: start.Add(7 * 24 * time.Hour).Unix()}
				inputs = map[string][]quota.Result{"codex": {{AccountID: "id-a", AccountKey: "route-a", Status: quota.StatusOK, Windows: map[quota.WindowName]quota.Window{quota.Window7Day: w}}}}
				_, estimates, err := store.UpdateAndGetEstimates(context.Background(), inputs, now.Unix())
				if err != nil {
					t.Fatal(err)
				}
				est, _ := estimates.Get(key)
				lastEstimate = est
				if observed := store.workloadSamples(key, now); observed != nil && observed.Anchor.Start.Equal(now) && observed.Anchor.Covered && est.RecentRatePctPerS != nil && observed.Anchor.BaselineRate != *est.RecentRatePctPerS {
					t.Fatalf("stored baseline %v differs from observed rate at forecast cutoff %v", observed.Anchor.BaselineRate, *est.RecentRatePctPerS)
				}
			}
			post(start)
			for i := 0; i < 20; i++ {
				from := start.Add(time.Duration(i) * window)
				until := from.Add(window)
				if fixture.partial {
					from = until.Add(-time.Minute)
					rec = store.NewWorkloadRecorder(from)
				}
				model := "quiet"
				consumed := 0.2
				if i >= 6 {
					model = "busy"
					consumed = 0.6
				}
				h := rec.Start(from, WorkloadTurn{Account: "route-a", EligibleAccounts: eligible, Provider: "codex", Model: model, Effort: "high", Session: "session-1", Turn: fmt.Sprint(i)})
				rec.Finish(until, h, "served")
				if err := rec.Flush(until); err != nil {
					t.Fatal(err)
				}
				remaining -= consumed
				post(until.Add(fixture.quotaDelay))
				if i == 4 && !fixture.partial {
					if lastEstimate.WorkloadForecast != nil || !slices.Equal(lastEstimate.EligibleAccounts, eligible) {
						t.Fatalf("observed eligibility independent of unqualified rate: %+v", lastEstimate)
					}
				}
			}
			now := start.Add(20 * window).Add(fixture.quotaDelay)
			reader, err := New(fs, "/cache")
			if err != nil {
				t.Fatal(err)
			}
			preview, err := reader.ReadUsageEstimates(inputs, now.Unix())
			if err != nil {
				t.Fatal(err)
			}
			for _, estimate := range []RateEstimate{lastEstimate, preview[key]} {
				forecast := estimate.WorkloadForecast
				if fixture.partial {
					if forecast != nil || len(estimate.EligibleAccounts) != 0 {
						t.Fatalf("partial calibration attached to %v", estimate)
					}
				} else if !slices.Equal(estimate.EligibleAccounts, eligible) || forecast == nil || math.Abs(forecast.Rate-0.6/300) > 1e-12 || !forecast.Until.Equal(now.Add(window)) {
					t.Fatalf("normal estimator path missing qualified five-minute rate: %+v", forecast)
				}
			}
			const baseline = 0.2 / 300
			rate, applied := reader.PlanningWorkloadRate(key, now, baseline)
			if fixture.partial {
				if applied || rate != baseline {
					t.Fatalf("partial cover labelled quota: %v %v", rate, applied)
				}
				return
			}
			if !applied || math.Abs(rate-0.6/300) > 1e-12 {
				t.Fatalf("want calibrated busy model at 0.6 points per interval; got rate %v applied %v", rate, applied)
			}
			// A cached balance can still yield an ETA, but cannot qualify new model weights.
			inputs["codex"][0].CacheAge = 60
			cached, err := reader.ReadUsageEstimates(inputs, now.Unix())
			if err != nil || cached[key].WorkloadForecast != nil || len(cached[key].EligibleAccounts) != 0 {
				t.Fatalf("stale provider input forecast=%+v err=%v", cached[key].WorkloadForecast, err)
			}
			inputs["codex"][0].CachedWeeklyBalance = true
			report, err := reader.ReadUsageEstimates(inputs, now.Unix())
			if err != nil || report[key].WorkloadForecast != nil || !slices.Equal(report[key].EligibleAccounts, eligible) {
				t.Fatalf("report cache lost measured routes or trained model weights: %+v, %v", report[key], err)
			}
			inputs["codex"][0].CachedWeeklyBalance = false
			inputs["codex"][0].CacheAge = 0
			if _, ok := reader.PlanningWorkloadRate(key, now.Add(16*time.Minute), baseline); ok {
				t.Fatal("stale quota qualified")
			}
			if _, ok := reader.PlanningWorkloadRate(key, now.Add(3*time.Minute), baseline); ok {
				t.Fatal("stale workload qualified")
			}
			h := rec.Start(now, WorkloadTurn{Account: "route-a", EligibleAccounts: eligible, Provider: "codex", Model: "busy", Effort: "high", Session: "session-1", Turn: "next"})
			restricted := rec.Start(now, WorkloadTurn{Account: "route-a", EligibleAccounts: []string{"route-a"}, Provider: "codex", Model: "busy", Effort: "high", Session: "session-2", Turn: "restricted"})
			rec.Finish(now.Add(window), h, "served")
			rec.Finish(now.Add(window), restricted, "served")
			if err := rec.Flush(now.Add(window)); err != nil {
				t.Fatal(err)
			}
			remaining -= 0.6
			now = now.Add(window)
			post(now)
			mixed, err := reader.ReadUsageEstimates(inputs, now.Unix())
			if err != nil || len(lastEstimate.EligibleAccounts) != 0 || len(mixed[key].EligibleAccounts) != 0 {
				t.Fatalf("mixed eligibility attached: %+v/%+v err=%v", lastEstimate.EligibleAccounts, mixed[key].EligibleAccounts, err)
			}
			h = rec.Start(now, WorkloadTurn{Account: "route-a", EligibleAccounts: eligible, Provider: "codex", Model: "busy", Effort: "high", Session: "session-1", Turn: "next-2"})
			foreign := rec.Start(now, WorkloadTurn{Provider: "codex", Model: "unknown-source", Session: "other", Turn: "unknown-account"})
			rec.Finish(now.Add(window), h, "served")
			rec.Finish(now.Add(window), foreign, "served")
			if err := rec.Flush(now.Add(window)); err != nil {
				t.Fatal(err)
			}
			remaining -= 0.6
			post(now.Add(window))
			if _, ok := reader.PlanningWorkloadRate(key, now.Add(window), baseline); ok {
				t.Fatal("unattributed Codex traffic was assigned to a known account")
			}
		})
	}
}
