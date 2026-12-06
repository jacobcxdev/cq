package zai

import (
	"testing"
	"time"
)

func TestCodingPeakAt(t *testing.T) {
	for _, tt := range []struct {
		name string
		at   string
		peak bool
		next string
	}{
		{"before Monday peak", "2026-12-07T05:59:59Z", false, "2026-12-07T06:00:00Z"},
		{"peak begins", "2026-12-07T14:00:00+08:00", true, "2026-12-07T10:00:00Z"},
		{"last peak second", "2026-12-07T09:59:59Z", true, "2026-12-07T10:00:00Z"},
		{"peak ends", "2026-12-07T10:00:00Z", false, "2026-12-08T06:00:00Z"},
		{"Friday ends", "2026-12-04T10:00:00Z", false, "2026-12-07T06:00:00Z"},
		{"weekend", "2026-12-06T08:00:00Z", false, "2026-12-07T06:00:00Z"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			now, err := time.Parse(time.RFC3339, tt.at)
			if err != nil {
				t.Fatal(err)
			}
			peak, next := CodingPeakAt(now)
			if peak != tt.peak || next.Format(time.RFC3339) != tt.next {
				t.Fatalf("got peak %t and next change %s, want %t and %s", peak, next, tt.peak, tt.next)
			}
		})
	}
}
