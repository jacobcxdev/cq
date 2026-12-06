package proxy

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	codex "github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/quota"
)

func TestCodexScheduledQuotaWaitRequiresConfirmedWeeklyRefill(t *testing.T) {
	for _, which := range []string{"restored", "cancelled", "short only", "other account", "far away", "disabled", "shared preview", "stale shared", "announced refill", "in progress", "short still blocked", "no recovery", "due runout", "unconfirmed runout", "stale runout", "pinned runout"} {
		t.Run(which, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				now := time.Now()
				ledger := NewCodexCapacityLedger(time.Now, time.Hour)
				name := quota.Window7Day
				if which == "short only" {
					name = quota.Window5Hour
				}
				ledger.ObserveLivePositiveQuotaSnapshot(ledger.NewObservationStream(), "allowed", resetTestSnapshot(now, name, 0))
				if which == "short still blocked" {
					ledger.ObserveLivePositiveQuotaSnapshot(ledger.NewObservationStream(), "allowed", resetTestSnapshot(now, quota.Window5Hour, 0))
				}
				at := now.Add(10 * time.Minute)
				if which == "far away" {
					at = now.Add(30 * time.Minute)
				}
				cardAccount := codex.AccountKey("allowed")
				if which == "other account" {
					cardAccount = "outside"
				}
				state := codex.ResetAutomationState{
					Enabled: which != "disabled", Mode: codex.ResetAutomationFixed,
					Entries: []codex.ResetAutomationEntry{{AccountKey: cardAccount, CreditID: "card", Pinned: true, At: &at, State: codex.ResetAutomationPending}},
				}
				switch which {
				case "shared preview", "stale shared":
					state.PlanValid = true
					state.SharedPlan = &quota.SharedResetPlanStatus{Revision: 1, Preview: which == "shared preview", AsOf: now, ExpiresAt: now.Add(time.Hour)}
					if which == "stale shared" {
						state.SharedPlan.ExpiresAt = now
					}
				case "announced refill":
					state.AnnouncedResetAt = now.Add(time.Minute)
				case "in progress":
					state.Entries[0].State, state.Entries[0].UpdatedAt = codex.ResetAutomationRunning, now
				case "due runout", "unconfirmed runout", "stale runout", "pinned runout":
					at = now.Add(time.Hour)
					runout := now
					if which == "stale runout" {
						runout = now.Add(-codexScheduledQuotaReplanGrace)
					}
					last := runout.Add(-4 * time.Minute)
					state.Mode, state.PlanValid = codex.ResetAutomationAdaptive, true
					state.LastReplanAt, state.NextReplanAt = &last, &runout
					state.WeeklyPlan = &quota.WeeklyPlan{AsOf: last, FreeGapAt: runout}
					state.Entries[0].Pinned = which == "pinned runout"
				}
				scheduler := NewCodexResetScheduler(func(context.Context) error { return nil }, time.Now)
				scheduler.LoadRefillSchedule = func() (codex.ResetAutomationState, error) {
					return state, nil
				}
				if err := scheduler.Activate(t.Context(), NewRuntimeUpgradeAdmission()); err != nil {
					t.Fatal(err)
				}
				defer scheduler.Stop()
				synctest.Wait()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				pings := 0
				done := make(chan bool, 1)
				go func() {
					done <- scheduler.awaitScheduledQuota(ctx, ledger, []codex.AccountKey{"allowed"}, func() error {
						pings++
						return nil
					})
				}()
				synctest.Wait()
				switch which {
				case "restored", "cancelled", "in progress", "short still blocked", "no recovery", "due runout", "unconfirmed runout":
					select {
					case <-done:
						t.Fatal("request returned before an authorised refill or cancellation")
					default:
					}
				default:
					select {
					case result := <-done:
						if result || pings != 0 {
							t.Fatalf("result %t and %d pings without an eligible banked reset", result, pings)
						}
						return
					default:
						t.Fatal("request held without an eligible banked reset")
					}
				}
				if which == "cancelled" || which == "in progress" {
					cancel()
					if <-done || !time.Now().Equal(now) {
						t.Fatal("cancellation did not immediately resume failure")
					}
					return
				}
				if which == "restored" || which == "short still blocked" {
					time.Sleep(9 * time.Minute)
					ledger.ObserveQuotaSnapshot("allowed", resetTestSnapshot(time.Now(), quota.Window7Day, 100))
					synctest.Wait()
					select {
					case <-done:
						t.Fatal("an advisory positive quota row released the hold")
					default:
					}
					time.Sleep(time.Minute)
					snap := resetTestSnapshot(time.Now(), quota.Window7Day, 100)
					window := snap.Result.Windows[quota.Window7Day]
					window.ResetAtUnix = time.Now().Add(7 * 24 * time.Hour).Unix()
					snap.Result.Windows[quota.Window7Day] = window
					ledger.ObserveLivePositiveQuotaSnapshot(ledger.NewObservationStream(), "allowed", snap)
				}
				if which == "due runout" {
					time.Sleep(time.Second)
					ledger.ObserveLivePositiveQuotaSnapshot(ledger.NewObservationStream(), "allowed", resetTestSnapshot(time.Now(), quota.Window7Day, 100))
				}
				if got := <-done; got != (which == "restored" || which == "due runout") {
					t.Fatalf("refill result %t for %q", got, which)
				}
				if which == "due runout" || which == "unconfirmed runout" {
					if time.Since(now) > codexScheduledQuotaReplanGrace {
						t.Fatalf("runout recheck waited %v", time.Since(now))
					}
					return
				}
				if pings == 0 || time.Since(now) >= 20*time.Minute {
					t.Fatalf("wait took %v with %d keepalive pings", time.Since(now), pings)
				}
			})
		})
	}
}

func TestCodexScheduledQuotaWaitBridgesSharedPlanRenewal(t *testing.T) {
	for _, scenario := range []string{"renewed", "expired", "invalidated", "disabled"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				now := time.Now()
				at, expiry := now.Add(90*time.Second), now.Add(20*time.Second)
				key := codex.AccountKey("allowed")
				ledger := NewCodexCapacityLedger(time.Now, time.Hour)
				ledger.ObserveLivePositiveQuotaSnapshot(ledger.NewObservationStream(), key, resetTestSnapshot(now, quota.Window7Day, 0))
				scheduler := NewCodexResetScheduler(func(context.Context) error { return nil }, time.Now)
				scheduler.LoadRefillSchedule = func() (codex.ResetAutomationState, error) {
					from, until := now, expiry
					shared := &quota.SharedResetPlanStatus{Revision: 1, Owner: "peer", AsOf: from, ExpiresAt: until}
					state := codex.ResetAutomationState{
						Enabled: true, Mode: codex.ResetAutomationAdaptive, PlanValid: true, SharedPlan: shared,
						Entries:      []codex.ResetAutomationEntry{{AccountKey: key, CreditID: "card", At: &at, State: codex.ResetAutomationPending}},
						LastReplanAt: &from, NextReplanAt: &until,
					}
					if scenario == "renewed" && time.Since(expiry) >= 20*time.Second {
						from, until = expiry.Add(20*time.Second), now.Add(2*time.Minute)
						shared.Revision, shared.AsOf, shared.ExpiresAt = 2, from, until
					} else if !time.Now().Before(expiry) {
						state.PlanValid, state.Entries = false, nil
						switch scenario {
						case "invalidated":
							shared.ExpiresAt = shared.AsOf
						case "disabled":
							state.Enabled = false
						}
					}
					return state, nil
				}
				if err := scheduler.Activate(t.Context(), NewRuntimeUpgradeAdmission()); err != nil {
					t.Fatal(err)
				}
				defer scheduler.Stop()
				synctest.Wait()
				done := make(chan bool, 1)
				go func() { done <- scheduler.awaitScheduledQuota(t.Context(), ledger, []codex.AccountKey{key}, nil) }()
				synctest.Wait()
				if scenario == "renewed" {
					time.Sleep(time.Until(expiry.Add(10 * time.Second)))
					select {
					case <-done:
						t.Fatal("hold ended during ordinary shared plan renewal")
					default:
					}
					time.Sleep(time.Until(at))
					ledger.ObserveLivePositiveQuotaSnapshot(ledger.NewObservationStream(), key, resetTestSnapshot(time.Now(), quota.Window7Day, 100))
				}
				if got := <-done; got != (scenario == "renewed") {
					t.Fatalf("refill result %t for %q", got, scenario)
				}
				if scenario != "renewed" {
					latest := expiry.Add(codexScheduledQuotaPoll)
					if scenario == "expired" {
						latest = expiry.Add(codexScheduledQuotaReplanGrace + codexScheduledQuotaPoll)
					}
					if time.Now().After(latest) {
						t.Fatalf("shared hold lasted until %s, expected it to end by %s", time.Now(), latest)
					}
				}
			})
		})
	}
}

func TestCodexScheduledQuotaRetryRecognisesConcurrentWorkerRefill(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		ledger := NewCodexCapacityLedger(time.Now, time.Hour)
		key := codex.AccountKey("account")
		ledger.ObserveLivePositiveQuotaSnapshot(ledger.NewObservationStream(), key, resetTestSnapshot(now, quota.Window7Day, 0))
		at := now.Add(time.Second)
		state := codex.ResetAutomationState{Enabled: true, Mode: codex.ResetAutomationFixed, Entries: []codex.ResetAutomationEntry{
			{AccountKey: key, CreditID: "weekly-card", Pinned: true, At: &at, State: codex.ResetAutomationPending},
		}}
		scheduler := NewCodexResetScheduler(func(context.Context) error { return nil }, time.Now)
		scheduler.LoadRefillSchedule = func() (codex.ResetAutomationState, error) { return state, nil }
		if err := scheduler.Activate(t.Context(), NewRuntimeUpgradeAdmission()); err != nil {
			t.Fatal(err)
		}
		defer scheduler.Stop()
		synctest.Wait()
		retry := &codexScheduledQuotaRetry{scheduler: scheduler, capacity: ledger, recover: func(context.Context, []codex.AccountKey) bool {
			time.Sleep(time.Second)
			ledger.ObserveLivePositiveQuotaSnapshot(ledger.NewObservationStream(), key, resetTestSnapshot(time.Now(), quota.Window7Day, 100))
			return false // Request-scoped recovery lost the race to the existing worker.
		}}
		retry.scope([]codex.AccountKey{key})
		retry.record(key)
		if !retry.try(t.Context()) {
			t.Fatal("request forwarded a hard rejection despite proven refill during concurrent recovery")
		}
	})
}
