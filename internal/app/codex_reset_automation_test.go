package app

import (
	"context"
	"errors"
	"github.com/jacobcxdev/cq/internal/aggregate"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/history"
	codex "github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/quota"
)

func automationFixture(t *testing.T) (*CodexResetApp, *recordingResetBackend, *recordingResetUsage, *recordingResetAttempts) {
	t.Helper()
	a, b, u, p := completeResetApp(time.Date(2026, 10, 27, 18, 0, 0, 0, time.UTC))
	b.consume = codex.ConsumeResetResult{Outcome: codex.ConsumeReset, WindowsReset: 2}
	dir, fsys := resetAutomationTestDir(t)
	a.Schedule = codex.NewResetAutomationStore(fsys, filepath.Join(dir, "state", "schedule.json"))
	return a, b, u, p
}
func automationChange(t *testing.T, a *CodexResetApp, c CodexResetScheduleChange) codex.ResetAutomationState {
	t.Helper()
	p, err := a.PrepareSchedule(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	s, err := a.ApplySchedule(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	return s
}
func TestResetAutomationManualDefaultsAndRevisionFence(t *testing.T) {
	a, b, _, _ := automationFixture(t)
	at := a.now().Add(time.Hour)
	p, err := a.PrepareSchedule(context.Background(), CodexResetScheduleChange{Action: "add", Reference: "a@example.com", At: &at})
	if err != nil {
		t.Fatal(err)
	}
	if p.State.Enabled || p.State.Mode != codex.ResetAutomationFixed || len(p.State.Entries) != 1 || !p.State.Entries[0].Pinned || b.consumeCalls != 0 {
		t.Fatalf("bad preview: %+v", p.State)
	}
	if s, _ := a.Schedule.Load(); s.Revision != 0 {
		t.Fatal("preview persisted")
	}
	s, err := a.ApplySchedule(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = a.ApplySchedule(context.Background(), p); err == nil {
		t.Fatal("stale preview accepted")
	}
	s = automationChange(t, a, CodexResetScheduleChange{Action: "mode", Mode: codex.ResetAutomationAdaptive})
	if s.Mode != codex.ResetAutomationAdaptive || !s.Entries[0].At.Equal(at) {
		t.Fatal("mode moved pin")
	}
	s = automationChange(t, a, CodexResetScheduleChange{Action: "remove", EntryID: s.Entries[0].ID})
	if s.Entries[0].State != codex.ResetAutomationCancelled {
		t.Fatal("entry not cancelled")
	}
}

func TestResetAutomationRejectsPastManualTimes(t *testing.T) {
	a, backend, _, _ := automationFixture(t)
	past := a.now().Add(-time.Second)
	if _, err := a.PrepareSchedule(context.Background(), CodexResetScheduleChange{Action: "add", Reference: "a@example.com", At: &past}); err == nil {
		t.Fatal("accepted past manual addition")
	}
	future := a.now().Add(time.Hour)
	state := automationChange(t, a, CodexResetScheduleChange{Action: "add", Reference: "a@example.com", At: &future})
	if _, err := a.PrepareSchedule(context.Background(), CodexResetScheduleChange{Action: "set", EntryID: state.Entries[0].ID, At: &past}); err == nil {
		t.Fatal("accepted past manual edit")
	}
	current, err := a.Schedule.Load()
	if err != nil || current.Revision != state.Revision || !current.Entries[0].At.Equal(future) || backend.consumeCalls != 0 {
		t.Fatalf("invalid manual time changed schedule: %+v, %v", current, err)
	}
}

func TestResetAutomationDueExecutionAndCancellationMerge(t *testing.T) {
	a, b, _, attempts := automationFixture(t)
	at := a.now()
	s := automationChange(t, a, CodexResetScheduleChange{Action: "add", Reference: "a@example.com", At: &at})
	if err := a.StepSchedule(context.Background()); err != nil {
		t.Fatal(err)
	}
	if b.consumeCalls != 0 {
		t.Fatal("disabled consumed")
	}
	automationChange(t, a, CodexResetScheduleChange{Action: "enable"})
	attempts.ensureHook = func() {
		claimed, err := a.Schedule.Load()
		if err != nil || claimed.Entries[0].State != codex.ResetAutomationRunning {
			t.Error("attempt persisted before schedule claim")
		}
	}

	b.consumeHook = func() {
		running, _ := a.Schedule.Load()
		if running.Entries[0].State != codex.ResetAutomationRunning || attempts.ensureCalls == 0 {
			t.Error("POST before durable claim")
		}
		automationChange(t, a, CodexResetScheduleChange{Action: "cancel"})
	}
	if err := a.StepSchedule(context.Background()); err != nil {
		t.Fatal(err)
	}
	s, _ = a.Schedule.Load()
	if b.consumeCalls != 1 || s.Enabled || s.Entries[0].State != codex.ResetAutomationCompleted {
		t.Fatalf("bad completion: %+v calls=%d", s, b.consumeCalls)
	}
}
func TestResetAutomationFullAndExpiredNeverConsume(t *testing.T) {
	for _, expired := range []bool{false, true} {
		t.Run(map[bool]string{false: "full", true: "expired"}[expired], func(t *testing.T) {
			a, b, u, _ := automationFixture(t)
			at := a.now()
			automationChange(t, a, CodexResetScheduleChange{Action: "add", Reference: "a@example.com", At: &at})
			automationChange(t, a, CodexResetScheduleChange{Action: "enable"})
			if expired {
				a.Clock = resetTestClock{a.now().Add(25 * time.Hour)}
			} else {
				for name, w := range u.results[0].Windows {
					w.RemainingPct = 100
					u.results[0].Windows[name] = w
				}
			}
			if err := a.StepSchedule(context.Background()); err != nil {
				t.Fatal(err)
			}
			s, _ := a.Schedule.Load()
			want := codex.ResetAutomationSkipped
			if expired {
				want = codex.ResetAutomationMissed
			}
			if b.consumeCalls != 0 || s.Entries[0].State != want {
				t.Fatalf("state %+v calls %d", s, b.consumeCalls)
			}
		})
	}
}

func TestScheduledResetPreservesCreditsUntilAnnouncedRefill(t *testing.T) {
	a, backend, usage, attempts := automationFixture(t)
	ctx := context.Background()
	now := a.now()
	global := now.Add(5 * time.Hour)
	a.AnnouncedReset = func(context.Context, time.Time) time.Time { return global }
	backend.credits["account-b"] = codex.ResetCreditInventory{
		Credits: []codex.ResetCredit{resetAppCredit("credit-account-b", now.Add(time.Hour))},
	}
	automationChange(t, a, CodexResetScheduleChange{Action: "add", Reference: "a@example.com", At: &now})
	second := now.Add(time.Minute)
	automationChange(t, a, CodexResetScheduleChange{Action: "add", Reference: "b@example.com", At: &second})
	automationChange(t, a, CodexResetScheduleChange{Action: "enable"})
	a.Clock = resetTestClock{second}
	if err := a.StepSchedule(ctx); err != nil {
		t.Fatal(err)
	}
	saved, err := a.Schedule.Load()
	if err != nil || backend.consumeCalls != 1 || attempts.ensureCalls != 1 ||
		saved.Entries[0].State != codex.ResetAutomationPending || !saved.Entries[0].At.Equal(now) ||
		saved.Entries[1].State != codex.ResetAutomationCompleted {
		t.Fatalf("protected credit blocked expiring credit or was consumed: %+v, %v, consumes=%d", saved, err, backend.consumeCalls)
	}
	after := global.Add(time.Minute)
	a.Clock = resetTestClock{after}
	weekly := usage.results[0].Windows[quota.Window7Day]
	weekly.RemainingPct, weekly.ResetAtUnix = 98, global.Add(7*24*time.Hour).Unix()
	usage.results[0].Windows[quota.Window7Day] = weekly
	if err := a.StepSchedule(ctx); err != nil {
		t.Fatal(err)
	}
	if backend.consumeCalls != 1 {
		t.Fatal("overdue pin discarded new weekly allowance after announced refill")
	}
	a.Clock = resetTestClock{after.Add(5 * time.Minute)}
	weekly.RemainingPct = 0
	usage.results[0].Windows[quota.Window7Day] = weekly
	if err := a.StepSchedule(ctx); err != nil || backend.consumeCalls != 2 {
		t.Fatalf("depleted weekly allowance should release overdue credit: consumes=%d err=%v", backend.consumeCalls, err)
	}
}

func TestAdaptiveResetPreflightProtectsUsableWeeklyQuota(t *testing.T) {
	a, backend, usage, _ := automationFixture(t)
	now := a.now()
	state := automationChange(t, a, CodexResetScheduleChange{Action: "add", Reference: "a@example.com", At: &now})
	state, err := a.Schedule.Update(context.Background(), func(s *codex.ResetAutomationState) error {
		s.Enabled, s.PlanValid, s.Mode = true, true, codex.ResetAutomationAdaptive
		s.Entries[0].Pinned = false
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	window := usage.results[0].Windows[quota.Window5Hour]
	window.RemainingPct = 0
	usage.results[0].Windows[quota.Window5Hour] = window
	if err := a.executeAutomationEntry(context.Background(), state, state.Entries[0], false); err != nil {
		t.Fatal(err)
	}
	saved, err := a.Schedule.Load()
	if err != nil || backend.consumeCalls != 0 || saved.Entries[0].At != nil || saved.Entries[0].LastError != "quota_remaining" {
		t.Fatalf("adaptive preflight replaced live weekly quota: %+v, %v, consumes=%d", saved, err, backend.consumeCalls)
	}
}

func TestScheduledResetRequiresWeeklyQuota(t *testing.T) {
	for _, test := range []struct {
		name    string
		missing bool
		want    codex.ResetAutomationEntryState
	}{
		{name: "full weekly quota", want: codex.ResetAutomationSkipped},
		{name: "only five-hour quota", missing: true, want: codex.ResetAutomationBlocked},
	} {
		t.Run(test.name, func(t *testing.T) {
			a, backend, usage, _ := automationFixture(t)
			at := a.now()
			automationChange(t, a, CodexResetScheduleChange{Action: "add", Reference: "a@example.com", At: &at})
			automationChange(t, a, CodexResetScheduleChange{Action: "enable"})
			windows := usage.results[0].Windows
			weekly, short := windows[quota.Window7Day], windows[quota.Window5Hour]
			weekly.RemainingPct, short.RemainingPct = 100, 0
			windows[quota.Window7Day], windows[quota.Window5Hour] = weekly, short
			if test.missing {
				delete(windows, quota.Window7Day)
			}
			if err := a.StepSchedule(context.Background()); err != nil {
				t.Fatal(err)
			}
			saved, err := a.Schedule.Load()
			if err != nil || backend.consumeCalls != 0 || saved.Entries[0].State != test.want {
				t.Fatalf("short-window depletion: state=%+v consumes=%d err=%v", saved, backend.consumeCalls, err)
			}
		})
	}
}

func TestScheduledResetRedeemsEarlyOnlyForDepletedAdaptiveAccount(t *testing.T) {
	for _, test := range []struct {
		name      string
		change    func(*codex.ResetAutomationState, time.Time)
		positive  bool
		shortOnly bool
		other     bool
		globalIn  time.Duration
		want      bool
	}{
		{name: "queued adaptive credit", want: true},
		{name: "queued credit can wait for global refill", globalIn: 5 * time.Hour},
		{name: "queued credit expires before global refill", globalIn: 36 * time.Hour, want: true},
		{name: "past announcement has no authority", globalIn: -time.Minute, want: true},
		{name: "no advertised expiry", want: true, change: func(s *codex.ResetAutomationState, _ time.Time) { s.Entries[0].ExpiresAt = nil }},
		{name: "usable weekly balance", positive: true},
		{name: "only five-hour allowance", shortOnly: true},
		{name: "different account", other: true},
		{name: "paused", change: func(s *codex.ResetAutomationState, _ time.Time) { s.Enabled = false }},
		{name: "fixed", change: func(s *codex.ResetAutomationState, _ time.Time) { s.Mode = codex.ResetAutomationFixed }},
		{name: "pinned date", change: func(s *codex.ResetAutomationState, _ time.Time) { s.Entries[0].Pinned = true }},
		{name: "untimed credit", change: func(s *codex.ResetAutomationState, _ time.Time) { s.Entries[0].At = nil }},
		{name: "stale plan", change: func(s *codex.ResetAutomationState, now time.Time) { s.NextReplanAt = &now }},
	} {
		t.Run(test.name, func(t *testing.T) {
			a, backend, usage, _ := automationFixture(t)
			ctx := context.Background()
			now := a.now()
			if test.globalIn != 0 {
				a.AnnouncedReset = func(context.Context, time.Time) time.Time { return now.Add(test.globalIn) }
			}
			at, next := now.Add(time.Minute), now.Add(5*time.Minute)
			state := automationChange(t, a, CodexResetScheduleChange{Action: "add", Reference: "a@example.com", At: &at})
			state, err := a.Schedule.Update(ctx, func(s *codex.ResetAutomationState) error {
				s.Enabled, s.PlanValid, s.Mode = true, true, codex.ResetAutomationAdaptive
				s.LastReplanAt, s.NextReplanAt = &now, &next
				s.Entries[0].Pinned = false
				if test.change != nil {
					test.change(s, now)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if !test.positive {
				window := usage.results[0].Windows[quota.Window7Day]
				window.RemainingPct = 0
				window.RemainingPctExact = nil
				usage.results[0].Windows[quota.Window7Day] = window
			}
			if test.shortOnly {
				delete(usage.results[0].Windows, quota.Window7Day)
				window := usage.results[0].Windows[quota.Window5Hour]
				window.RemainingPct = 0
				usage.results[0].Windows[quota.Window5Hour] = window
			}
			target := state.Entries[0].AccountKey
			account := target
			if test.other {
				account = "other"
			}
			got, err := a.RedeemScheduledReset(ctx, []codex.AccountKey{account})
			if err != nil {
				t.Fatal(err)
			}
			saved, err := a.Schedule.Load()
			if err != nil {
				t.Fatal(err)
			}
			if test.want {
				if got != target || backend.consumeCalls != 1 || saved.Entries[0].State != codex.ResetAutomationCompleted || saved.PlanValid {
					t.Fatalf("early redemption = %q, consumes=%d, schedule=%+v", got, backend.consumeCalls, saved)
				}
				if entry := saved.Entries[0]; entry.Source != codex.ResetAutomationQuotaRecoverySourcePrefix+"manual" ||
					entry.At == nil || !entry.At.Equal(at) || entry.Claimed() {
					t.Fatalf("early redemption lost its trigger or planned date: %+v", entry)
				}
				again, err := a.RedeemScheduledReset(ctx, []codex.AccountKey{account})
				if err != nil || again != "" || backend.consumeCalls != 1 {
					t.Fatalf("repeated rejection consumed twice: %q, %v", again, err)
				}
			} else if got != "" || backend.consumeCalls != 0 || saved.Revision != state.Revision {
				t.Fatalf("ineligible rejection changed schedule: %q, consumes=%d, revision=%d", got, backend.consumeCalls, saved.Revision)
			}
		})
	}
}

func TestScheduledResetChoosesDepletedAccountAfterFreshUsageCheck(t *testing.T) {
	a, backend, usage, _ := automationFixture(t)
	ctx := context.Background()
	now := a.now()
	first, second, next := now.Add(time.Minute), now.Add(2*time.Minute), now.Add(5*time.Minute)
	automationChange(t, a, CodexResetScheduleChange{Action: "add", Reference: "a@example.com", At: &first})
	automationChange(t, a, CodexResetScheduleChange{Action: "add", Reference: "b@example.com", At: &second})
	if _, err := a.Schedule.Update(ctx, func(s *codex.ResetAutomationState) error {
		s.Enabled, s.PlanValid, s.Mode = true, true, codex.ResetAutomationAdaptive
		s.LastReplanAt, s.NextReplanAt = &now, &next
		s.Entries[0].Pinned, s.Entries[1].Pinned = false, false
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	window := usage.results[1].Windows[quota.Window7Day]
	window.RemainingPct = 0
	usage.results[1].Windows[quota.Window7Day] = window
	account, err := a.RedeemScheduledReset(ctx, []codex.AccountKey{"account-a", "account-b"})
	if err != nil || account != "account-b" || backend.consumeCalls != 1 {
		t.Fatalf("redeemed account=%q calls=%d err=%v, want one reset on B", account, backend.consumeCalls, err)
	}
	saved, err := a.Schedule.Load()
	if err != nil || saved.Entries[0].State != codex.ResetAutomationPending || saved.Entries[1].State != codex.ResetAutomationCompleted {
		t.Fatalf("schedule after redeeming B = %+v, err=%v", saved, err)
	}
}

func TestScheduledResetNeverReplaysClaimWithoutDurableAttempt(t *testing.T) {
	for _, test := range []struct {
		name       string
		crash      bool
		readFailed bool
	}{
		{name: "cancelled before send"},
		{name: "crashed after claim", crash: true},
		{name: "attempt lookup unavailable", readFailed: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			a, backend, usage, attempts := automationFixture(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			now := a.now()
			at, next := now.Add(4*time.Minute), now.Add(5*time.Minute)
			automationChange(t, a, CodexResetScheduleChange{Action: "add", Reference: "a@example.com", At: &at})
			if _, err := a.Schedule.Update(ctx, func(s *codex.ResetAutomationState) error {
				s.Enabled, s.PlanValid, s.Mode = true, true, codex.ResetAutomationAdaptive
				s.LastReplanAt, s.NextReplanAt = &now, &next
				s.Entries[0].Pinned = false
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			window := usage.results[0].Windows[quota.Window7Day]
			window.RemainingPct = 0
			usage.results[0].Windows[quota.Window7Day] = window
			a.ScheduleClaim = func(_ context.Context, claim func() error) error {
				if err := claim(); err != nil {
					return err
				}
				if test.crash {
					return errors.New("simulated interruption")
				}
				if test.readFailed {
					attempts.pendingErr = errors.New("attempt store unavailable")
				}
				backend.snapshotErr = context.Canceled
				cancel()
				return nil
			}
			if got, err := a.RedeemScheduledReset(ctx, []codex.AccountKey{"account-a"}); got != "" || err == nil {
				t.Fatalf("interrupted redemption = %q, %v", got, err)
			}
			if test.crash || test.readFailed {
				saved, err := a.Schedule.Load()
				if err != nil || saved.Entries[0].State != codex.ResetAutomationBlocked || !saved.Entries[0].At.Equal(at) {
					t.Fatalf("legacy worker could treat unstarted claim as a retry: %+v, %v", saved, err)
				}
			}
			a.ScheduleClaim = nil
			backend.snapshotErr = nil
			attempts.pendingErr = nil
			a.Clock = resetTestClock{now.Add(2 * time.Minute)}
			usage.results = resetAppUsage(a.now(), "a", "b", "c")
			if err := a.StepSchedule(context.Background()); err != nil {
				t.Fatal(err)
			}
			saved, err := a.Schedule.Load()
			if err != nil || backend.consumeCalls != 0 || attempts.ensureCalls != 0 ||
				saved.Entries[0].State != codex.ResetAutomationPending || !saved.Entries[0].At.Equal(at) {
				t.Fatalf("unstarted claim was replayed: state=%+v calls=%d attempts=%d err=%v", saved, backend.consumeCalls, attempts.ensureCalls, err)
			}
		})
	}
}

func TestResetAutomationExecutorLockExcludesAnotherStore(t *testing.T) {
	a, backend, _, _ := automationFixture(t)
	at := a.now()
	automationChange(t, a, CodexResetScheduleChange{Action: "add", Reference: "a@example.com", At: &at})
	automationChange(t, a, CodexResetScheduleChange{Action: "enable"})
	other := codex.NewResetAutomationStore(a.Schedule.FS, a.Schedule.Path)
	lock, err := other.AcquireExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := a.StepSchedule(context.Background()); !errors.Is(err, fsutil.ErrExclusiveLockHeld) {
		t.Fatalf("competing executor = %v", err)
	}
	if backend.consumeCalls != 0 {
		t.Fatal("competing executor consumed")
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if err := a.StepSchedule(context.Background()); err != nil {
		t.Fatal(err)
	}
	if backend.consumeCalls != 1 {
		t.Fatalf("released executor consumed %d times", backend.consumeCalls)
	}
}

func TestResetAutomationExecutorLockExcludesManualUse(t *testing.T) {
	a, backend, _, attempts := automationFixture(t)
	plan, err := a.PrepareUse(context.Background(), "a@example.com", "")
	if err != nil {
		t.Fatal(err)
	}
	other := codex.NewResetAutomationStore(a.Schedule.FS, a.Schedule.Path)
	lock, err := other.AcquireExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if _, err := a.ExecuteUse(context.Background(), plan); !errors.Is(err, fsutil.ErrExclusiveLockHeld) {
		t.Fatalf("manual use bypassed executor: %v", err)
	}
	if backend.consumeCalls != 0 || attempts.ensureCalls != 0 {
		t.Fatal("competing manual use persisted or consumed an attempt")
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := a.ExecuteUse(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	if backend.consumeCalls != 1 {
		t.Fatalf("released manual use consumed %d times", backend.consumeCalls)
	}
}

func TestResetAutomationUnknownResponseReplaysExactCreditAfterExpiry(t *testing.T) {
	a, b, u, p := automationFixture(t)
	at := a.now()
	automationChange(t, a, CodexResetScheduleChange{Action: "add", Reference: "a@example.com", At: &at})
	automationChange(t, a, CodexResetScheduleChange{Action: "enable"})
	b.consumeErr = errors.New("lost response")
	if err := a.StepSchedule(context.Background()); err == nil {
		t.Fatal("lost response hidden")
	}
	s, _ := a.Schedule.Load()
	if s.Entries[0].State != codex.ResetAutomationRetrying || len(p.pending["account-a"]) != 1 {
		t.Fatal("attempt lost")
	}
	b.consumeErr = nil
	b.consume.Outcome = codex.ConsumeAlreadyRedeemed
	b.credits["account-a"] = codex.ResetCreditInventory{}
	a.Clock = resetTestClock{a.now().Add(25 * time.Hour)}
	u.results = resetAppUsage(a.now(), "a", "b", "c")
	if err := a.StepSchedule(context.Background()); err != nil {
		t.Fatal(err)
	}
	s, _ = a.Schedule.Load()
	if s.Entries[0].State != codex.ResetAutomationCompleted || b.consumeCalls != 2 {
		t.Fatalf("retry failed %+v", s)
	}
}
func TestResetAutomationCancellationDuringPreflightWins(t *testing.T) {
	a, b, u, _ := automationFixture(t)
	at := a.now()
	automationChange(t, a, CodexResetScheduleChange{Action: "add", Reference: "a@example.com", At: &at})
	automationChange(t, a, CodexResetScheduleChange{Action: "enable"})
	a.Usage = resetAutomationUsageHook{results: u.results, hook: func() { automationChange(t, a, CodexResetScheduleChange{Action: "disable"}) }}
	if err := a.StepSchedule(context.Background()); err != nil {
		t.Fatal(err)
	}
	if b.consumeCalls != 0 {
		t.Fatal("cancelled preflight consumed")
	}
}

func TestResetAutomationManualRetryCompletesScheduledEntry(t *testing.T) {
	a, b, _, attempts := automationFixture(t)
	at := a.now()
	automationChange(t, a, CodexResetScheduleChange{Action: "add", Reference: "a@example.com", At: &at})
	automationChange(t, a, CodexResetScheduleChange{Action: "enable"})
	b.consumeErr = errors.New("lost response")
	if err := a.StepSchedule(context.Background()); err == nil {
		t.Fatal("lost response hidden")
	}
	b.consumeErr = nil
	b.consume.Outcome = codex.ConsumeAlreadyRedeemed
	b.credits["account-a"] = codex.ResetCreditInventory{}
	plan, err := a.PrepareUse(context.Background(), "a@example.com", "")
	if err != nil {
		t.Fatal(err)
	}
	attempts.removeCalls = 0
	b.consumeHook = func() { automationChange(t, a, CodexResetScheduleChange{Action: "disable"}) }
	result, err := a.ExecuteUse(context.Background(), plan)
	if err != nil || result.Outcome != codex.ConsumeAlreadyRedeemed {
		t.Fatalf("manual retry = %+v, %v", result, err)
	}
	state, err := a.Schedule.Load()
	if err != nil || state.Entries[0].State != codex.ResetAutomationCompleted || state.Entries[0].Outcome != codex.ConsumeAlreadyRedeemed || state.Entries[0].NextAttemptAt != nil || state.PlanValid || state.Enabled {
		t.Fatalf("manual outcome not merged: %+v, %v", state, err)
	}
	if len(attempts.pending["account-a"]) != 0 || attempts.removeCalls != 1 || b.consumeCalls != 2 {
		t.Fatal("manual completion did not clean exactly its resolved attempt")
	}
	if err := a.StepSchedule(context.Background()); err != nil || b.consumeCalls != 2 {
		t.Fatal("resolved manual retry consumed again")
	}
}

func TestResetAutomationClaimWithoutAttemptReplaysMissingCredit(t *testing.T) {
	for _, outcome := range []codex.ConsumeResetOutcome{codex.ConsumeAlreadyRedeemed, codex.ConsumeNoCredit} {
		t.Run(string(outcome), func(t *testing.T) {
			a, b, _, attempts := automationFixture(t)
			requests := &automationRequestBackend{recordingResetBackend: b}
			a.Backend = requests
			at := a.now()
			automationChange(t, a, CodexResetScheduleChange{Action: "add", Reference: "a@example.com", At: &at})
			automationChange(t, a, CodexResetScheduleChange{Action: "enable"})
			_, err := a.Schedule.Update(context.Background(), func(s *codex.ResetAutomationState) error {
				s.Entries[0].State = codex.ResetAutomationRetrying
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			b.credits["account-a"] = codex.ResetCreditInventory{}
			b.consume.Outcome = outcome
			if err := a.StepSchedule(context.Background()); err != nil {
				t.Fatal(err)
			}
			state, _ := a.Schedule.Load()
			want := codex.ResetAutomationCompleted
			if outcome == codex.ConsumeNoCredit {
				want = codex.ResetAutomationMissed
			}
			if state.Entries[0].State != want || state.Entries[0].Outcome != outcome || b.consumeCalls != 1 || len(attempts.pending["account-a"]) != 0 {
				t.Fatalf("claim not reconciled: %+v calls=%d", state, b.consumeCalls)
			}
			if requests.creditIDs[0] != "credit-account-a" || requests.keys[0] != codex.ResetIdempotencyKey("account-a", "credit-account-a") {
				t.Fatal("claim recovery changed credit or request key")
			}
		})
	}
}

func TestResetAutomationManualOutcomeSurvivesScheduleSaveFailure(t *testing.T) {
	a, b, _, attempts := automationFixture(t)
	at := a.now()
	automationChange(t, a, CodexResetScheduleChange{Action: "add", Reference: "a@example.com", At: &at})
	automationChange(t, a, CodexResetScheduleChange{Action: "enable"})
	plan, err := a.PrepareUse(context.Background(), "a@example.com", "")
	if err != nil {
		t.Fatal(err)
	}
	originalPath := a.Schedule.Path
	b.consumeHook = func() { a.Schedule.Path = "invalid-relative-path" }
	result, err := a.ExecuteUse(context.Background(), plan)
	if err != nil || result.Outcome != codex.ConsumeReset || len(result.Warnings) != 1 || result.Warnings[0].Code != "schedule_update_failed" {
		t.Fatalf("manual success lost: %+v, %v", result, err)
	}
	if len(attempts.pending["account-a"]) != 1 || attempts.removeCalls != 0 {
		t.Fatal("retry record removed before schedule outcome saved")
	}
	a.Schedule.Path = originalPath
	b.consumeHook = nil
	b.credits["account-a"] = codex.ResetCreditInventory{}
	b.consume.Outcome = codex.ConsumeAlreadyRedeemed
	if err := a.StepSchedule(context.Background()); err != nil {
		t.Fatal(err)
	}
	state, _ := a.Schedule.Load()
	if state.Entries[0].State != codex.ResetAutomationCompleted || len(attempts.pending["account-a"]) != 0 {
		t.Fatalf("manual success not recovered: %+v", state)
	}
}

func TestResetAutomationClaimRecoveryDoesNotReplaceUnrelatedAttempt(t *testing.T) {
	a, b, _, attempts := automationFixture(t)
	at := a.now()
	automationChange(t, a, CodexResetScheduleChange{Action: "add", Reference: "a@example.com", At: &at})
	automationChange(t, a, CodexResetScheduleChange{Action: "enable"})
	_, err := a.Schedule.Update(context.Background(), func(s *codex.ResetAutomationState) error {
		s.Entries[0].State = codex.ResetAutomationRunning
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = attempts.Ensure("account-a", "unrelated-credit", a.now())
	if err != nil {
		t.Fatal(err)
	}
	if err := a.StepSchedule(context.Background()); err == nil {
		t.Fatal("unrelated unresolved attempt ignored")
	}
	if b.consumeCalls != 0 || len(attempts.pending["account-a"]) != 1 || attempts.pending["account-a"][0].CreditID != "unrelated-credit" {
		t.Fatal("recovery replaced unrelated pending attempt")
	}
}

func TestResetAutomationAcceptDrainedWeeklyPortfolioRunsInitialReset(t *testing.T) {
	a, b, u, _ := automationFixture(t)
	for _, result := range u.results {
		delete(result.Windows, quota.Window5Hour)
		w := result.Windows[quota.Window7Day]
		w.RemainingPct = 0
		result.Windows[quota.Window7Day] = w
	}
	state := automationChange(t, a, CodexResetScheduleChange{Action: "accept", Mode: codex.ResetAutomationAdaptive})
	if !state.Enabled || b.consumeCalls != 0 {
		t.Fatal("acceptance did not leave execution to executor")
	}
	if err := a.StepSchedule(context.Background()); err != nil {
		t.Fatal(err)
	}
	state, _ = a.Schedule.Load()
	completed := 0
	for _, e := range state.Entries {
		if e.State == codex.ResetAutomationCompleted {
			completed++
		}
	}
	if b.consumeCalls != 1 || completed != 1 {
		t.Fatalf("initial due reset did not execute: %+v calls=%d", state, b.consumeCalls)
	}
}

type resetAutomationUsageHook struct {
	results []quota.Result
	hook    func()
}

func (u resetAutomationUsageHook) Fetch(context.Context, time.Time) ([]quota.Result, error) {
	u.hook()
	return u.results, nil
}

func TestResetAutomationAdaptiveFailureBlocksFollowersButNotPins(t *testing.T) {
	for _, pinned := range []bool{false, true} {
		t.Run(map[bool]string{false: "following", true: "pinned"}[pinned], func(t *testing.T) {
			a, b, u, _ := automationFixture(t)
			at := a.now()
			s := automationChange(t, a, CodexResetScheduleChange{Action: "add", Reference: "a@example.com", At: &at})
			automationChange(t, a, CodexResetScheduleChange{Action: "mode", Mode: codex.ResetAutomationAdaptive})
			if !pinned {
				automationChange(t, a, CodexResetScheduleChange{Action: "set", EntryID: s.Entries[0].ID, FollowMode: true})
				_, err := a.Schedule.Update(context.Background(), func(s *codex.ResetAutomationState) error { s.Entries[0].At = &at; return nil })
				if err != nil {
					t.Fatal(err)
				}
			}
			u.results = u.results[:1] // Missing other portfolio accounts makes adaptive forecast incomplete.
			automationChange(t, a, CodexResetScheduleChange{Action: "enable"})
			if err := a.StepSchedule(context.Background()); err != nil {
				t.Fatal(err)
			}
			state, _ := a.Schedule.Load()
			if len(state.Entries) != 1 {
				t.Fatalf("incomplete portfolio enrolled credits: %+v", state)
			}
			if pinned {
				if b.consumeCalls != 1 || state.Entries[0].State != codex.ResetAutomationCompleted {
					t.Fatalf("pin blocked by unrelated forecast: %+v", state)
				}
			} else {
				if b.consumeCalls != 0 || state.PlanValid || state.Entries[0].State != codex.ResetAutomationBlocked || !state.Entries[0].At.Equal(at) {
					t.Fatalf("stale plan executed or lost date: %+v", state)
				}
				state = automationChange(t, a, CodexResetScheduleChange{Action: "mode", Mode: codex.ResetAutomationFixed})
				if state.Entries[0].At != nil || state.Entries[0].LastError != "time_required" {
					t.Fatal("stale date resurrected in fixed mode")
				}
			}
		})
	}
}
func TestResetAutomationAdaptiveKeepsUndatedEntriesAndEnrolsNewCredits(t *testing.T) {
	a, b, u, _ := automationFixture(t)
	delete(b.credits, "account-b")
	delete(b.credits, "account-c")
	at := a.now()
	s := automationChange(t, a, CodexResetScheduleChange{Action: "add", Reference: "a@example.com", At: &at})
	automationChange(t, a, CodexResetScheduleChange{Action: "mode", Mode: codex.ResetAutomationAdaptive})
	automationChange(t, a, CodexResetScheduleChange{Action: "set", EntryID: s.Entries[0].ID, FollowMode: true})
	for _, result := range u.results {
		for name, w := range result.Windows {
			w.RemainingPct = 100
			result.Windows[name] = w
		}
	}
	state := automationChange(t, a, CodexResetScheduleChange{Action: "enable"})
	if !state.PlanValid || state.Entries[0].At != nil || state.Entries[0].LastError != "not_yet_useful" {
		t.Fatalf("unused authorisation lost %+v", state)
	}
	if err := a.StepSchedule(context.Background()); err != nil {
		t.Fatal(err)
	}
	if b.consumeCalls != 0 {
		t.Fatal("full adaptive entry consumed")
	}
	a.Clock = resetTestClock{a.now().Add(6 * time.Minute)}
	u.results = resetAppUsage(a.now(), "a", "b", "c")
	weekly := u.results[0].Windows[quota.Window7Day]
	weekly.RemainingPct = 1
	u.results[0].Windows[quota.Window7Day] = weekly
	inventory := b.credits["account-a"]
	inventory.Credits = append(inventory.Credits, resetAppCredit("new-credit", a.now().Add(24*time.Hour)))
	b.credits["account-a"] = inventory
	if err := a.StepSchedule(context.Background()); err != nil {
		t.Fatal(err)
	}
	state, _ = a.Schedule.Load()
	if len(state.Entries) != 2 || state.Entries[0].CreditID != "credit-account-a" || state.Entries[0].At == nil ||
		state.Entries[1].CreditID != "new-credit" || state.Entries[1].Source != "adaptive" || state.Entries[1].Pinned {
		t.Fatalf("reconsideration failed %+v", state)
	}
}

func TestAdaptiveResetPersistsJointDatesAndPace(t *testing.T) {
	a, backend, usage, _ := automationFixture(t)
	now := a.now()
	backend.snapshot.Accounts = backend.snapshot.Accounts[:1]
	usage.results = usage.results[:1]
	usage.results[0].Windows = map[quota.WindowName]quota.Window{
		quota.Window7Day: {RemainingPct: 50, ResetAtUnix: now.Add(8 * time.Hour).Unix()},
	}
	rate := 50 / time.Hour.Seconds()
	a.History = &recordingResetHistory{estimates: history.RateEstimates{
		history.BurnRateKey{ProviderID: "codex", AccountKey: "acct-a", Window: "7d"}: {RecentRatePctPerS: &rate},
	}}
	inventory := backend.credits["account-a"]
	inventory.Credits = append(inventory.Credits, resetAppCredit("pinned", now.Add(12*time.Hour)))
	backend.credits["account-a"] = inventory
	pin := now.Add(5 * time.Hour)
	automationChange(t, a, CodexResetScheduleChange{Action: "add", Reference: "a@example.com", CreditID: "pinned", At: &pin})
	automationChange(t, a, CodexResetScheduleChange{Action: "mode", Mode: codex.ResetAutomationAdaptive})
	automationChange(t, a, CodexResetScheduleChange{Action: "enable"})
	state, err := a.Schedule.Load()
	if err != nil || !state.PlanValid || len(state.Entries) != 2 || backend.consumeCalls != 0 {
		t.Fatalf("invalid saved plan: %+v, %v", state, err)
	}
	first := now.Add(time.Hour)
	if !state.Entries[0].At.Equal(pin) || state.Entries[1].At.Round(time.Second) != first {
		t.Fatalf("invalid reset order: %+v", state.Entries)
	}
	if pace := state.NextPace; pace == nil || pace.Percent != 50 || pace.From.Round(time.Second) != first || !pace.Until.Equal(pin) {
		t.Fatalf("missing saved pace to the next refill: %+v", pace)
	}
}

func TestAdaptiveResetRechecksPaceAfterRedemption(t *testing.T) {
	a, backend, usage, _ := automationFixture(t)
	now := a.now()
	natural := now.Add(7 * time.Hour)
	backend.snapshot.Accounts = backend.snapshot.Accounts[:1]
	usage.results = usage.results[:1]
	windows := map[quota.WindowName]quota.Window{
		quota.Window7Day: {RemainingPct: 40, ResetAtUnix: natural.Unix()},
	}
	usage.results[0].Windows = windows
	rate := 40 / time.Hour.Seconds()
	a.History = &recordingResetHistory{estimates: history.RateEstimates{
		history.BurnRateKey{ProviderID: "codex", AccountKey: "acct-a", Window: "7d"}: {RecentRatePctPerS: &rate},
	}}
	backend.credits["account-a"] = codex.ResetCreditInventory{Credits: []codex.ResetCredit{
		resetAppCredit("first", now.Add(6*time.Hour)),
		resetAppCredit("second", now.Add(12*time.Hour)),
	}}
	automationChange(t, a, CodexResetScheduleChange{Action: "mode", Mode: codex.ResetAutomationAdaptive})
	initial := automationChange(t, a, CodexResetScheduleChange{Action: "enable"})
	first := now.Add(time.Hour)
	// At 40 points/hour, the first and second allowances drain at
	// +1h and +3h30m. Only the last redemption sets the next free refill.
	second := first.Add(150 * time.Minute)
	if pace := initial.NextPace; pace == nil || !pace.From.Equal(second) || !pace.Until.Equal(second.Add(7*24*time.Hour)) {
		t.Fatalf("initial pace = %+v, want from %v to its next weekly refill", pace, second)
	}
	if entry := initial.Entries[0]; entry.CreditID != "first" || entry.At == nil || entry.At.Round(time.Second) != first {
		t.Fatalf("expected the earlier-expiring credit at first depletion: %+v", initial.Entries)
	}
	a.Clock = resetTestClock{first}
	windows[quota.Window7Day] = quota.Window{RemainingPct: 0, ResetAtUnix: natural.Unix()}
	backend.consumeHook = func() {
		windows[quota.Window7Day] = quota.Window{RemainingPct: 100, ResetAtUnix: first.Add(7*24*time.Hour + time.Second).Unix()}
		rate = 20 / time.Hour.Seconds()
	}
	for range 2 {
		if err := a.StepSchedule(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	state, err := a.Schedule.Load()
	if err != nil || !state.PlanValid || backend.consumeCalls != 1 {
		t.Fatalf("expected a fresh plan after one redemption: %+v, %v", state, err)
	}
	// The new observation halves the burn, delaying second depletion to
	// five hours after the first. Its post-credit refill moves with it.
	second = first.Add(5 * time.Hour)
	if pace := state.NextPace; pace == nil || !pace.From.Equal(second) || !pace.Until.Equal(second.Add(7*24*time.Hour)) {
		t.Fatalf("refreshed pace = %+v, want from %v to its next weekly refill", pace, second)
	}
}

func TestResetAutomationLegacyAdaptiveRequiresFreshConsentForNewCredits(t *testing.T) {
	a, backend, usage, _ := automationFixture(t)
	now := a.now()
	inventory := backend.credits["account-a"]
	inventory.Credits = append(inventory.Credits, resetAppCredit("new-credit", now.Add(time.Hour)))
	backend.credits["account-a"] = inventory
	for _, result := range usage.results {
		for name, window := range result.Windows {
			window.RemainingPct = 100
			result.Windows[name] = window
		}
	}
	ctx := context.Background()
	if _, err := a.Schedule.Update(ctx, func(state *codex.ResetAutomationState) error {
		state.Enabled, state.Mode = true, codex.ResetAutomationAdaptive
		state.Entries = []codex.ResetAutomationEntry{{
			ID: "approved", AccountKey: "account-a", AccountID: "acct-a", Email: "a@example.com",
			CreditID: "credit-account-a", State: codex.ResetAutomationPending,
		}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := a.StepSchedule(ctx); err != nil {
		t.Fatal(err)
	}
	state, err := a.Schedule.Load()
	if err != nil || !state.PlanValid || state.AutoEnrol || len(state.Entries) != 1 || backend.consumeCalls != 0 {
		t.Fatalf("legacy adaptive schedule changed scope: %+v, %v", state, err)
	}
	plan, err := a.PrepareSchedule(ctx, CodexResetScheduleChange{Action: "mode", Mode: codex.ResetAutomationAdaptive})
	if err != nil || !plan.ConfirmationRequired || !plan.State.AutoEnrol || len(plan.State.Entries) <= 1 {
		t.Fatalf("expected preview to request expanded authority: %+v, %v", plan, err)
	}
	state, err = a.Schedule.Load()
	if err != nil || state.AutoEnrol || len(state.Entries) != 1 {
		t.Fatalf("preview changed scope: %+v, %v", state, err)
	}
	state, err = a.ApplySchedule(ctx, plan)
	if err != nil || !state.AutoEnrol || len(state.Entries) <= 1 || backend.consumeCalls != 0 {
		t.Fatalf("confirmation did not grant auto-enrolment: %+v, %v", state, err)
	}
}

func TestResetAutomationDiscoversCreditsWithNoPendingEntries(t *testing.T) {
	for _, mode := range []codex.ResetAutomationMode{codex.ResetAutomationAdaptive, codex.ResetAutomationFixed} {
		t.Run(string(mode), func(t *testing.T) {
			a, backend, usage, attempts := automationFixture(t)
			now := a.now()
			expiry := now.Add(time.Hour)
			backend.credits["account-a"] = codex.ResetCreditInventory{Credits: []codex.ResetCredit{
				resetAppCredit("new-credit", expiry),
				resetAppCredit("removed-credit", expiry),
				resetAppCredit("expired-credit", now),
			}}
			// Credit on account-b must wait for an unresolved manual reset.
			if _, err := attempts.Ensure("account-b", "uncertain-credit", now); err != nil {
				t.Fatal(err)
			}
			unsupported := resetAppCredit("unsupported-credit", expiry)
			unsupported.ResetType = "other"
			backend.credits["account-c"] = codex.ResetCreditInventory{Credits: []codex.ResetCredit{unsupported}}
			for _, result := range usage.results {
				for name, window := range result.Windows {
					window.RemainingPct = 100
					result.Windows[name] = window
				}
			}
			_, err := a.Schedule.Update(context.Background(), func(state *codex.ResetAutomationState) error {
				state.Enabled, state.Mode = true, mode
				state.AutoEnrol = mode == codex.ResetAutomationAdaptive
				state.Entries = []codex.ResetAutomationEntry{{
					ID: "removed", AccountKey: "account-a", CreditID: "removed-credit",
					State: codex.ResetAutomationCancelled, ExpiresAt: &expiry,
				}}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := a.StepSchedule(context.Background()); err != nil {
				t.Fatal(err)
			}
			state, err := a.Schedule.Load()
			if err != nil || backend.consumeCalls != 0 || state.Entries[0].State != codex.ResetAutomationCancelled {
				t.Fatalf("invalid idle schedule %+v, %v", state, err)
			}
			if mode == codex.ResetAutomationFixed {
				if len(state.Entries) != 1 {
					t.Fatalf("fixed schedule enrolled credits %+v", state)
				}
				return
			}
			if !state.PlanValid || len(state.Entries) != 2 || state.Entries[1].CreditID != "new-credit" || state.Entries[1].At != nil {
				t.Fatalf("adaptive schedule failed to track only the eligible credit %+v", state)
			}
			entryID := state.Entries[1].ID
			a.Clock = resetTestClock{now.Add(6 * time.Minute)}
			for _, result := range usage.results {
				for name, window := range result.Windows {
					window.RemainingPct = 0
					result.Windows[name] = window
				}
			}
			if err := a.StepSchedule(context.Background()); err != nil {
				t.Fatal(err)
			}
			state, err = a.Schedule.Load()
			if err != nil || backend.consumeCalls != 1 || len(state.Entries) != 2 || state.Entry(entryID).State != codex.ResetAutomationCompleted {
				t.Fatalf("new credit failed to execute through the existing entry %+v, %v", state, err)
			}
		})
	}
}
func TestResetAutomationAttemptSurvivesClaimSaveGap(t *testing.T) {
	a, b, u, p := automationFixture(t)
	at := a.now()
	automationChange(t, a, CodexResetScheduleChange{Action: "add", Reference: "a@example.com", At: &at})
	automationChange(t, a, CodexResetScheduleChange{Action: "enable"})
	// A durable attempt exists, but the process died before its schedule claim saved.
	_, err := p.Ensure("account-a", "credit-account-a", a.now())
	if err != nil {
		t.Fatal(err)
	}
	a.Clock = resetTestClock{a.now().Add(25 * time.Hour)}
	u.results = resetAppUsage(a.now(), "a", "b", "c")
	b.credits["account-a"] = codex.ResetCreditInventory{}
	b.consume.Outcome = codex.ConsumeAlreadyRedeemed
	if err := a.StepSchedule(context.Background()); err != nil {
		t.Fatal(err)
	}
	state, _ := a.Schedule.Load()
	if b.consumeCalls != 1 || state.Entries[0].State != codex.ResetAutomationCompleted {
		t.Fatalf("durable attempt discarded %+v", state)
	}
}
func TestResetAutomationAcceptReplacementPreservesDisabledMode(t *testing.T) {
	a, b, _, _ := automationFixture(t)
	state := automationChange(t, a, CodexResetScheduleChange{Action: "accept"})
	if !state.Enabled || state.Mode != codex.ResetAutomationFixed || b.consumeCalls != 0 {
		t.Fatal("acceptance defaults wrong")
	}
	if _, err := a.PrepareSchedule(context.Background(), CodexResetScheduleChange{Action: "accept"}); err == nil {
		t.Fatal("replaced without flag")
	}
	automationChange(t, a, CodexResetScheduleChange{Action: "disable"})
	automationChange(t, a, CodexResetScheduleChange{Action: "mode", Mode: codex.ResetAutomationAdaptive})
	state = automationChange(t, a, CodexResetScheduleChange{Action: "accept", Replace: true})
	if state.Enabled || state.Mode != codex.ResetAutomationAdaptive {
		t.Fatal("replacement changed enabled or mode")
	}
	cancelled := 0
	for _, entry := range state.Entries {
		if entry.State == codex.ResetAutomationCancelled {
			cancelled++
		}
	}
	if cancelled == 0 || b.consumeCalls != 0 {
		t.Fatal("replacement lost history or consumed")
	}
}

func TestResetAutomationRestartAfterResultSaveFailureReusesDurableRequest(t *testing.T) {
	a, b, u, _ := automationFixture(t)
	requests := &automationRequestBackend{recordingResetBackend: b}
	a.Backend = requests
	cacheRoot := filepath.Join(filepath.Dir(filepath.Dir(a.Schedule.Path)), "cache")
	attempts, err := codex.NewResetAttemptStore(a.Schedule.FS, cacheRoot)
	if err != nil {
		t.Fatal(err)
	}
	a.Attempts = attempts
	at := a.now()
	automationChange(t, a, CodexResetScheduleChange{Action: "add", Reference: "a@example.com", At: &at})
	automationChange(t, a, CodexResetScheduleChange{Action: "enable"})
	originalPath := a.Schedule.Path
	// The POST succeeds, but the result cannot be saved. Keep its retry record.
	b.consumeHook = func() { a.Schedule.Path = "relative-invalid-path" }
	if err := a.StepSchedule(context.Background()); err == nil {
		t.Fatal("result-save failure hidden")
	}
	a.Schedule = codex.NewResetAutomationStore(a.Schedule.FS, originalPath)
	state, err := a.Schedule.Load()
	if err != nil || state.Entries[0].State != codex.ResetAutomationRunning {
		t.Fatalf("durable claim lost %+v %v", state, err)
	}
	a.Attempts, err = codex.NewResetAttemptStore(a.Schedule.FS, cacheRoot)
	if err != nil {
		t.Fatal(err)
	}
	pending, err := a.Attempts.Pending("account-a")
	if err != nil || len(pending) != 1 {
		t.Fatal("attempt removed before result saved")
	}
	b.consumeHook = nil
	b.consume.Outcome = codex.ConsumeAlreadyRedeemed
	b.credits["account-a"] = codex.ResetCreditInventory{}
	a.Clock = resetTestClock{a.now().Add(25 * time.Hour)}
	u.results = resetAppUsage(a.now(), "a", "b", "c")
	if err := a.StepSchedule(context.Background()); err != nil {
		t.Fatal(err)
	}
	state, _ = a.Schedule.Load()
	if state.Entries[0].State != codex.ResetAutomationCompleted || len(requests.keys) != 2 || requests.keys[0] != requests.keys[1] || requests.creditIDs[0] != requests.creditIDs[1] {
		t.Fatalf("restart changed request: %+v %v %v", state, requests.keys, requests.creditIDs)
	}
	pending, err = a.Attempts.Pending("account-a")
	if err != nil || len(pending) != 0 {
		t.Fatal("completed attempt not cleaned")
	}
}

type automationRequestBackend struct {
	*recordingResetBackend
	keys, creditIDs []string
}

func (b *automationRequestBackend) Consume(ctx context.Context, account codex.ResetAccount, creditID, key string) (codex.ConsumeResetResult, error) {
	b.keys = append(b.keys, key)
	b.creditIDs = append(b.creditIDs, creditID)
	return b.recordingResetBackend.Consume(ctx, account, creditID, key)
}

func TestResetAutomationAdaptiveDueNowUsesClockAfterFreshPlan(t *testing.T) {
	a, b, u, _ := automationFixture(t)
	for _, result := range u.results {
		for name, w := range result.Windows {
			w.RemainingPct = 0
			result.Windows[name] = w
		}
	}
	at := a.now()
	state := automationChange(t, a, CodexResetScheduleChange{Action: "add", Reference: "a@example.com", At: &at})
	automationChange(t, a, CodexResetScheduleChange{Action: "mode", Mode: codex.ResetAutomationAdaptive})
	automationChange(t, a, CodexResetScheduleChange{Action: "set", EntryID: state.Entries[0].ID, FollowMode: true})
	automationChange(t, a, CodexResetScheduleChange{Action: "enable"})
	a.Clock = &automationAdvancingClock{at: a.now()}
	if err := a.StepSchedule(context.Background()); err != nil {
		t.Fatal(err)
	}
	if b.consumeCalls != 1 {
		t.Fatal("fresh due-now date was deferred behind the pre-fetch clock")
	}
}

type automationAdvancingClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *automationAdvancingClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(time.Second)
	return c.at
}

func TestWeeklyPlanDriftUsesPriorTrajectoryAndMatchingEpoch(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	epoch := now.Add(48 * time.Hour)
	previous := &quota.WeeklyPlan{AsOf: now.Add(-time.Hour), Until: epoch, Accounts: []string{"a"}, ResetAt: map[string]time.Time{"a": epoch}, Expected: map[string][]quota.WeeklyBalancePoint{"a": {{At: now.Add(-time.Hour), Remaining: 20}, {At: now.Add(time.Hour), Remaining: 10}}}}
	input := aggregate.ResetScheduleInput{Now: now, Accounts: []aggregate.ResetScheduleAccountInput{{Key: "a", Multiplier: 2, Windows: map[quota.WindowName]aggregate.ResetScheduleWindowInput{quota.Window7Day: {ResetAt: epoch, RemainingPct: 18}}}}}
	if d := previous.DriftAt(input.Now, input.GlobalResetAt, input.Accounts); d == nil || *d != 3 {
		t.Fatalf("want +3 using pre-replan trajectory, got %v", d)
	}
	w := input.Accounts[0].Windows[quota.Window7Day]
	w.ResetAt = w.ResetAt.Add(7 * 24 * time.Hour)
	input.Accounts[0].Windows[quota.Window7Day] = w
	if d := previous.DriftAt(input.Now, input.GlobalResetAt, input.Accounts); d != nil {
		t.Fatalf("stale epoch yielded drift %d", *d)
	}
}
