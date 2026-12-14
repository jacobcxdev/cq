package quota

import "time"

const WeeklyQuotaSpendPriorityWindow = 24 * time.Hour

// ResetCreditSpendDeadline applies when the credit can expire during the
// current allowance. After a natural refill, reconsider the new allowance.
func ResetCreditSpendDeadline(now, naturalRefill, creditExpiry time.Time) time.Time {
	if creditExpiry.After(now) && naturalRefill.After(creditExpiry) {
		return creditExpiry
	}
	return time.Time{}
}

// CompareSpendDeadlines orders earlier deadlines first and undated quota last.
// Callers filter already elapsed deadlines at their observation time.
func CompareSpendDeadlines(left, right time.Time) int {
	if left.IsZero() != right.IsZero() {
		if left.IsZero() {
			return 1
		}
		return -1
	}
	return left.Compare(right)
}

// CompareSpendPriority favours a natural refill over spending a credit at
// the same instant. Equal priorities leave account selection to the caller.
func CompareSpendPriority(left, right time.Time, leftCredit, rightCredit bool) int {
	if order := CompareSpendDeadlines(left, right); order != 0 || leftCredit == rightCredit {
		return order
	}
	if leftCredit {
		return 1
	}
	return -1
}

// SpendDeadlineBefore places active deadlines before an absent deadline.
func SpendDeadlineBefore(left, right time.Time) bool {
	return CompareSpendDeadlines(left, right) < 0
}

// CreditSpendTieBefore gives equal credit deadlines a stable order shared by
// forecasting and routing, preserving the system account when possible.
func CreditSpendTieBefore(left, right string, leftSystem, rightSystem bool) bool {
	if leftSystem != rightSystem {
		return !leftSystem
	}
	return left < right
}
