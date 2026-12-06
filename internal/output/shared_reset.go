package output

import (
	"fmt"
	"time"

	"github.com/jacobcxdev/cq/internal/quota"
)

// SharedResetStatusSummary describes the coordinator in reset status commands.
func SharedResetStatusSummary(status quota.SharedResetPlanStatus, now time.Time) string {
	age := fmtDuration(max(0, int64(now.Sub(status.AsOf)/time.Second)))
	switch status.At(now).State {
	case "roster_mismatch":
		return "Shared reset planning requires identical accounts on every device"
	case "waiting":
		if status.Shadow {
			return "Shared resets observing only · waiting for shared observations"
		}
		return "Waiting for a shared reset plan"
	case "stale":
		return "Shared reset plan is stale · last updated " + age + " ago"
	}
	title := "Shared resets active"
	switch {
	case status.Shadow:
		title = "Shared resets observing only · local schedule controls this device"
	case status.Preview:
		title = "Shared reset redemption paused"
	default:
		if status.Owner != "" {
			title += " · planned by " + status.Owner
		}
	}
	if status.BankedCredits != nil {
		noun := "credits"
		if *status.BankedCredits == 1 {
			noun = "credit"
		}
		title += fmt.Sprintf(" · %d banked %s", *status.BankedCredits, noun)
		if status.NextCreditExpiry.After(now) {
			title += " · next expires in " + fmtDuration(int64(status.NextCreditExpiry.Sub(now)/time.Second))
		}
	}
	if now.Sub(status.AsOf) < time.Minute {
		return title + " · updated <1m ago"
	}
	return title + " · updated " + age + " ago"
}

func nextWeeklyCredit(window quota.AggregateResult, now int64) (at int64, conditional bool) {
	if at := window.NextScheduledResetAtUnix; at > 0 && at >= now {
		plan := window.WeeklyPlan
		return at, at > now && plan != nil && plan.CreditAt.Unix() == at && plan.PinnedCreditAt.Unix() != at
	}
	if plan := window.WeeklyPlan; plan != nil {
		if plan.PinnedCreditAt.Unix() > now {
			return plan.PinnedCreditAt.Unix(), false
		}
		if plan.CreditAt.Unix() > now {
			return plan.CreditAt.Unix(), true
		}
	}
	return 0, false
}
