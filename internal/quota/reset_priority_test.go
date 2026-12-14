package quota

import (
	"testing"
	"time"
)

func TestCompareSpendPriority(t *testing.T) {
	early := time.Unix(2_000_000_000, 0)
	late := early.Add(time.Hour)
	// A natural refill wins a tie with a card, but an earlier card still
	// wins over a later refill. Compare equivalent instants across zones.
	order := []struct {
		deadline time.Time
		credit   bool
	}{
		{early, false},
		{early.In(time.FixedZone("east", 3600)), true},
		{late, false},
		{late, true},
		{time.Time{}, false},
	}
	for i, left := range order {
		for j, right := range order {
			got := CompareSpendPriority(left.deadline, right.deadline, left.credit, right.credit)
			if (got < 0) != (i < j) || (got == 0) != (i == j) {
				t.Errorf("priority [%d] vs [%d] = %d", i, j, got)
			}
		}
	}
}
