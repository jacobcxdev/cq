package output

import (
	"strings"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/quota"
)

func TestSharedResetStatusDisplaysOwnerAndStaleness(t *testing.T) {
	now := time.Unix(600, 0)
	status := quota.SharedResetPlanStatus{
		Revision: 17, Owner: "Mac", AsOf: now.Add(-2 * time.Minute), ExpiresAt: now,
	}
	for _, test := range []struct {
		now  time.Time
		want string
	}{
		{now.Add(-time.Minute), "Shared resets active · planned by Mac · updated 1m ago"},
		{now, "Shared reset plan is stale · last updated 2m ago"},
	} {
		if got := SharedResetStatusSummary(status, test.now); !strings.Contains(got, test.want) {
			t.Errorf("summary = %q, want %q", got, test.want)
		}
	}
}

func TestSharedResetStatusExplainsRosterMismatch(t *testing.T) {
	status := quota.SharedResetPlanStatus{State: "roster_mismatch"}
	if got := SharedResetStatusSummary(status, time.Unix(600, 0)); !strings.Contains(got, "identical accounts") {
		t.Fatalf("unexpected status %q", got)
	}
}

func TestPausedSharedResetStatusExplainsCreditInventory(t *testing.T) {
	now := time.Unix(600, 0)
	status := quota.SharedResetPlanStatus{Preview: true, Revision: 948, Owner: "mac", AsOf: now, ExpiresAt: now.Add(time.Minute)}
	count := 4
	status.BankedCredits, status.NextCreditExpiry = &count, now.Add(48*time.Hour)
	got := SharedResetStatusSummary(status, now)
	if !strings.Contains(got, "Shared reset redemption paused · 4 banked credits · next expires in 2d") || strings.Contains(got, "948") {
		t.Fatalf("unexpected paused status %q", got)
	}
}
