package quota

import (
	"testing"
	"time"
)

func TestSharedResetPlanStatusUsesHalfOpenFreshness(t *testing.T) {
	asOf := time.Unix(500, 0)
	expires := asOf.Add(time.Minute)
	view := &SharedResetPlanStatus{Revision: 8, Owner: "mac", AsOf: asOf, ExpiresAt: expires}
	for _, tc := range []struct {
		at    time.Time
		phase string
	}{
		{asOf.Add(-time.Second), "stale"},
		{asOf, "current"},
		{expires.Add(-time.Nanosecond), "current"},
		{expires, "stale"},
	} {
		if got := view.At(tc.at).State; got != tc.phase {
			t.Errorf("at %v state = %s, want %s", tc.at, got, tc.phase)
		}
	}
	if view.State != "" {
		t.Fatal("reading the status mutated persisted metadata")
	}
}
