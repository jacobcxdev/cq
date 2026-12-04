package codex

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/quota"
)

func TestWeeklyPlanPublicationMatchesCommittedSchedule(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "schedule.json")
	now := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	next := now.Add(5 * time.Minute)
	store := NewResetAutomationStore(fsutil.OSFileSystem{}, path)
	saved, err := store.Update(context.Background(), func(s *ResetAutomationState) error {
		s.Enabled, s.Mode, s.AutoEnrol = true, ResetAutomationAdaptive, true
		s.PlanValid, s.LastReplanAt, s.NextReplanAt = true, &now, &next
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	core, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, hash string
		rev        uint64
		want       bool
	}{
		{"matching", fmt.Sprintf("%x", sha256.Sum256(core)), saved.Revision, true},
		{"wrong_hash", "different", saved.Revision, false},
		{"wrong_revision", fmt.Sprintf("%x", sha256.Sum256(core)), saved.Revision + 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := json.Marshal([]any{map[string]any{
				"revision": tc.rev, "document_sha256": tc.hash,
				"plan": map[string]any{"as_of": now, "until": now.Add(48 * time.Hour), "revision": tc.rev, "accounts": []string{"a"}, "target_pct": 75},
			}})
			if err != nil {
				t.Fatal(err)
			}
			if err := fsutil.SecureAtomicWrite(fsutil.OSFileSystem{}, path+".weekly", data); err != nil {
				t.Fatal(err)
			}
			s, err := NewResetAutomationStore(fsutil.OSFileSystem{}, path).Load()
			if err != nil || !s.AutoEnrol {
				t.Fatalf("restart lost legacy consent: %+v, %v", s, err)
			}
			if got := s.WeeklyPlan != nil; got != tc.want {
				t.Fatalf("got published plan = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestWeeklyPlanAndHintSurviveInterruptedCommit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "schedule.json")
	fs := &resetScheduleFaultFS{}
	store := NewResetAutomationStore(fs, path)
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	next := now.Add(5 * time.Minute)
	_, err := store.Update(context.Background(), func(s *ResetAutomationState) error {
		s.Enabled, s.Mode, s.AutoEnrol, s.PlanValid = true, ResetAutomationAdaptive, true, true
		s.LastReplanAt, s.NextReplanAt = &now, &next
		s.WeeklyPlan = &quota.WeeklyPlan{AsOf: now, Until: now.Add(2 * time.Hour), Accounts: []string{"a"}, Revision: s.Revision + 1}
		s.WeeklyPlan.ScopeInputs = &quota.WeeklyScopeInputs{Actions: []quota.WeeklyCreditAction{{AccountKey: "a", CreditID: "accepted", At: next}}}
		s.DemandHint = &quota.DemandHint{Start: now, Until: next, Multiplier: 1, ReferenceRate: 6}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	injected := errors.New("core rename fault")
	fs.beforeRename = func(name string) error {
		if name == filepath.Base(path) {
			return injected
		}
		return nil
	}
	_, err = store.Update(context.Background(), func(s *ResetAutomationState) error {
		s.DemandHint.Multiplier = 2
		s.WeeklyPlan.Accounts[0] = "b"
		s.WeeklyPlan.ScopeInputs.Actions[0].CreditID = "uncommitted"
		s.WeeklyPlan.Revision = s.Revision + 1
		return nil
	})
	if !errors.Is(err, injected) {
		t.Fatalf("unexpected update result: %v", err)
	}
	s, err := NewResetAutomationStore(fsutil.OSFileSystem{}, path).Load()
	if err != nil || s.FreshWeeklyPlan(now, time.Time{}) == nil || s.WeeklyPlan.Accounts[0] != "a" || s.WeeklyPlan.ScopeInputs == nil || s.WeeklyPlan.ScopeInputs.Actions[0].CreditID != "accepted" || s.DemandHint.Multiplier != 1 || !s.AutoEnrol {
		t.Fatalf("initial decision did not survive failed commit: %+v, %v", s, err)
	}
	fs.beforeRename = nil
	_, err = store.Update(context.Background(), func(s *ResetAutomationState) error {
		s.Entries = append(s.Entries, ResetAutomationEntry{ID: "a", CreditID: "credit", AccountKey: "a", State: ResetAutomationRunning})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	s, err = store.Load()
	if err != nil || s.WeeklyPlan != nil || s.DemandHint == nil {
		t.Fatalf("claim retained obsolete decision or dropped hint: %+v, %v", s, err)
	}
}

func TestWeeklyPlanIgnoresElapsedAnnouncementInConsumerCache(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	next := now.Add(5 * time.Minute)
	s := ResetAutomationState{
		Enabled: true, Mode: ResetAutomationAdaptive, PlanValid: true, LastReplanAt: &now, NextReplanAt: &next, Revision: 4,
		WeeklyPlan: &quota.WeeklyPlan{AsOf: now, Until: next, Revision: 4, Accounts: []string{"a"}},
	}
	expired := now.Add(-time.Hour)
	if s.FreshWeeklyPlan(now, expired) == nil {
		t.Fatal("elapsed announcement hid a newly published free-refill plan")
	}
	s.WeeklyPlan.GlobalResetAt = expired
	if s.FreshWeeklyPlan(now, expired) != nil {
		t.Fatal("accepted a plan still anchored to an elapsed announcement")
	}
}
