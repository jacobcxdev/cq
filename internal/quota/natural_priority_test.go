package quota

import (
	"testing"
	"time"
)

func TestNaturalSpendDeadline(t *testing.T) {
	now := time.Unix(1800000000, 0)
	weekly := now.Add(3 * 24 * time.Hour)
	short := now.Add(time.Hour)
	for _, tc := range []struct {
		name  string
		pct   int
		reset time.Time
		valid bool
	}{
		{"eligible", 60, short, true}, {"blocked", 0, short, false}, {"stale short", 60, now, false}, {"invalid", 101, short, false}, {"unknown", -1, short, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := Result{Status: StatusOK, Windows: map[WindowName]Window{Window7Day: {RemainingPct: 98, ResetAtUnix: weekly.Unix()}, Window5Hour: {RemainingPct: tc.pct, ResetAtUnix: tc.reset.Unix()}}}
			got := NaturalSpendDeadline(r, now, Window7Day, Window5Hour)
			if (tc.valid && !got.Equal(weekly)) || (!tc.valid && !got.IsZero()) {
				t.Fatalf("deadline %v", got)
			}
		})
	}
}

func TestConstrainedSpendDeadline(t *testing.T) {
	now := time.Unix(1800000000, 0)
	short := now.Add(time.Hour)
	week := now.Add(7 * time.Hour)
	// At 10 weekly points/hour and 25 short points/hour, the full five-hour
	// cycle after the short refill supports four hours of work, then one more
	// hour before the weekly refill. Anything over 50 needs this cycle.
	for _, tc := range []struct {
		name            string
		remaining, rate float64
		want            time.Time
	}{
		{"fits after short refill", 50, 25, week}, {"needs this cycle", 51, 25, short},
		{"cold start", 90, 0, week}, {"not short limited", 90, 10, week},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := ConstrainedSpendDeadline(week, tc.remaining, 10/3600.0, short, 5*time.Hour, tc.rate/3600)
			if !got.Equal(tc.want) {
				t.Fatalf("got %s want %s", got, tc.want)
			}
		})
	}
}
