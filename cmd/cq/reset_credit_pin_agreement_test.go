package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/app"
	"github.com/jacobcxdev/cq/internal/proxy"
	"github.com/jacobcxdev/cq/internal/quota"
)

func TestPinnedCreditIsScheduledWithoutBeingNeeded(t *testing.T) {
	f := newAgreementPortfolio(t, []int{30}, []int{20}, 48*time.Hour, 21*24*time.Hour)
	state := f.accept(t)
	now := f.deps.App.Clock.Now()
	at := now.Add(6 * time.Hour)
	planned, err := f.deps.App.PrepareSchedule(t.Context(), app.CodexResetScheduleChange{
		Action: "set", EntryID: state.Entries[0].ID, At: &at,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.deps.App.ApplySchedule(t.Context(), planned); err != nil {
		t.Fatal(err)
	}

	f.withWorker(t, func(worker *proxy.CodexResetScheduler) {
		report, tty := f.report(t, worker, nil)
		p := report.Providers[0].Aggregate.Windows[quota.Window7Day].WeeklyPlan
		if p == nil || !p.CreditAt.IsZero() || !p.PinnedCreditAt.Equal(at) ||
			strings.Count(tty, "      6h") != 1 || strings.Contains(tty, "󱢏") {
			t.Fatalf("expected only the explicit pin, with no conditional reset: %+v, %s", p, tty)
		}
		f.deps.ExecutorStatus = func(context.Context) proxy.CodexResetSchedulerStatus { return worker.Status() }
		f.out.Reset()
		if err := runCodexResetScheduleStatus(t.Context(), true, f.deps); err != nil {
			t.Fatal(err)
		}
		var status struct {
			WeeklyPlan struct {
				PinnedCreditID string    `json:"pinned_credit_id"`
				PinnedCreditAt time.Time `json:"pinned_credit_at"`
				CreditAt       time.Time `json:"credit_at"`
			} `json:"weekly_plan"`
		}
		if err := json.Unmarshal(f.out.Bytes(), &status); err != nil {
			t.Fatal(err)
		}
		if status.WeeklyPlan.PinnedCreditID != state.Entries[0].CreditID || !status.WeeklyPlan.PinnedCreditAt.Equal(at) || !status.WeeklyPlan.CreditAt.IsZero() {
			t.Fatalf("pin missing or labelled as a conditional cost in schedule status: %s", f.out)
		}
	})
	if f.backend.consumeCalls != 0 {
		t.Fatalf("consumed before the pin: %d", f.backend.consumeCalls)
	}
	f.deps.App.Clock = codexResetCLIClock{at}
	if err := f.deps.App.StepSchedule(t.Context()); err != nil {
		t.Fatal(err)
	}
	if f.backend.consumeCalls != 1 {
		t.Fatalf("explicit pin must remain authoritative with positive weekly balance, got %d consumes", f.backend.consumeCalls)
	}
}
