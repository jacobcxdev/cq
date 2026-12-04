package history

import (
	"math"
	"slices"
	"time"
)

// WorkloadForecastSample describes a measured interval for one physical account
// and window. Class and BaselineRate are recorded at Start. Remaining balances
// are in percentage points and rates are percentage points per second.
// Covered requires comparable quota observations in a single epoch, and
// sufficient visibility to assign the observed workload class. DepletedAt is
// optional and must be an observed onset, not the timestamp of a later poll.
type WorkloadForecastSample struct {
	Start, End                   time.Time
	Class                        string
	StartRemaining, EndRemaining float64
	BaselineRate                 float64
	Covered                      bool
	DepletedAt                   time.Time
}

// WorkloadForecastEstimate records the rate actually selected and paired
// walk-forward validation errors. Balance errors are mean absolute percentage
// point errors. Depletion errors compare elapsed times within the horizon.
type WorkloadForecastEstimate struct {
	RatePctPerS                                    float64
	Known, Applied                                 bool
	Reason                                         string
	ValidationSamples, DepletionSamples            int
	BaselineError, ForecastError                   float64
	BaselineDepletionError, ForecastDepletionError time.Duration
}

// CalibrateWorkloadForecast falls back to measured recent burn until held-out
// intervals support a workload-conditioned rate for this class and horizon.
func CalibrateWorkloadForecast(samples []WorkloadForecastSample, asOf time.Time, class string, horizon time.Duration, baseline float64, covered bool) WorkloadForecastEstimate {
	if !validWorkloadRate(baseline) {
		return WorkloadForecastEstimate{Reason: "unknown_baseline"}
	}
	result := WorkloadForecastEstimate{RatePctPerS: baseline, Known: true, Reason: "insufficient_history"}
	if !covered || class == "" {
		result.Reason = "incomplete_coverage"
		return result
	}
	if asOf.IsZero() || horizon <= 0 {
		return result
	}
	selected := make([]WorkloadForecastSample, 0, len(samples))
	for _, sample := range samples {
		// A five-minute poll can land seconds late. Admit at most 5% jitter
		// around the requested horizon and score against the actual interval.
		elapsed := sample.End.Sub(sample.Start)
		if sample.Class == class && elapsed > 0 && (elapsed-horizon).Abs() <= horizon/20 && !sample.End.After(asOf) && sample.comparable() {
			selected = append(selected, sample)
		}
	}
	slices.SortFunc(selected, func(a, b WorkloadForecastSample) int { return a.Start.Compare(b.Start) })
	var points, activeSeconds, recentTimeError, candidateTimeError float64
	var previousEnd time.Time
	for i, sample := range selected {
		// Repeated observations provide no independent validation, and
		// overlapping intervals cannot use each other's later outcomes.
		if sample.Start.Before(previousEnd) {
			continue
		}
		if i+1 < len(selected) && selected[i+1].Start.Equal(sample.Start) {
			// Conflicting observations for this interval have no trustworthy
			// label. Repeated identical ones are taken once on the final copy.
			next := selected[i+1]
			if !sample.End.Equal(next.End) || sample.StartRemaining != next.StartRemaining || sample.EndRemaining != next.EndRemaining ||
				sample.BaselineRate != next.BaselineRate || !sample.DepletedAt.Equal(next.DepletedAt) {
				previousEnd = sample.End
			}
			continue
		}
		previousEnd = sample.End
		elapsed := sample.End.Sub(sample.Start)
		if activeSeconds > 0 {
			rate := points / activeSeconds // trained only through sample.Start
			result.ValidationSamples++
			result.BaselineError += sample.balanceError(sample.BaselineRate, elapsed)
			result.ForecastError += sample.balanceError(rate, elapsed)
			if !sample.DepletedAt.IsZero() {
				result.DepletionSamples++
				recentTimeError += sample.depletionError(sample.BaselineRate, elapsed)
				candidateTimeError += sample.depletionError(rate, elapsed)
			}
		}
		points += sample.StartRemaining - sample.EndRemaining
		if !sample.DepletedAt.IsZero() {
			elapsed = sample.DepletedAt.Sub(sample.Start)
		}
		activeSeconds += elapsed.Seconds()
	}
	if result.ValidationSamples == 0 {
		return result
	}
	result.BaselineError /= float64(result.ValidationSamples)
	result.ForecastError /= float64(result.ValidationSamples)
	if result.DepletionSamples > 0 {
		result.BaselineDepletionError = time.Duration(math.Round(recentTimeError / float64(result.DepletionSamples)))
		result.ForecastDepletionError = time.Duration(math.Round(candidateTimeError / float64(result.DepletionSamples)))
	}
	// Two independently scored intervals are the minimum for a repeatable
	// improvement. Use the workload rate only if one metric improves and
	// neither deteriorates beyond numerical round-off.
	if result.ValidationSamples < 2 {
		return result
	}
	result.Reason = "no_improvement"
	const epsilon = 1e-9 // percentage points
	timeImproves := result.DepletionSamples >= 2 && result.ForecastDepletionError < result.BaselineDepletionError
	if result.ForecastError <= result.BaselineError+epsilon && result.ForecastDepletionError <= result.BaselineDepletionError &&
		(result.ForecastError < result.BaselineError-epsilon || timeImproves) {
		result.RatePctPerS = points / activeSeconds
		result.Applied = true
		result.Reason = "validated_workload"
	}
	return result
}

func validWorkloadRate(rate float64) bool {
	return rate >= 0 && !math.IsNaN(rate) && !math.IsInf(rate, 0)
}

func (s WorkloadForecastSample) comparable() bool {
	if !s.Covered || s.Start.IsZero() || !validWorkloadRate(s.BaselineRate) ||
		!(s.StartRemaining > 0 && s.StartRemaining <= 100 && s.EndRemaining >= 0 && s.EndRemaining <= s.StartRemaining) {
		return false
	}
	if s.EndRemaining == 0 {
		return s.DepletedAt.After(s.Start) && !s.DepletedAt.After(s.End)
	}
	return s.DepletedAt.IsZero()
}

func (s WorkloadForecastSample) balanceError(rate float64, horizon time.Duration) float64 {
	predicted := max(0, s.StartRemaining-rate*horizon.Seconds())
	return math.Abs(predicted - s.EndRemaining)
}

func (s WorkloadForecastSample) depletionError(rate float64, horizon time.Duration) float64 {
	seconds := horizon.Seconds()
	if rate > 0 {
		seconds = min(seconds, s.StartRemaining/rate)
	}
	return math.Abs(seconds*float64(time.Second) - float64(s.DepletedAt.Sub(s.Start)))
}
