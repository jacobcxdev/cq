package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/quota"
)

func TestLargeWeeklyTrajectoryCannotBlockSubsequentPublication(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "schedule.json")
	fs := &resetScheduleFaultFS{}
	store := NewResetAutomationStore(fs, path)
	now := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	hint := &quota.DemandHint{Start: now, Until: now.Add(time.Hour), ReferenceRate: 5, Multiplier: 2}
	points := make([]quota.WeeklyBalancePoint, 11000)
	for i := range points {
		points[i] = quota.WeeklyBalancePoint{At: now.Add(time.Duration(i) * time.Second), Remaining: float64(i % 100)}
	}
	wire, err := json.Marshal(points)
	if err != nil || len(wire) < maxWeeklyPublicationBytes/2 || len(wire) >= maxWeeklyPublicationBytes {
		t.Fatalf("invalid fixture size %d: %v", len(wire), err)
	}
	for i, n := range []int{1, 1, 2} {
		key := []string{"first", "second", "third"}[i]
		next := now.Add(5 * time.Minute)
		update := func(s *ResetAutomationState) error {
			s.Enabled, s.AutoEnrol, s.PlanValid, s.Mode = true, true, true, ResetAutomationAdaptive
			s.LastReplanAt, s.NextReplanAt = &now, &next
			s.DemandHint = hint
			s.WeeklyPlan = &quota.WeeklyPlan{AsOf: now, Until: hint.Until, Revision: s.Revision + 1, Accounts: []string{key}, PriorityAccount: key, PriorityUntil: hint.Until, CreditAccount: key, CreditID: "urgent",
				Expected: map[string][]quota.WeeklyBalancePoint{key: points},
			}
			if n > 1 {
				s.WeeklyPlan.Expected[key] = append(append([]quota.WeeklyBalancePoint{}, points...), points...)
			}
			return nil
		}
		if i == 1 {
			fail := errors.New("fault before replacing core schedule")
			fs.beforeRename = func(name string) error {
				if name == filepath.Base(path) {
					return fail
				}
				return nil
			}
			if _, err := store.Update(context.Background(), update); !errors.Is(err, fail) {
				t.Fatalf("oversize retry did not reach core commit: %v", err)
			}
			committed, err := NewResetAutomationStore(fsutil.OSFileSystem{}, path).Load()
			if err != nil || committed.FreshWeeklyPlan(now, time.Time{}) == nil || committed.WeeklyPlan.PriorityAccount != "first" || committed.DemandHint == nil || !committed.AutoEnrol {
				t.Fatalf("compacting drift evidence lost committed plan on failure: %v", err)
			}
			fs.beforeRename = nil
		}
		_, err = store.Update(context.Background(), update)
		if err != nil {
			t.Fatalf("update %d: %v", i+1, err)
		}
		s, err := store.Load()
		if err != nil || s.FreshWeeklyPlan(now, time.Time{}) == nil || s.WeeklyPlan.PriorityAccount != key || s.WeeklyPlan.CreditID != "urgent" || s.DemandHint == nil || s.DemandHint.Multiplier != 2 {
			t.Fatalf("published decision %d lost authority or workload hint", i+1)
		}
		if n == 1 && len(s.WeeklyPlan.Expected[key]) != len(points) {
			t.Fatalf("newest trajectory should fit after compacting older evidence")
		}
	}
}

func TestLargeWeeklyScopeKeepsPlanAuthorityAndHint(t *testing.T) {
	now := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	later := now.Add(time.Hour)
	keys := make([]string, 225)
	for i := range keys {
		keys[i] = fmt.Sprintf("account-%024d", i)
	}
	scope := &quota.WeeklyScopeInputs{}
	for _, key := range keys {
		scope.Workloads = append(scope.Workloads, quota.DemandHintWorkload{AccountKey: key, EligibleAccounts: keys, BurnUnitsPerS: 1})
	}
	store := NewResetAutomationStore(fsutil.OSFileSystem{}, filepath.Join(t.TempDir(), "state", "schedule.json"))
	_, err := store.Update(context.Background(), func(s *ResetAutomationState) error {
		s.Enabled, s.AutoEnrol, s.PlanValid, s.Mode = true, true, true, ResetAutomationAdaptive
		s.LastReplanAt, s.NextReplanAt = &now, &later
		s.WeeklyPlan = &quota.WeeklyPlan{AsOf: now, Until: later, Revision: s.Revision + 1, Accounts: keys, ScopeInputs: scope,
			PriorityAccount: keys[0], CreditAccount: keys[0], CreditID: "urgent", CreditAt: later}
		s.DemandHint = &quota.DemandHint{Start: now, Until: later, ReferenceRate: 5, Multiplier: 2}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	s, err := store.Load()
	if err != nil || s.FreshWeeklyPlan(now, time.Time{}) == nil || s.WeeklyPlan.ScopeInputs != nil || len(s.WeeklyPlan.Accounts) != len(keys) || s.WeeklyPlan.PriorityAccount != keys[0] || s.WeeklyPlan.CreditID != "urgent" || s.DemandHint == nil {
		t.Fatalf("sparse publication lost authority or retained oversized scope: %v", err)
	}
}
