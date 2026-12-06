package app

import (
	"testing"
	"time"

	codex "github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/quota"
)

func TestAdaptiveScheduleReplansAtProjectedRunout(t *testing.T) {
	for _, tc := range []struct {
		name       string
		pinned     bool
		wantReplan bool
	}{
		{"projected runout before flexible credit", false, true},
		{"operator pin retains its date", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, backend, usage, _ := automationFixture(t)
			now := a.now()
			runout, creditAt := now.Add(4*time.Minute), now.Add(15*time.Minute)
			nextCheck := now.Add(5 * time.Minute)
			automationChange(t, a, CodexResetScheduleChange{Action: "add", Reference: "a@example.com", At: &creditAt})
			_, err := a.Schedule.Update(t.Context(), func(s *codex.ResetAutomationState) error {
				s.Enabled, s.PlanValid, s.Mode = true, true, codex.ResetAutomationAdaptive
				s.LastReplanAt, s.NextReplanAt = &now, &nextCheck
				s.Entries[0].Pinned = tc.pinned
				s.WeeklyPlan = &quota.WeeklyPlan{Revision: s.Revision + 1, AsOf: now, FreeGapAt: runout}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			for _, result := range usage.results {
				for name, w := range result.Windows {
					w.RemainingPct, w.RemainingPctExact = 0, nil
					result.Windows[name] = w
				}
			}
			a.Clock = resetTestClock{runout}
			if err := a.StepSchedule(t.Context()); err != nil {
				t.Fatal(err)
			}
			state, err := a.Schedule.Load()
			if err != nil {
				t.Fatal(err)
			}
			got := state.LastReplanAt.Equal(runout)
			if got != tc.wantReplan || (backend.consumeCalls == 1) != tc.wantReplan {
				t.Fatalf("replanned=%t consumes=%d, want replan and consume=%t", got, backend.consumeCalls, tc.wantReplan)
			}
		})
	}
}
