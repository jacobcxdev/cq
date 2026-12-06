package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/jacobcxdev/cq/internal/fsutil"
	codex "github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/quota"
)

const RuntimeCodexResetScheduleStatusPath = "/_cq/control/codex/resets/status"
const CodexResetSchedulerHeartbeatMaxAge = 60 * time.Second

type CodexResetSchedulerStatus struct {
	Running   bool      `json:"running"`
	State     string    `json:"state"`
	CheckedAt time.Time `json:"checked_at"`
	LastError string    `json:"last_error,omitempty"`
}

// CodexResetScheduler stays inert until the supervisor selects this worker.
// Its heartbeat is process-local; an idle loop never fsyncs schedule state.
type CodexResetScheduler struct {
	// LoadSchedule is bound before activation. Only the scheduler reads it
	// for routing; request handlers use the last successful snapshot.
	LoadSchedule func() (codex.ResetAutomationState, error)
	// LoadRefillSchedule also sees in-flight claims, which are excluded from
	// the reserve schedule used for routing priority.
	LoadRefillSchedule func() (codex.ResetAutomationState, error)

	mu              sync.Mutex
	step            func(context.Context) error
	now             func() time.Time
	gate            *RuntimeUpgradeAdmission
	cancel          context.CancelFunc
	done            chan struct{}
	stopped         bool
	status          CodexResetSchedulerStatus
	creditExpiries  map[codex.AccountKey]time.Time
	creditPlanUntil time.Time
	weeklyPriority  *CodexWeeklyRoutePriority
	refillWaitState codex.ResetAutomationState
}

func NewCodexResetScheduler(step func(context.Context) error, now func() time.Time) *CodexResetScheduler {
	if now == nil {
		now = time.Now
	}
	return &CodexResetScheduler{step: step, now: now, status: CodexResetSchedulerStatus{State: "inactive"}}
}
func (s *CodexResetScheduler) Activate(ctx context.Context, gate *RuntimeUpgradeAdmission) error {
	if s == nil || ctx == nil || gate == nil || s.step == nil {
		return errors.New("reset scheduler unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return errors.New("reset scheduler stopped")
	}
	if s.cancel != nil {
		return nil
	}
	runCtx, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	s.gate = gate
	s.done = make(chan struct{})
	go s.run(runCtx)
	return nil
}

// Claim serialises a durable reset claim with admission pause. Preflight work
// can finish after a pause, but it cannot start a new consume request.
func (s *CodexResetScheduler) Claim(ctx context.Context, claim func() error) error {
	if s == nil || ctx == nil || claim == nil {
		return errors.New("reset scheduler unavailable")
	}
	s.mu.Lock()
	gate, active := s.gate, s.cancel != nil && !s.stopped
	s.mu.Unlock()
	if gate == nil || !active {
		return errors.New("reset scheduler inactive")
	}
	gate.mu.Lock()
	defer gate.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if gate.paused {
		return ErrRuntimeUpgradePaused
	}
	return claim()
}

func (s *CodexResetScheduler) run(ctx context.Context) {
	defer close(s.done)
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.status.Running = false
		s.status.CheckedAt = s.now().UTC()
		if recover() != nil {
			s.status.State = "failed"
			s.status.LastError = "executor_panic"
		} else {
			s.status.State = "stopped"
		}
	}()
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		if ctx.Err() != nil {
			return
		}
		release, err := s.gate.BeginRequest()
		s.mu.Lock()
		s.status = CodexResetSchedulerStatus{Running: err == nil, State: "running", CheckedAt: s.now().UTC()}
		if err != nil {
			s.status.State = "paused"
		}
		s.mu.Unlock()
		if err == nil {
			func() {
				defer release()
				stepCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
				defer cancel()
				stepErr := s.step(stepCtx)
				now := s.now().UTC()
				var expiries map[codex.AccountKey]time.Time
				var validUntil time.Time
				var priority *CodexWeeklyRoutePriority
				if stepErr == nil && s.LoadSchedule != nil {
					if state, err := s.LoadSchedule(); err == nil && state.FreshAdaptivePlan(now) {
						expiries = state.AdaptiveCreditExpiries(now)
						validUntil = *state.NextReplanAt
						if state.WeeklyPlan != nil {
							priority = scheduledWeeklyRoutePriority(state, expiries, now)
						}
					}
				}
				var refillState codex.ResetAutomationState
				if s.LoadRefillSchedule != nil {
					if state, err := s.LoadRefillSchedule(); err == nil {
						refillState = state
					}
				}
				s.mu.Lock()
				defer s.mu.Unlock()
				s.status.CheckedAt = now
				s.refillWaitState = refillState
				s.creditExpiries, s.creditPlanUntil, s.weeklyPriority = expiries, validUntil, priority
				if stepErr != nil {
					s.status.LastError = "execution_failed"
					if errors.Is(stepErr, fsutil.ErrExclusiveLockHeld) {
						s.status.Running = false
						s.status.State = "executor_busy"
					}
				} else {
					s.status.LastError = ""
				}
			}()
		}
		timer.Reset(5 * time.Second)
	}
}

// CreditExpiry gives routing the earliest approved credit on one account.
// An inactive executor or stale plan cannot steer requests.
func (s *CodexResetScheduler) CreditExpiry(account codex.AccountKey, now time.Time) time.Time {
	status := s.Status()
	if !status.Running || status.LastError != "" {
		return time.Time{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	expiry := s.creditExpiries[account]
	if !s.creditPlanUntil.After(now) || !expiry.After(now) {
		return time.Time{}
	}
	return expiry
}

func scheduledWeeklyRoutePriority(state codex.ResetAutomationState, expiries map[codex.AccountKey]time.Time, now time.Time) *CodexWeeklyRoutePriority {
	priority := &CodexWeeklyRoutePriority{}
	plan := state.FreshWeeklyPlan(now, state.AnnouncedResetAt)
	if plan == nil {
		return priority
	}
	targets := plan.RoutePriorities
	if len(targets) == 0 && plan.PriorityAccount != "" {
		// A single-target decision predates ordered pool projections. Preserve
		// its expiry-based fallback for other eligible accounts in this revision.
		priority.expiries = expiries
		targets = []quota.WeeklyRouteTarget{{
			Account: plan.PriorityAccount, Until: plan.PriorityUntil,
			ResetAt: plan.PriorityResetAt, Natural: plan.PriorityNatural,
		}}
	}
	priority.targets = make(map[codex.AccountKey]weeklyRouteRank, len(targets))
	for i, target := range targets {
		account := codex.AccountKey(target.Account)
		if _, ranked := priority.targets[account]; ranked || account == "" || !target.Until.After(now) || !target.ResetAt.After(now) {
			continue
		}
		if target.Natural {
			if !target.Until.Equal(target.ResetAt) || target.Until.Sub(now) > quota.WeeklyQuotaSpendPriorityWindow {
				continue
			}
		} else {
			expiry := expiries[account]
			if !expiry.After(now) {
				continue
			}
			if expiry.Before(target.Until) {
				target.Until = expiry
			}
		}
		if plan.Until.Before(target.Until) {
			target.Until = plan.Until
		}
		// Larger weights win, including when the leading account is outside
		// the request's eligible set. Zero is ordinary, unranked routing.
		priority.targets[account] = weeklyRouteRank{target: target, weight: len(targets) - i}
	}
	return priority
}

// WeeklyRoutePriority snapshots the decision once per route selection. A valid
// plan with no target suppresses legacy credit deadlines for that selection.
func (s *CodexResetScheduler) WeeklyRoutePriority(now time.Time) (CodexWeeklyRoutePriority, bool) {
	status := s.Status()
	if !status.Running || status.LastError != "" {
		return CodexWeeklyRoutePriority{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.weeklyPriority == nil || !s.creditPlanUntil.After(now) {
		return CodexWeeklyRoutePriority{}, false
	}
	return *s.weeklyPriority, true
}
func (s *CodexResetScheduler) Stop() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.stopped = true
	cancel, done := s.cancel, s.done
	s.status.Running = false
	s.status.State = "stopped"
	s.mu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
}
func (s *CodexResetScheduler) Status() CodexResetSchedulerStatus {
	if s == nil {
		return CodexResetSchedulerStatus{State: "unavailable"}
	}
	s.mu.Lock()
	status := s.status
	gate := s.gate
	now := s.now()
	s.mu.Unlock()
	if gate != nil {
		gate.mu.Lock()
		paused := gate.paused
		gate.mu.Unlock()
		if paused && (status.Running || status.State == "executor_busy") {
			status.Running = false
			status.State = "paused"
		}
	}
	if status.Running && (status.CheckedAt.IsZero() || status.CheckedAt.After(now) || now.Sub(status.CheckedAt) > CodexResetSchedulerHeartbeatMaxAge) {
		status.Running = false
		status.State = "stale"
	}
	return status
}
func (s *Server) handleCodexResetScheduleStatus(w http.ResponseWriter, r *http.Request) {
	if s == nil || s.CodexResetScheduler == nil {
		http.Error(w, "reset scheduler unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(s.CodexResetScheduler.Status())
}
