package zai

import "time"

// CodingPeakAt returns the published Z.ai Coding Plan period and its next
// boundary. Singapore time is fixed at UTC+8.
func CodingPeakAt(now time.Time) (peak bool, next time.Time) {
	now = now.UTC()
	start := time.Date(now.Year(), now.Month(), now.Day(), 6, 0, 0, 0, time.UTC)
	if start.Weekday() != time.Saturday && start.Weekday() != time.Sunday {
		if now.Before(start) {
			return false, start
		}
		if end := start.Add(4 * time.Hour); now.Before(end) {
			return true, end
		}
	}
	next = start.AddDate(0, 0, 1)
	for next.Weekday() == time.Saturday || next.Weekday() == time.Sunday {
		next = next.AddDate(0, 0, 1)
	}
	return false, next
}
