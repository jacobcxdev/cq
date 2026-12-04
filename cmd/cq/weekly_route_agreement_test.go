package main

import (
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/app"
	"github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/proxy"
	"github.com/jacobcxdev/cq/internal/quota"
)

func TestWeeklyRouteReachesEarlierFreeRefillBeforeCreditDeadline(t *testing.T) {
	f := newAgreementPortfolio(t, []int{80, 20}, []int{30, 30}, 5*24*time.Hour, 48*time.Hour)
	now := f.deps.App.Clock.Now()
	a, b := f.backend.snapshot.Accounts[0].AccountKey, f.backend.snapshot.Accounts[1].AccountKey
	delete(f.backend.credits, b)
	near := now.Add(3 * time.Hour)
	f.usage.results[1].Windows[quota.Window7Day] = quota.Window{RemainingPct: 20, ResetAtUnix: near.Unix()}
	for _, change := range []app.CodexResetScheduleChange{{Action: "mode", Mode: codex.ResetAutomationAdaptive}, {Action: "enable"}} {
		plan, err := f.deps.App.PrepareSchedule(t.Context(), change)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.deps.App.ApplySchedule(t.Context(), plan); err != nil {
			t.Fatal(err)
		}
	}
	f.withWorker(t, func(worker *proxy.CodexResetScheduler) {
		report, _ := f.report(t, worker, nil)
		p := report.Providers[0].Aggregate.Windows[quota.Window7Day].WeeklyPlan
		if p == nil || p.PriorityAccount != string(b) || !p.PriorityUntil.Equal(near) {
			t.Fatalf("published weekly route = %+v, want %s until its free refill", p, b)
		}
		if got := f.choose(t, worker, f.backend.snapshot.Inventory, ""); got != b {
			t.Fatalf("portable request routed to %s, want %s", got, b)
		}
		if got := f.choose(t, worker, f.backend.snapshot.Inventory, a); got != a {
			t.Fatalf("bound continuation routed to %s, want %s", got, a)
		}
		restricted := f.backend.snapshot.Inventory
		restricted.Accounts = restricted.Accounts[:1]
		if got := f.choose(t, worker, restricted, ""); got != a {
			t.Fatalf("restricted work routed to %s, want %s", got, a)
		}
	})
}
