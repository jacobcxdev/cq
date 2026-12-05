package output

import (
	"fmt"
	"time"

	"github.com/jacobcxdev/cq/internal/quota"
)

// SharedResetStatusSummary is used by both reset status and the main report.
func SharedResetStatusSummary(status quota.SharedResetPlanStatus, now time.Time) string {
	title := "Shared reset plan"
	if status.Preview {
		title = "Shared reset preview"
	}
	switch status.At(now).State {
	case "roster_mismatch":
		return "Shared reset planning requires identical accounts on every device"
	case "waiting":
		return "Waiting for a shared reset plan"
	case "stale":
		return fmt.Sprintf("%s #%d · %s · stale · updated %s ago",
			title, status.Revision, status.Owner, fmtDuration(max(0, int64(now.Sub(status.AsOf)/time.Second))))
	default:
		return fmt.Sprintf("%s #%d · %s · updated %s ago",
			title, status.Revision, status.Owner, fmtDuration(int64(now.Sub(status.AsOf)/time.Second)))
	}
}
