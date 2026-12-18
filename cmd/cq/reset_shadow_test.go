package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/aggregate"
	"github.com/jacobcxdev/cq/internal/fsutil"
	codex "github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/quota"
)

func TestResetShadowObservation(t *testing.T) {
	now := time.Unix(1800000000, 0).UTC()
	const key = "private-key"
	const id = "private-credit"
	fs := fsutil.NewMemFS()
	dir := "/cache"
	w := resetShadowWorker{fs: fs, cache: dir}
	cache := codexResetAnnouncementCache{CheckedAt: now, ResetAt: now.Add(time.Hour), Executed: &codex.ExecutedGlobalReset{ID: "private-event", ReportedAt: now.Add(-time.Hour)}}
	data, err := json.Marshal(cache)
	if err != nil {
		t.Fatal(err)
	}
	if err = fsutil.SecureAtomicWrite(fs, filepath.Join(dir, "codex-reset-announcement.json"), data); err != nil {
		t.Fatal(err)
	}
	work := []aggregate.ResetWorkload{{AccountKey: key, EligibleAccounts: []string{key}, BurnUnitsPerS: 1}}
	fixed := aggregate.ResetScheduleFixedUse{AccountKey: key, CreditID: id, At: now.Add(time.Hour)}
	input := aggregate.ResetScheduleInput{Now: now, AdaptivePace: true,
		Workloads: work, DemandHint: &quota.DemandHint{Workloads: work, AccountRates: map[string]float64{key: 1}, OrdinaryAccountRates: map[string]float64{key: 1}},
		Constraints: &aggregate.ResetScheduleConstraints{AllowedCredits: []aggregate.ResetScheduleCreditRef{{AccountKey: key, CreditID: id}}, NextAccountKey: key, FixedUses: []aggregate.ResetScheduleFixedUse{fixed}},
		Accounts:    []aggregate.ResetScheduleAccountInput{{Key: key, Email: "private-email", AccountID: "private-id", Multiplier: 5, Credits: []aggregate.ResetScheduleCreditInput{{ID: id}}, Windows: map[quota.WindowName]aggregate.ResetScheduleWindowInput{quota.Window7Day: {EligibleAccounts: []string{key}, RemainingPct: 75, ResetAt: now.Add(time.Hour)}}}}}
	plan := aggregate.ResetSchedule{Complete: true, WeeklyPlan: &quota.WeeklyPlan{ObservedRate: 1}, Items: []aggregate.ResetScheduleItem{{AccountKey: key, CreditID: id, UseAt: fixed.At}}}
	if err = w.record(input, plan); err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(dir, fmt.Sprintf("codex-shadow-%03d.json", now.Unix()/3600%168))
	b, err := fsutil.ReadSecureFile(fs, name, 64<<10)
	if err != nil {
		t.Fatal(err)
	}
	var sample resetShadowRecord
	if err = json.Unmarshal(b, &sample); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(b, []byte("private")) || sample.Input.Accounts[0].Key != sample.Order[0].AccountKey || sample.Order[0].CreditID != sample.Input.Accounts[0].Credits[0].ID || sample.Evaluated {
		t.Fatal("invalid shadow aliases or unexpected evaluation")
	}
	if input.Accounts[0].Key != key || work[0].AccountKey != key || input.DemandHint.AccountRates[key] != 1 {
		t.Fatal("live inputs changed")
	}
	input.Now = now.Add(5 * time.Minute)
	if err = w.record(input, plan); err != nil {
		t.Fatal(err)
	}
	if !w.lastSaved.Equal(now) || len(w.history.ConfirmedGlobals) != 1 || !w.history.ConfirmedGlobals[0].Equal(cache.Executed.ReportedAt) {
		t.Fatal("repeated sample or incorrect confirmed event")
	}
}

func TestResetShadowDemand(t *testing.T) {
	now := time.Now()
	sample := func(key string, remaining float64, at, reset time.Time) aggregate.ResetScheduleInput {
		return aggregate.ResetScheduleInput{Now: at, Accounts: []aggregate.ResetScheduleAccountInput{{Key: key, Multiplier: 5, Windows: map[quota.WindowName]aggregate.ResetScheduleWindowInput{quota.Window7Day: {RemainingPct: remaining, ResetAt: reset}}}}}
	}
	next, reset := now.Add(5*time.Minute), now.Add(time.Hour)
	prev := sample("a", 60, now, reset)
	if f, ok := realisedDemandFactor(prev, sample("a", 30, next, reset), 1); !ok || f != .5 {
		t.Fatalf("factor %v %v", f, ok)
	}
	for _, s := range []aggregate.ResetScheduleInput{sample("a", 0, next, reset), sample("a", 70, next, reset), sample("b", 30, next, reset), sample("a", 30, next, reset.Add(time.Hour)), sample("a", 30, now, reset)} {
		if _, ok := realisedDemandFactor(prev, s, 1); ok {
			t.Fatal("incomparable or censored interval")
		}
	}
}

func TestResetShadowInvalidatesHistoryAndDeduplicatesEvents(t *testing.T) {
	now := time.Unix(1800000000, 0).UTC()
	fs := fsutil.NewMemFS()
	w := resetShadowWorker{fs: fs, cache: "/cache"}
	plan := aggregate.ResetSchedule{Complete: true, WeeklyPlan: &quota.WeeklyPlan{ObservedRate: 1}}
	observe := func(minutes int, key string, multiplier int, event string, offset int) {
		t.Helper()
		at := now.Add(time.Duration(minutes) * time.Minute)
		cached := codexResetAnnouncementCache{CheckedAt: at, Executed: &codex.ExecutedGlobalReset{ID: event, ReportedAt: now.Add(time.Duration(offset) * time.Minute)}}
		data, err := json.Marshal(cached)
		if err != nil {
			t.Fatal(err)
		}
		if err = fsutil.SecureAtomicWrite(fs, filepath.Join(w.cache, "codex-reset-announcement.json"), data); err != nil {
			t.Fatal(err)
		}
		input := aggregate.ResetScheduleInput{Now: at, Accounts: []aggregate.ResetScheduleAccountInput{{Key: key, Multiplier: multiplier, Windows: map[quota.WindowName]aggregate.ResetScheduleWindowInput{quota.Window7Day: {RemainingPct: 60, ResetAt: now.Add(2 * time.Hour)}}}}}
		if err = w.record(input, plan); err != nil {
			t.Fatal(err)
		}
	}
	observe(0, "a", 5, "one", -10)
	observe(5, "a", 5, "one", -2)
	if len(w.history.DemandFactors) != 1 || w.history.DemandFactors[0] != 0 {
		t.Fatal("idle interval lost")
	}
	observe(10, "b", 5, "two", -10)
	if len(w.history.DemandFactors) != 0 || len(w.events) != 1 {
		t.Fatal("roster or deduplication failure")
	}
	observe(15, "b", 5, "future", 120)
	observe(20, "b", 50, "three", 15)
	if len(w.history.DemandFactors) != 0 || len(w.events) != 2 {
		t.Fatal("upgrade or event chronology failure")
	}
	observe(25, "b", 50, "three", 15)
	observe(50, "b", 50, "three", 15)
	if len(w.history.DemandFactors) != 0 {
		t.Fatal("stale factors retained")
	}
}
