package aggregate

import (
	"math"
	"slices"
	"testing"
	"time"
)

func TestForecastGlobalReset(t *testing.T) {
	const day = 24 * time.Hour
	now := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	var events []time.Time
	for i := 1; i <= 60; i++ {
		events = append(events, now.Add(-time.Duration(i*3-1)*day))
	}
	original := slices.Clone(events)
	p, ok := ForecastGlobalReset(events, now, day)
	if !ok || p < 0.99 || p > 1 {
		t.Fatalf("expected periodic refill, got %v %v", p, ok)
	}
	if !slices.Equal(original, events) {
		t.Fatal("changed shared observations")
	}
	noisy := append(slices.Clone(events), time.Time{}, events[2].In(time.FixedZone("other", 3600)), now.Add(day))
	slices.Reverse(noisy)
	report := CompareGlobalResetForecasts(noisy, now, day)
	if report != CompareGlobalResetForecasts(events, now, day) || report.Windows != 84 || report.Empirical != 0 || report.NoEvent != 1.0/3 || report.Constant <= 0 || report.Recency <= 0 {
		t.Fatalf("unexpected replay %+v", report)
	}
	for _, tc := range []struct {
		events []time.Time
		at     time.Time
		h      time.Duration
	}{
		{events[:5], now, day},
		{events, now.Add(30 * day), day},
		{events, now, 0},
		{events, now, -day},
		{events, time.Time{}, day},
		{events, now, time.Duration(math.MaxInt64)},
		{events, now, time.Second},
	} {
		if p, ok := ForecastGlobalReset(tc.events, tc.at, tc.h); ok || p != 0 {
			t.Fatalf("unsupported forecast accepted: %v %v", p, ok)
		}
	}
}

func TestGlobalResetSurvival(t *testing.T) {
	const day = 24 * time.Hour
	t0 := time.Unix(0, 0)
	fit := fitGlobalReset([]time.Time{t0, t0.Add(day), t0.Add(3 * day), t0.Add(7 * day)}, t0.Add(8*day), day)
	// Gaps surviving one day are two and four days. Exactly one ends in (1,2].
	if fit.empirical != 0.5 || fit.support != 2 || math.Abs(fit.constant-(1-math.Exp(-3.0/7))) > 1e-9 || fit.logNormal <= 0 || fit.logNormal >= 0.5 || fit.recency >= fit.constant {
		t.Fatalf("bad conditional probabilities %+v", fit)
	}
}

func TestForecastGlobalResetRejectsRecentRegimeChange(t *testing.T) {
	const day = 24 * time.Hour
	now := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	var events []time.Time
	// Three-day arrivals predict the older windows perfectly. A change to
	// every second day breaks that model on the recent held-out windows.
	for d := 28; d <= 180; d += 3 {
		events = append(events, now.Add(-time.Duration(d)*day))
	}
	for d := 26; d >= 0; d -= 2 {
		events = append(events, now.Add(-time.Duration(d)*day))
	}
	r := CompareGlobalResetForecasts(events, now, day)
	if r.Windows != 84 || r.Selected != "" {
		t.Fatalf("unexpected model after regime change %+v", r)
	}
}
