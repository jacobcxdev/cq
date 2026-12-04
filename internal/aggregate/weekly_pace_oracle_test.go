package aggregate

import (
	"math"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/quota"
)

// Exhaustively try whole percentages against integer balances and available
// hours. A strict inequality leaves time to claim before the free refill or
// expiry. This oracle uses neither the event simulator nor the flow solver.
func TestWeeklyPaceMatchesEnumeratedPreAndPostRefillOptions(t *testing.T) {
	now := time.Unix(1_000_000, 0).UTC()
	const refillHour = 4
	refill := now.Add(refillHour * time.Hour)
	minimum := func(points, work int) int {
		for pct := 1; pct <= 2001; pct++ {
			if work*pct > 100*points {
				return pct
			}
		}
		t.Fatal("test grid exceeds enumeration range")
		return 0
	}
	for _, points := range []int{10, 25, 60} {
		for _, before := range []int{5, 12, 30} {
			for _, after := range []int{8, 30, 60} {
				for _, expiryHour := range []int{2, 4, 6} {
					expiry := now.Add(time.Duration(expiryHour) * time.Hour)
					a := workloadTestAccount("a", float64(points), refill)
					w := a.Windows[quota.Window7Day]
					w.BurnPctPerS = float64(before) / time.Hour.Seconds()
					a.Windows[quota.Window7Day] = w
					a.Credits = []ResetScheduleCreditInput{{ID: "grant", Supported: true, ExpiresAt: &expiry}}
					input := ResetScheduleInput{Now: now, AdaptivePace: true, Accounts: []ResetScheduleAccountInput{a}, DemandPhases: []ResetDemandPhase{{From: refill, Rate: float64(after) / time.Hour.Seconds()}}}
					state, blocks := normaliseResetScheduleInput(input)
					if len(blocks) > 0 {
						t.Fatal(blocks)
					}
					candidate := minimum(points, before*min(expiryHour, refillHour))
					wantPct := max(100, candidate)
					by := now.Add(time.Duration(min(expiryHour, refillHour)) * time.Hour)
					if expiryHour > refillHour {
						later := minimum(100, after*(expiryHour-refillHour))
						if later <= 100 || later <= candidate {
							by = time.Time{}
							wantPct = 0
						}
					}
					_, gotBy, pct, _ := weeklyDeadlineAdvice(state)
					if pct != wantPct || !gotBy.Equal(by) {
						t.Errorf("points=%d before=%d/h after=%d/h expiry=+%dh: got %d%% until %v, want %d%% until %v", points, before, after, expiryHour, pct, gotBy, wantPct, by)
					}
				}
			}
		}
	}
}

func TestWeeklySearchReportsBoundedClockAsInexact(t *testing.T) {
	now := time.Unix(1_000_000, 0).UTC()
	for _, seconds := range []int{12, 10001} {
		s := simulationState{now: now, horizon: now.Add(time.Duration(seconds) * time.Second), accounts: map[string]simulationAccount{
			"a": {key: "a", multiplier: 1, windows: map[quota.WindowName]simulationWindow{quota.Window7Day: {remaining: 100, resetAt: now.Add(time.Second), period: time.Second}}},
		}}
		best, exact, feasible := searchResetSchedule(s)
		if !feasible {
			t.Fatal("idle account should be feasible")
		}
		// Exactly one possible path: a full, unused allowance is discarded
		// on every clock tick through the inclusive horizon.
		wantDiscard := 0.0
		for tick := 1; tick <= seconds; tick++ {
			wantDiscard += 100
		}
		if seconds == 12 && (!exact || best.state.objective.WeightedDiscardedPct != wantDiscard) {
			t.Fatalf("small exhaustive path discard=%v exact=%v want %g", best.state.objective.WeightedDiscardedPct, exact, wantDiscard)
		}
		if seconds == 10001 && exact {
			t.Fatalf("bounded search returned exact with %g of %g discarded points accounted", best.state.objective.WeightedDiscardedPct, wantDiscard)
		}
	}
}

func TestWeeklySearchMatchesExhaustiveCreditChoices(t *testing.T) {
	now := time.Unix(1_000_000, 0).UTC()
	const refillHour, horizon = 4, 10
	for _, balance := range []int{20, 40, 80} {
		for _, expiryHour := range []int{3, 6, 9} {
			for _, laterRate := range []int{0, 20} {
				expiry := now.Add(time.Duration(expiryHour) * time.Hour)
				refill := now.Add(refillHour * time.Hour)
				a := scheduleTestAccount(now, "a", 1, float64(balance), 20/time.Hour.Seconds(), ResetScheduleCreditInput{ID: "grant", ExpiresAt: &expiry, Supported: true})
				delete(a.Windows, quota.Window5Hour)
				a.Windows[quota.Window7Day] = resetTestWindow(float64(balance), refill, 7*24*time.Hour, 20/time.Hour.Seconds())
				state, blocks := normaliseResetScheduleInput(ResetScheduleInput{Now: now, AdaptivePace: true, Accounts: []ResetScheduleAccountInput{a}, DemandPhases: []ResetDemandPhase{{From: refill, Rate: float64(laterRate) / time.Hour.Seconds()}}})
				if len(blocks) > 0 {
					t.Fatal(blocks)
				}
				state.horizon = now.Add(horizon * time.Hour)
				// Compare the credit paths at identical demand. The separate pace
				// oracle exercises the free-rate adjustment on these boundaries.
				state.paceUntil, state.pacePercent = state.horizon, 100
				// All depletion/refill instants on this grid are whole hours. Try
				// preserving the credit and every legal redemption hour. A claim
				// before hour four moves the natural refill outside this horizon.
				bestUnmet := horizon * 100
				for use := -1; use < expiryHour; use++ {
					left, unmet, valid := balance, 0, true
					for h := 0; h < horizon; h++ {
						if h == refillHour && (use < 0 || use >= h) {
							left = 100
						}
						if h == use {
							if left != 0 {
								valid = false
								break
							}
							left = 100
						}
						work := 20
						if h >= refillHour {
							work = laterRate
						}
						served := min(left, work)
						left -= served
						unmet += work - served
					}
					if valid {
						bestUnmet = min(bestUnmet, unmet)
					}
				}
				best, exact, ok := searchResetSchedule(state)
				if !ok || !exact || math.Abs(best.state.objective.UnmetDemandPctSeconds-float64(bestUnmet)) > 1e-6 {
					t.Errorf("balance=%d expiry=+%dh later=%d/h: feasible=%v exact=%v unmet=%g, exhaustive=%d", balance, expiryHour, laterRate, ok, exact, best.state.objective.UnmetDemandPctSeconds, bestUnmet)
				}
			}
		}
	}
}
