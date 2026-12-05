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
		{now.Add(-time.Minute), "Shared reset plan #17 · Mac · updated 1m ago"},
		{now, "Shared reset plan #17 · Mac · stale · updated 2m ago"},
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
