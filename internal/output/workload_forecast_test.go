package output

import (
	"strings"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/quota"
)

func TestWeeklyNoteExplainsMaterialWorkloadInterval(t *testing.T) {
	now := time.Unix(1800000000, 0).UTC()
	p := &quota.WeeklyPlan{Advice: quota.PaceSlowDown, Until: now.Add(time.Hour), WorkloadUntil: now.Add(5 * time.Minute), FreeGapAt: now.Add(50 * time.Minute), FreeGapDuration: 10 * time.Minute}
	note := WeeklyPlanSummary(p, now.Unix())
	if !strings.Contains(note, "Local workload forecast for 5m") || !strings.Contains(note, "At forecast demand, a gap") {
		t.Fatal(note)
	}
}
