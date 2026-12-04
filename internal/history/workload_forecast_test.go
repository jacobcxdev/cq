package history

import (
	"math"
	"slices"
	"testing"
	"time"
)

// Each baseline is the rate available to CQ at the start of its test interval.
func TestWorkloadForecastWalkForward(t *testing.T) {
	const class = "codex/sol/high:two-active"
	now := time.Unix(1800000000, 0).UTC()
	horizon := 10 * time.Minute
	recent := 1 / horizon.Seconds()
	samples := make([]WorkloadForecastSample, 0, 10)
	for i := range 8 {
		at := now.Add(time.Duration(i) * horizon)
		samples = append(samples, WorkloadForecastSample{
			Start: at, End: at.Add(horizon), Class: class, Covered: true,
			StartRemaining: 80, EndRemaining: 77, BaselineRate: recent,
		})
	}
	cutoff := now.Add(8 * horizon)
	predict := func(samples []WorkloadForecastSample, cutoff time.Time) WorkloadForecastEstimate {
		return CalibrateWorkloadForecast(samples, cutoff, class, horizon, recent, true)
	}
	want := predict(samples, cutoff)
	if !want.Applied || !want.Known || math.Abs(want.RatePctPerS-3*recent) > 1e-12 || want.ValidationSamples < 2 || want.BaselineError <= want.ForecastError {
		t.Fatalf("forecast should improve over recent burn on unseen outcomes: %+v", want)
	}
	for _, shift := range []time.Duration{0, horizon, -horizon / 2} {
		future := samples[0]
		future.Start, future.End = cutoff.Add(shift), cutoff.Add(shift+horizon)
		future.EndRemaining = 1
		scrambled := append(slices.Clone(samples), future)
		slices.Reverse(scrambled)
		if got := predict(scrambled, cutoff); got != want {
			t.Errorf("future outcomes changed estimate: got %+v, want %+v", got, want)
		}
	}
	t.Run("no double counting repeated observations", func(t *testing.T) {
		if got := predict(append(slices.Clone(samples), samples...), cutoff); got != want {
			t.Fatalf("duplicate evidence changed validation: %+v vs %+v", got, want)
		}
	})
	t.Run("persisted copy of same observation", func(t *testing.T) {
		stored := slices.Clone(samples)
		for i := range stored {
			stored[i].Start = stored[i].Start.In(time.FixedZone("other", 60*60))
			stored[i].End = stored[i].End.In(time.FixedZone("other", 60*60))
		}
		if got := predict(append(slices.Clone(samples), stored...), cutoff); got != want {
			t.Fatalf("equivalent persisted timestamps changed forecast: %+v vs %+v", got, want)
		}
	})
	t.Run("a weak class loses to recent burn", func(t *testing.T) {
		changing := slices.Clone(samples)
		for i := range changing {
			debit := float64(i + 1)
			changing[i].BaselineRate = debit / horizon.Seconds()
			changing[i].EndRemaining = changing[i].StartRemaining - debit
		}
		got := predict(changing, cutoff)
		if got.Applied || got.Reason != "no_improvement" || got.ForecastError <= got.BaselineError || got.RatePctPerS != recent {
			t.Fatalf("%+v", got)
		}
	})
	t.Run("baseline wins ties", func(t *testing.T) {
		equal := slices.Clone(samples)
		for i := range equal {
			equal[i].BaselineRate = 3 * recent
		}
		got := predict(equal, cutoff)
		if got.Applied || got.RatePctPerS != recent || got.Reason != "no_improvement" {
			t.Fatalf("%+v", got)
		}
	})
	t.Run("sparse unrelated or partially observed evidence", func(t *testing.T) {
		modified := slices.Clone(samples)
		modified[1].Covered = false
		modified[2].Class = "another profile"
		modified[3].End = modified[3].Start.Add(2 * horizon)
		modified[4].EndRemaining = 99 // refill or correction
		modified[5].StartRemaining = math.NaN()
		modified[6].EndRemaining = 0 // exhausted with no reliable time of depletion
		modified[7].EndRemaining = 101
		got := predict(modified, cutoff)
		if got.Applied || !got.Known || got.ValidationSamples != 0 || got.Reason != "insufficient_history" {
			t.Fatalf("%+v", got)
		}
		for _, f := range []WorkloadForecastEstimate{
			CalibrateWorkloadForecast(samples, cutoff, "", horizon, recent, true),
			CalibrateWorkloadForecast(samples, cutoff, class, horizon, recent, false),
		} {
			if f.Applied || !f.Known || f.RatePctPerS != recent || f.Reason != "incomplete_coverage" {
				t.Fatalf("%+v", f)
			}
		}
		f := CalibrateWorkloadForecast(samples, cutoff, class, horizon, math.NaN(), true)
		if f.Known || f.Applied {
			t.Fatalf("missing baseline became known: %+v", f)
		}
	})
}

func TestWorkloadForecastUsesObservedDepletionTime(t *testing.T) {
	now := time.Unix(1800000000, 0)
	horizon := 10 * time.Minute
	samples := make([]WorkloadForecastSample, 7)
	for i := range samples {
		start := now.Add(time.Duration(i) * horizon)
		samples[i] = WorkloadForecastSample{Start: start, End: start.Add(horizon), DepletedAt: start.Add(horizon / 2), Class: "busy", Covered: true, StartRemaining: 3, EndRemaining: 0, BaselineRate: 3 / horizon.Seconds()}
	}
	f := CalibrateWorkloadForecast(samples, now.Add(7*horizon), "busy", horizon, 3/horizon.Seconds(), true)
	if !f.Applied || math.Abs(f.RatePctPerS-6/horizon.Seconds()) > 1e-12 || f.BaselineError != 0 || f.ForecastError != 0 ||
		f.DepletionSamples < 2 || f.BaselineDepletionError != horizon/2 || f.ForecastDepletionError != 0 {
		t.Fatalf("identical final zero balances should still distinguish time to depletion: %+v", f)
	}
}

func TestWorkloadForecastMatchesPollingJitter(t *testing.T) {
	horizon := 5 * time.Minute
	cursor := time.Unix(1800000000, 0)
	candidate := 1.0 / 100
	baseline := 1.0 / 300
	var samples []WorkloadForecastSample
	for _, span := range []time.Duration{296, 307, 300, 309, 291, 303} {
		elapsed := span * time.Second
		samples = append(samples, WorkloadForecastSample{
			Start: cursor, End: cursor.Add(elapsed), Class: "busy", Covered: true,
			StartRemaining: 80, EndRemaining: 80 - candidate*elapsed.Seconds(), BaselineRate: baseline,
		})
		cursor = cursor.Add(elapsed)
	}
	got := CalibrateWorkloadForecast(samples, cursor, "busy", horizon, baseline, true)
	if !got.Applied || got.ValidationSamples != 5 || math.Abs(got.RatePctPerS-candidate) > 1e-12 || got.ForecastError > 1e-12 {
		t.Fatalf("actual elapsed time should drive predictions and scoring despite polling jitter: %+v", got)
	}
	other := CalibrateWorkloadForecast(samples, cursor, "busy", 3*horizon, baseline, true)
	if other.Applied || other.ValidationSamples != 0 || other.Reason != "insufficient_history" {
		t.Fatalf("unsupported horizon: %+v", other)
	}
}
