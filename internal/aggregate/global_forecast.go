package aggregate

import (
	"math"
	"slices"
	"sort"
	"time"
)

// GlobalResetForecastReport compares mean squared probability errors (Brier
// scores, lower is better) over identical completed windows. Zero windows
// means there was insufficient history to score any model.
type GlobalResetForecastReport struct {
	Windows                                          int
	NoEvent, Constant, Empirical, LogNormal, Recency float64
	Selected                                         string
	Probability                                      float64
}

// ForecastGlobalReset estimates the chance of a global refill in (now,now+horizon].
// Callers supply only canonical confirmed global event times, never grants,
// forecasts, individual account observations or future announcements.
// A usable estimate is a planning scenario only, never spendable supply.
func ForecastGlobalReset(events []time.Time, now time.Time, horizon time.Duration) (probability float64, usable bool) {
	r := CompareGlobalResetForecasts(events, now, horizon)
	return r.Probability, r.Selected != ""
}

type globalFit struct {
	constant, empirical, logNormal, recency float64
	support                                 int
}

// fitGlobalReset uses completed interarrival times. Empirical survival counts
// exactly the gaps exceeding current age. Recency discounts older intervals
// with an eight-event half-life. Unsupported tails fall back to constant rate
// for scoring, so every model sees the same validation windows.
func fitGlobalReset(events []time.Time, now time.Time, horizon time.Duration) globalFit {
	n := len(events) - 1
	age := now.Sub(events[n]).Seconds()
	h := horizon.Seconds()
	var fit globalFit
	var mean, m2, total, weighted, weight float64
	for i := 1; i <= n; i++ {
		gap := events[i].Sub(events[i-1]).Seconds()
		if gap > age {
			fit.support++
			if gap <= age+h {
				fit.empirical++
			}
		}
		total += gap
		w := math.Exp2(-float64(n-i) / 8)
		weighted += gap * w
		weight += w
		x := math.Log(gap)
		delta := x - mean
		mean += delta / float64(i)
		m2 += delta * (x - mean)
	}
	fit.constant = -math.Expm1(-h * float64(n) / total)
	fit.recency = -math.Expm1(-h * weight / weighted)
	fit.empirical /= float64(max(1, fit.support))
	if fit.support == 0 {
		fit.empirical = fit.constant
	}
	fit.logNormal = fit.empirical
	if m2 > 0 {
		scale := math.Sqrt(2 * m2 / float64(n))
		survival := func(t float64) float64 { return math.Erfc((math.Log(t) - mean) / scale) }
		if s := survival(age); s > 0 {
			fit.logNormal = 1 - survival(age+h)/s
		}
	}
	return fit
}

// CompareGlobalResetForecasts uses at most 84 non-overlapping windows ending
// at now and 128 distinct events. Each fit sees only its own prefix. Select
// on the older two thirds, then require improvement over both baselines on
// the held-out recent third before accepting any speculative signal.
func CompareGlobalResetForecasts(events []time.Time, now time.Time, horizon time.Duration) GlobalResetForecastReport {
	var r GlobalResetForecastReport
	if now.IsZero() || horizon <= 0 {
		return r
	}
	history := make([]time.Time, 0, len(events))
	for _, e := range events {
		if !e.IsZero() && !e.After(now) {
			history = append(history, e.UTC())
		}
	}
	slices.SortFunc(history, time.Time.Compare)
	history = slices.Compact(history)
	history = history[max(0, len(history)-128):]
	const minGaps = 8
	if len(history) <= minGaps {
		return r
	}
	windows := int(min(84, now.Sub(history[minGaps])/horizon))
	if windows <= 0 {
		return r
	}
	r.Windows = windows
	const (
		none = iota
		constant
		empirical
		logNormal
		recency
		models
	)
	var training, validation [models]float64
	for i := windows; i > 0; i-- {
		start := now.Add(-time.Duration(i) * horizon)
		n := sort.Search(len(history), func(j int) bool { return history[j].After(start) })
		fit := fitGlobalReset(history[:n], start, horizon)
		hit := 0.0
		if n < len(history) && !history[n].After(start.Add(horizon)) {
			hit = 1
		}
		scores := &training
		if i <= windows/3 {
			scores = &validation
		}
		for j, p := range [models]float64{0, fit.constant, fit.empirical, fit.logNormal, fit.recency} {
			scores[j] += (p - hit) * (p - hit)
		}
	}
	avg := func(j int) float64 { return (training[j] + validation[j]) / float64(windows) }
	r.NoEvent, r.Constant, r.Empirical, r.LogNormal, r.Recency = avg(none), avg(constant), avg(empirical), avg(logNormal), avg(recency)
	fit := fitGlobalReset(history, now, horizon)
	// Require at least ten held-out windows, observed hits in both samples
	// and enough intervals surviving today's age to avoid extrapolating.
	if windows < 30 || fit.support < minGaps {
		return r
	}
	best := empirical
	for j := logNormal; j < models; j++ {
		if training[j] < training[best] {
			best = j
		}
	}
	for _, scores := range [][models]float64{training, validation} {
		if scores[best] >= min(scores[none], scores[constant]) {
			return r
		}
	}
	r.Selected = [models]string{"", "", "empirical", "lognormal", "recency"}[best]
	r.Probability = [models]float64{0, 0, fit.empirical, fit.logNormal, fit.recency}[best]
	return r
}
