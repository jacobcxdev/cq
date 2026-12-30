package quota

import "time"

type ErrorInfo struct {
	Code          string `json:"code"`
	Message       string `json:"message,omitempty"`
	HTTPStatus    int    `json:"http_status,omitempty"`
	SignInCommand string `json:"sign_in_command,omitempty"`
}

type Window struct {
	RemainingPct      int      `json:"remaining_pct"`
	RemainingPctExact *float64 `json:"remaining_pct_exact,omitempty"`
	ResetAtUnix       int64    `json:"reset_at_unix,omitempty"`
	// RecentBurnRate is transient, in percentage points per second. Nil means
	// insufficient recent history; a non-nil zero means observed idle usage.
	RecentBurnRate *float64 `json:"-"`
	// WorkloadForecast is a validated short-term alternative to measured burn.
	WorkloadForecast *WorkloadForecast `json:"-"`
}

// WorkloadForecast replaces an account's ordinary demand until the end of a
// calibrated observation interval. Rate is own weekly points per second.
type WorkloadForecast struct {
	Rate  float64
	Until time.Time
}

// ExtraCredits separates local permission from provider-reported availability.
type ExtraCredits struct {
	Enabled   bool  `json:"enabled"`
	Available *bool `json:"available"`
}

// BankedResetForecast describes confirmed and planned Codex refills separately
// from upstream quota. Scheduled timestamps are ordered and conditional.
type BankedResetForecast struct {
	SharedWeeklyPlan bool                         `json:"-"`
	DemandHint       *DemandHint                  `json:"-"`
	CreditInventory  *ResetCreditInventorySummary `json:"-"`
	NextResetPinned  bool                         `json:"-"`
	// WeeklyPlan is a shared portfolio projection rendered once at its matching scope.
	WeeklyPlan         *WeeklyPlan `json:"-"`
	PreviousWeeklyPlan *WeeklyPlan `json:"-"` // Retained for drift after a newer observation invalidates the forecast.
	LastRedeemedAtUnix int64       `json:"last_redeemed_at_unix,omitempty"`
	ScheduledAtUnix    []int64     `json:"scheduled_at_unix,omitempty"`
	// Earlier dates describe the last plan while quota evidence is changing.
	// They never supply capacity to the current forecast.
	EarlierScheduledAtUnix []int64 `json:"earlier_scheduled_at_unix,omitempty"`
	GlobalResetAtUnix      int64   `json:"announced_reset_at_unix,omitempty"`
}

// ResetCreditInventorySummary is display evidence only. A nil Count means only
// a known expiry may be shown. A nil summary means neither value is known.
type ResetCreditInventorySummary struct {
	Count      *int      `json:"count,omitempty"`
	NextExpiry time.Time `json:"next_expiry,omitzero"`
	ObservedAt time.Time `json:"observed_at,omitzero"`
}

const ResetCreditDisplayLifetime = 5 * time.Minute

// Fresh checks whether a display observation still owns its count. Once
// the first grant expires, a summary alone cannot recompute that count.
func (s ResetCreditInventorySummary) Fresh(now time.Time) bool {
	return !s.ObservedAt.IsZero() && !s.ObservedAt.After(now) && now.Before(s.ObservedAt.Add(ResetCreditDisplayLifetime)) &&
		(s.NextExpiry.IsZero() || s.NextExpiry.After(now))
}

// UpcomingAnnouncedReset bounds announcements to the weekly planning window.
func UpcomingAnnouncedReset(now, announced time.Time) bool {
	return announced.After(now) && !announced.After(now.Add(PeriodFor(Window7Day)))
}

// KeepCreditForAnnouncedReset protects a credit that can survive an upcoming
// free weekly refill. A credit expiring by the refill can still be useful.
func KeepCreditForAnnouncedReset(now, announced time.Time, expiry *time.Time) bool {
	return UpcomingAnnouncedReset(now, announced) && (expiry == nil || expiry.After(announced))
}

// WithWeeklyUsage retains confirmed history and includes future dates only
// when a usable weekly observation shows spent quota or current weekly burn.
func (f *BankedResetForecast) WithWeeklyUsage(weekly Window, now int64) *BankedResetForecast {
	if f == nil || len(f.ScheduledAtUnix) == 0 {
		return f
	}
	remaining := weekly.RemainingPercent()
	if weekly.ResetAtUnix > now && remaining >= 0 && remaining <= 100 &&
		(remaining < 100 || weekly.BurnRate(int64(PeriodFor(Window7Day).Seconds()), now) > 0) {
		return f
	}
	if f.LastRedeemedAtUnix == 0 && f.GlobalResetAtUnix <= now && f.WeeklyPlan == nil && f.DemandHint == nil && f.CreditInventory == nil {
		return nil
	}
	clone := *f
	clone.ScheduledAtUnix = nil
	clone.NextResetPinned = false
	return &clone
}

// WindowBounds returns the observed allowance's start and its next replacement.
// The provider's natural reset epoch stays the anchor for recurring cycles.
func (f *BankedResetForecast) WindowBounds(name WindowName, w Window, now int64) (start, next int64) {
	start = w.ResetAtUnix - int64(PeriodFor(name).Seconds())
	next = w.ResetAtUnix
	if f == nil || (name != Window5Hour && name != Window7Day) || next <= now || start > now {
		return start, next
	}
	if f.LastRedeemedAtUnix > start && f.LastRedeemedAtUnix <= now {
		start = f.LastRedeemedAtUnix
	}
	if name == Window7Day && f.GlobalResetAtUnix > now && f.GlobalResetAtUnix < next {
		next = f.GlobalResetAtUnix
	}
	for _, at := range f.ScheduledAtUnix {
		if at > now && at < next {
			next = at
		}
	}
	return start, next
}

// NaturalSpend describes the primary observed refill of spendable quota.
// It is report-only and never authorises a route or a credit redemption.
type NaturalSpend struct {
	DeadlineUnix int64        `json:"deadline_unix,omitempty"`
	Windows      []WindowName `json:"windows,omitempty"`
	Reason       string       `json:"reason,omitempty"`
}

type Result struct {
	NaturalSpend           *NaturalSpend         `json:"natural_spend,omitempty"`
	WeeklyWorkloadSources  []string              `json:"-"` // Positive measured workloads eligible for this account.
	WeeklyEligibleAccounts []string              `json:"-"` // Routes observed for the measured weekly rate.
	AccountKey             string                `json:"account_key,omitempty"`
	ExtraCredits           *ExtraCredits         `json:"extra_credits,omitempty"`
	AccountID              string                `json:"account_id,omitempty"`
	Email                  string                `json:"email,omitempty"`
	Active                 bool                  `json:"active"`
	Status                 Status                `json:"status"`
	Error                  *ErrorInfo            `json:"error,omitempty"`
	Plan                   string                `json:"plan,omitempty"`
	Tier                   string                `json:"tier,omitempty"`
	RateLimitTier          string                `json:"rate_limit_tier,omitempty"`
	Windows                map[WindowName]Window `json:"windows,omitempty"`
	CacheAge               int64                 `json:"cache_age_s,omitempty"` // seconds; >0 means result is from cache
	CachedWeeklyBalance    bool                  `json:"-"`                     // Unexpired report cache hit, not error backfill or a pre-refill observation.
	BankedResets           *BankedResetForecast  `json:"banked_resets,omitempty"`
}

func (r Result) IsUsable() bool {
	return r.Status == StatusOK || r.Status == StatusExhausted
}

func (r Result) MinRemainingPct() int {
	if len(r.Windows) == 0 {
		return -1
	}
	minPct := 101
	for name, w := range r.Windows {
		if WindowBucket(name) != "" {
			continue
		}
		if w.RemainingPct < minPct {
			minPct = w.RemainingPct
		}
	}
	if minPct <= 100 {
		return minPct
	}
	for _, w := range r.Windows {
		if w.RemainingPct < minPct {
			minPct = w.RemainingPct
		}
	}
	if minPct == 101 {
		return -1
	}
	return minPct
}

// StatusFromWindows returns StatusExhausted if any shared window has 0%
// remaining, otherwise StatusOK. If a result has only scoped windows, any
// scoped 0% still counts as exhausted.
func StatusFromWindows(windows map[WindowName]Window) Status {
	hasShared := false
	for name, w := range windows {
		if WindowBucket(name) != "" {
			continue
		}
		hasShared = true
		if w.RemainingPct <= 0 {
			return StatusExhausted
		}
	}
	if hasShared {
		return StatusOK
	}
	for _, w := range windows {
		if w.RemainingPct <= 0 {
			return StatusExhausted
		}
	}
	return StatusOK
}

func ErrorResult(code, msg string, httpStatus int) Result {
	return Result{
		Status: StatusError,
		Error: &ErrorInfo{
			Code:       code,
			Message:    msg,
			HTTPStatus: httpStatus,
		},
	}
}
