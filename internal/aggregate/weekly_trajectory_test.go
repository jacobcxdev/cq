package aggregate

import (
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/quota"
)

func TestWeeklyTrajectoryKeepsOnlyChangesInEachAccountsBurn(t *testing.T) {
	now := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	mid, end := now.Add(30*time.Minute), now.Add(time.Hour)
	input := ResetScheduleInput{Now: now, AdaptivePace: true,
		Workloads:    []ResetWorkload{{EligibleAccounts: []string{"active"}, BurnUnitsPerS: 6.0 / 3600}},
		DemandPhases: []ResetDemandPhase{{From: mid, Rate: 12.0 / 3600}},
		Accounts:     []ResetScheduleAccountInput{workloadTestAccount("active", 60, end)},
	}
	for i := 1; i <= 40; i++ {
		a := workloadTestAccount(fmt.Sprintf("idle-%02d", i), 100, end)
		// Another account's short-window refill is not a weekly balance change.
		a.Windows[quota.Window5Hour] = resetTestWindow(95, now.Add(time.Duration(i)*time.Minute), 5*time.Hour, 0)
		input.Accounts = append(input.Accounts, a)
	}
	state, blockers := normaliseResetScheduleInput(input)
	if len(blockers) != 0 {
		t.Fatal(blockers)
	}
	p := projectFreeWeekly(state, end, 100, true)
	for key, points := range p.expected {
		want := []quota.WeeklyBalancePoint{{At: now, Remaining: 100}, {At: end, Remaining: 100}}
		if key == "active" {
			want = []quota.WeeklyBalancePoint{{At: now, Remaining: 60}, {At: mid, Remaining: 57}, {At: end, Remaining: 51}}
		}
		if len(points) != len(want) {
			t.Fatalf("%s has %d points, want %d", key, len(points), len(want))
		}
		for i := range points {
			if !points[i].At.Equal(want[i].At) || math.Abs(points[i].Remaining-want[i].Remaining) > 1e-9 {
				t.Fatalf("%s trajectory: got %+v, want %+v", key, points, want)
			}
		}
	}
	if len(p.expected) != len(input.Accounts) {
		t.Fatalf("missing account trajectories: %d/%d", len(p.expected), len(input.Accounts))
	}
}

func TestWeeklyTrajectoryBudgetKeepsProjectedBalance(t *testing.T) {
	now := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	end := now.Add(5000 * time.Second)
	input := ResetScheduleInput{Now: now, Accounts: []ResetScheduleAccountInput{workloadTestAccount("a", 100, end)}}
	for i := range 5000 {
		input.DemandPhases = append(input.DemandPhases, ResetDemandPhase{From: now.Add(time.Duration(i) * time.Second), Rate: 0.001 * float64(1+i%2)})
	}
	state, blocks := normaliseResetScheduleInput(input)
	if len(blocks) != 0 {
		t.Fatal(blocks)
	}
	p := projectFreeWeekly(state, end, 100, true)
	if p.expected != nil || math.Abs(p.remaining-92.5) > 1e-8 || !p.gapAt.IsZero() {
		t.Fatalf("too many slope changes must only discard drift history: trajectories=%d, remaining=%v, gap=%v", len(p.expected), p.remaining, p.gapAt)
	}
}
