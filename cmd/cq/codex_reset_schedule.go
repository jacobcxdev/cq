package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jacobcxdev/cq/internal/app"
	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/output"
	codex "github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/proxy"
	"github.com/jacobcxdev/cq/internal/quota"
	"github.com/jacobcxdev/cq/internal/userdirs"
)

// Local controls remain available even when credential discovery is broken.
func localCodexResetScheduleDependencies() (codexResetsDependencies, error) {
	roots, err := userdirs.Default()
	if err != nil {
		return codexResetsDependencies{}, err
	}
	fs := fsutil.OSFileSystem{}
	store := codex.NewResetAutomationStore(fs, filepath.Join(roots.State, "codex-reset-schedule.json"))
	cfg, cfgErr := loadSharedResetConfig(roots)
	reportStore := store
	if cfgErr != nil || cfg != nil {
		reportStore = sharedResetSchedule(fs, roots)
	}
	var sharedHints needHintController
	var hintErr error
	if cfgErr != nil {
		hintErr = cfgErr
	} else if cfg != nil {
		client, err := cfg.Client(nil)
		if err != nil {
			hintErr = err
		} else {
			sharedHints = app.SharedDemandHints{Client: client}
		}
	}
	return codexResetsDependencies{
		SharedHints:     sharedHints,
		SharedHintError: hintErr,
		ReportSchedule:  reportStore,
		SharedMode:      cfgErr != nil || cfg != nil && cfg.Mode == sharedResetActive,
		App: &app.CodexResetApp{
			Schedule: store,
			Clock:    systemClock{}, AnnouncedReset: localCodexResetAnnouncementSource(fs, roots.Cache),
		},
		In: os.Stdin, Out: os.Stdout, ErrOut: os.Stderr, ExecutorStatus: codexResetExecutorStatus,
	}, nil
}

// Public output deliberately omits the private credential-routing AccountKey.
type codexAutomationEntryJSON struct {
	ID            string                          `json:"id"`
	AccountID     string                          `json:"account_id,omitempty"`
	Email         string                          `json:"email,omitempty"`
	CreditID      string                          `json:"credit_id"`
	At            *time.Time                      `json:"scheduled_at,omitempty"`
	ExpiresAt     *time.Time                      `json:"expires_at,omitempty"`
	UseBy         *time.Time                      `json:"use_by,omitempty"`
	Pinned        bool                            `json:"pinned"`
	Source        string                          `json:"source,omitempty"`
	QuotaRecovery bool                            `json:"quota_recovery,omitempty"`
	Confidence    string                          `json:"confidence,omitempty"`
	State         codex.ResetAutomationEntryState `json:"state"`
	Outcome       codex.ConsumeResetOutcome       `json:"outcome,omitempty"`
	LastError     string                          `json:"last_error,omitempty"`
	Warnings      []string                        `json:"warnings,omitempty"`
	NextAttemptAt *time.Time                      `json:"next_attempt_at,omitempty"`
}

// Public schedule status exposes the decision and its costs. Internal routing
// keys and per-account balance trajectories stay in the local publication.
type codexWeeklyDecisionJSON struct {
	CreditPaceFeasibility quota.CreditPaceFeasibility `json:"credit_pace_feasibility,omitempty"`
	ObservedRate          float64                     `json:"observed_weighted_points_per_second"`
	RateKnown             bool                        `json:"rate_known"`
	SustainedGapAt        time.Time                   `json:"sustained_current_burn_gap_at,omitzero"`
	WorkloadUntil         time.Time                   `json:"workload_until,omitzero"`
	HintUntil             time.Time                   `json:"hint_until,omitzero"`
	CreditPaceTargets     []quota.WeeklyPaceTarget    `json:"conditional_credit_pace_targets,omitempty"`
	PaceTargets           []quota.WeeklyPaceTarget    `json:"pace_targets,omitempty"`
	Revision              uint64                      `json:"revision"`
	AsOf                  time.Time                   `json:"as_of"`
	Until                 time.Time                   `json:"until"`
	Event                 string                      `json:"event"`
	Advice                quota.PaceAdvice            `json:"advice,omitempty"`
	TargetPct             *int                        `json:"target_pct,omitempty"`
	FreeGapAt             time.Time                   `json:"free_gap_at,omitzero"`
	FreeGapDuration       time.Duration               `json:"free_gap_duration_ns,omitempty"`
	CreditID              string                      `json:"credit_id,omitempty"`
	CreditAt              time.Time                   `json:"credit_at,omitzero"`
	CreditExpiry          time.Time                   `json:"credit_expiry,omitzero"`
	PinnedCreditID        string                      `json:"pinned_credit_id,omitempty"`
	PinnedCreditAt        time.Time                   `json:"pinned_credit_at,omitzero"`
	Shortfall             float64                     `json:"shortfall_weighted_points,omitempty"`
	ShortfallBy           time.Time                   `json:"shortfall_by,omitzero"`
	DriftPct              *int                        `json:"drift_pct,omitempty"`
	RemainingAtRefill     float64                     `json:"remaining_at_refill_pct"`
}
type codexAutomationJSON struct {
	SharedPlan     *quota.SharedResetPlanStatus `json:"shared_reset_plan,omitempty"`
	WeeklyPlan     *codexWeeklyDecisionJSON     `json:"weekly_plan,omitempty"`
	DemandHint     *quota.DemandHint            `json:"demand_hint,omitempty"`
	Revision       uint64                       `json:"revision"`
	Enabled        bool                         `json:"enabled"`
	Mode           codex.ResetAutomationMode    `json:"mode"`
	AutoEnrol      bool                         `json:"auto_enrol"`
	PlanValid      bool                         `json:"plan_valid"`
	PlanError      string                       `json:"plan_error,omitempty"`
	LastReplanAt   *time.Time                   `json:"last_replan_at,omitempty"`
	NextReplanAt   *time.Time                   `json:"next_replan_at,omitempty"`
	NextPace       *quota.ResetPacePhase        `json:"next_pace,omitempty"`
	Entries        []codexAutomationEntryJSON   `json:"entries"`
	Executor       any                          `json:"executor,omitempty"`
	AnnouncedReset *app.CodexResetAnnouncement  `json:"announced_reset,omitempty"`
}

func publicCodexAutomation(state codex.ResetAutomationState) codexAutomationJSON {
	result := codexAutomationJSON{Revision: state.Revision, Enabled: state.Enabled, Mode: state.Mode, AutoEnrol: state.AutoEnrol, PlanValid: state.PlanValid, PlanError: state.PlanError, LastReplanAt: state.LastReplanAt, NextReplanAt: state.NextReplanAt, Entries: []codexAutomationEntryJSON{}}
	if state.Enabled && state.PlanValid && state.Mode == codex.ResetAutomationAdaptive {
		if state.WeeklyPlan == nil || len(state.WeeklyPlan.PaceTargets) == 0 {
			result.NextPace = state.NextPace
		}
	}
	for _, entry := range state.Entries {
		source := entry.Source
		recovered := entry.QuotaRecoveryCompleted()
		if recovered {
			source = strings.TrimPrefix(source, codex.ResetAutomationQuotaRecoverySourcePrefix)
		}
		result.Entries = append(result.Entries, codexAutomationEntryJSON{ID: entry.ID, AccountID: entry.AccountID, Email: entry.Email, CreditID: entry.CreditID, At: entry.At, ExpiresAt: entry.ExpiresAt, UseBy: entry.UseBy, Pinned: entry.Pinned, Source: source, QuotaRecovery: recovered, Confidence: entry.Confidence, State: entry.State, Outcome: entry.Outcome, LastError: entry.LastError, Warnings: entry.Warnings, NextAttemptAt: entry.NextAttemptAt})
	}
	return result
}
func runCodexResetsRecommendOptions(ctx context.Context, cmd CodexResetsRecommendCmd, jsonOutput bool, deps codexResetsDependencies) error {
	if !cmd.Schedule {
		if cmd.Mode != nil || cmd.Replace || cmd.Yes {
			return errors.New("--mode, --replace and --yes require --schedule")
		}
		return runCodexResetsRecommend(ctx, jsonOutput, deps)
	}
	mode := codex.ResetAutomationMode("")
	if cmd.Mode != nil {
		mode = codex.ResetAutomationMode(*cmd.Mode)
	}
	return runCodexResetScheduleChange(ctx, app.CodexResetScheduleChange{Action: "accept", Mode: mode, Replace: cmd.Replace}, cmd.Yes, jsonOutput, deps)
}
func runCodexResetScheduleCommand(ctx context.Context, command string, cmd CodexResetScheduleCmd, jsonOutput bool, deps codexResetsDependencies) error {
	if command == "codex resets schedule status" {
		return runCodexResetScheduleStatus(ctx, jsonOutput, deps)
	}
	change := app.CodexResetScheduleChange{}
	yes := false
	switch command {
	case "codex resets schedule add <account-reference>":
		change.Action = "add"
		change.Reference = cmd.Add.Reference
		yes = cmd.Add.Yes
		at, err := time.Parse(time.RFC3339, cmd.Add.At)
		if err != nil {
			return errors.New("--at must be an RFC3339 timestamp with timezone")
		}
		change.At = &at
		if cmd.Add.Credit != nil {
			change.CreditID = strings.TrimSpace(*cmd.Add.Credit)
			if change.CreditID == "" {
				return errors.New("credit ID is empty")
			}
		}
	case "codex resets schedule set <entry>":
		change.Action = "set"
		change.EntryID = cmd.Set.Entry
		change.FollowMode = cmd.Set.FollowMode
		yes = cmd.Set.Yes
		if cmd.Set.At != "" {
			at, err := time.Parse(time.RFC3339, cmd.Set.At)
			if err != nil {
				return errors.New("--at must be an RFC3339 timestamp with timezone")
			}
			change.At = &at
		}
	case "codex resets schedule mode <value>":
		change.Action = "mode"
		change.Mode = codex.ResetAutomationMode(cmd.Mode.Value)
		yes = cmd.Mode.Yes
	case "codex resets schedule remove <entry>":
		change.Action = "remove"
		change.EntryID = cmd.Remove.Entry
	case "codex resets schedule enable":
		change.Action = "enable"
		yes = cmd.Enable.Yes
	case "codex resets schedule disable":
		change.Action = "disable"
	case "codex resets schedule cancel":
		change.Action = "cancel"
	default:
		return errors.New("unknown reset schedule command")
	}
	return runCodexResetScheduleChange(ctx, change, yes, jsonOutput, deps)
}
func runCodexResetScheduleChange(ctx context.Context, change app.CodexResetScheduleChange, yes, jsonOutput bool, deps codexResetsDependencies) error {
	if deps.SharedMode || deps.App != nil && deps.App.SharedReset != nil {
		return errors.New("shared reset policy is managed with cq codex resets shared")
	}
	if err := validateCodexResetsDependencies(deps); err != nil {
		return err
	}
	plan, err := deps.App.PrepareSchedule(ctx, change)
	if err != nil {
		return err
	}
	if plan.ConfirmationRequired {
		preview := deps.Out
		if jsonOutput {
			preview = deps.ErrOut
		}
		if _, err := fmt.Fprintln(preview, "Schedule preview"); err != nil {
			return err
		}
		if err := renderCodexAutomation(preview, plan.State, nil, time.Time{}, time.Time{}); err != nil {
			return err
		}
		authority := "The schedule will stay paused until enabled."
		if plan.State.Enabled {
			if plan.State.AutoEnrol {
				authority = "Saving authorises CQ to enrol and redeem eligible current and future credits while the proxy runs."
			} else {
				authority = "Saving authorises CQ to redeem the scheduled credits while the proxy runs."
			}
			authority += " Due entries may execute immediately."
		}
		if _, err := fmt.Fprintln(preview, "\n"+authority); err != nil {
			return err
		}
		if !yes {
			if deps.In == nil || !codexResetInputIsInteractive(deps.In) {
				return errors.New("non-interactive reset scheduling requires --yes")
			}
			if _, err := fmt.Fprint(deps.ErrOut, "Save this reset schedule? [y/N] "); err != nil {
				return err
			}
			accepted := false
			if deps.In != nil {
				line, _ := bufio.NewReader(deps.In).ReadString('\n')
				answer := strings.TrimSpace(line)
				accepted = strings.EqualFold(answer, "y") || strings.EqualFold(answer, "yes")
			}
			if !accepted {
				if jsonOutput {
					return encodeCodexResetJSON(deps.Out, struct {
						Cancelled bool `json:"cancelled"`
					}{true})
				}
				_, err := fmt.Fprintln(deps.Out, "Schedule unchanged.")
				return err
			}
		}
	}
	state, err := deps.App.ApplySchedule(ctx, plan)
	if err != nil {
		return err
	}
	if jsonOutput {
		return encodeCodexResetJSON(deps.Out, publicCodexAutomation(state))
	}
	return renderCodexAutomation(deps.Out, state, nil, time.Time{}, time.Time{})
}
func runCodexResetScheduleStatus(ctx context.Context, jsonOutput bool, deps codexResetsDependencies) error {
	if err := validateCodexResetsDependencies(deps); err != nil {
		return err
	}
	state, err := reportResetSchedule(deps).Load()
	if err != nil {
		return err
	}
	executor := proxy.CodexResetSchedulerStatus{State: "unavailable"}
	if deps.ExecutorStatus != nil {
		executor = deps.ExecutorStatus(ctx)
	}
	now := time.Now()
	if deps.App.Clock != nil {
		now = deps.App.Clock.Now()
	}
	announced := deps.App.AnnouncedResetAt(ctx, now)
	if state.SharedPlan != nil && announced.IsZero() {
		announced = state.AnnouncedResetAt
	}
	state = state.WithAnnouncedReset(now, announced)
	if preview := sharedResetPreview(state, now, announced); !state.Enabled && preview != nil {
		state.WeeklyPlan = preview
	} else if executor.Running && executor.State == "running" && executor.LastError == "" {
		state.WeeklyPlan = sharedReportRevision(state.FreshWeeklyPlan(now, announced), state.SharedPlan)
	} else {
		state.WeeklyPlan = nil
	}
	if shared := state.SharedPlan; shared != nil && (shared.At(now).State != "current" || state.Enabled && state.WeeklyPlan == nil) {
		state.PlanValid = false
		state.NextPace = nil
		state.Entries = slices.Clone(state.Entries)
		for i := range state.Entries {
			entry := &state.Entries[i]
			if !entry.Pinned && !entry.Claimed() && !entry.Terminal() {
				entry.At = nil
			}
		}
	}
	if state.NextPace != nil {
		if !executor.Running || executor.LastError != "" || !state.FreshAdaptivePlan(now) || !state.NextPace.Until.After(now) {
			state.NextPace = nil
		}
	}
	// A shadow mirror can describe the coordinator, but it cannot replace
	// the local executor's schedule, dates, or freshness checks.
	if !deps.SharedMode && deps.ReportSchedule != nil {
		if shadow, err := deps.ReportSchedule.Load(); err == nil && shadow.SharedPlan != nil {
			status := shadow.SharedPlan.At(now)
			status.Shadow = true
			state.SharedPlan = &status
		}
	}
	if jsonOutput {
		result := publicCodexAutomation(state)
		if state.SharedPlan != nil {
			status := state.SharedPlan.At(now)
			result.SharedPlan = &status
		}
		if p := state.WeeklyPlan; p != nil {
			result.WeeklyPlan = &codexWeeklyDecisionJSON{
				CreditPaceFeasibility: p.CreditPaceFeasibility, RateKnown: p.RateKnown, ObservedRate: p.ObservedRate,
				SustainedGapAt: p.SustainedGapAt, WorkloadUntil: p.WorkloadUntil, HintUntil: p.HintUntil,
				PaceTargets: p.PaceTargets, CreditPaceTargets: p.CreditPaceTargets, Revision: p.Revision, AsOf: p.AsOf, Until: p.Until, Event: p.Event, Advice: p.Advice, TargetPct: p.TargetPct,
				FreeGapAt: p.FreeGapAt, FreeGapDuration: p.FreeGapDuration, CreditID: p.CreditID, CreditAt: p.CreditAt, CreditExpiry: p.CreditExpiry,
				PinnedCreditID: p.PinnedCreditID, PinnedCreditAt: p.PinnedCreditAt,
				Shortfall: p.Shortfall, ShortfallBy: p.ShortfallBy, DriftPct: p.DriftPct, RemainingAtRefill: p.RemainingAtRefill,
			}
		}
		if state.DemandHint.Active(now) {
			hint := state.DemandHint.Public()
			result.DemandHint = &hint
		}
		result.Executor = executor
		result.AnnouncedReset = publicCodexResetAnnouncement(announced)
		return encodeCodexResetJSON(deps.Out, result)
	}
	return renderCodexAutomation(deps.Out, state, &executor, announced, now)
}

func renderCodexAutomation(w io.Writer, state codex.ResetAutomationState, executor *proxy.CodexResetSchedulerStatus, announced, now time.Time) error {
	var out strings.Builder
	mode := "Fixed"
	if state.Mode == codex.ResetAutomationAdaptive {
		mode = "Adaptive"
	}
	status := "Paused"
	if state.Enabled {
		status = "Enabled"
	} else if state.Revision == 0 {
		status = "Off"
	}
	fmt.Fprintf(&out, "Codex reset schedule · %s · %s\n", mode, status)
	if state.SharedPlan != nil {
		fmt.Fprintln(&out, "  "+output.SharedResetStatusSummary(*state.SharedPlan, now))
		if !state.Enabled && state.WeeklyPlan != nil && !state.SharedPlan.Shadow {
			summary := output.WeeklyPlanSummary(state.WeeklyPlan, now.Unix())
			fmt.Fprintln(&out, "  "+strings.ReplaceAll(summary, "\n", "\n  "))
		}
	}
	renderCodexResetAnnouncement(&out, announced)
	if executor != nil {
		fmt.Fprintf(&out, "  Executor %s\n", strings.ReplaceAll(executor.State, "_", " "))
		if executor.LastError != "" {
			fmt.Fprintf(&out, "  Executor reported %s.\n", strings.ReplaceAll(executor.LastError, "_", " "))
		}
	}
	if state.Enabled && state.Mode == codex.ResetAutomationAdaptive {
		if state.SharedPlan != nil && !state.SharedPlan.Shadow {
			fmt.Fprintln(&out, "  Policy is managed with cq codex resets shared.")
		} else if state.AutoEnrol {
			fmt.Fprintln(&out, "  New credits are picked up automatically.")
		} else {
			fmt.Fprintln(&out, "  New credits require approval. To allow auto-enrolment, run cq codex resets schedule mode adaptive.")
		}
		if state.LastReplanAt != nil {
			fmt.Fprintf(&out, "  Last checked %s\n", formatCodexResetDisplayTime(*state.LastReplanAt))
		}
		if state.NextReplanAt != nil {
			fmt.Fprintf(&out, "  Next check %s\n", formatCodexResetDisplayTime(*state.NextReplanAt))
		}
		if plan := state.WeeklyPlan; plan != nil {
			if now.IsZero() {
				now = plan.AsOf
			}
			summary := output.WeeklyPlanSummary(plan, now.Unix())
			fmt.Fprintln(&out, "  "+strings.ReplaceAll(summary, "\n", "\n  "))
		} else if pace := state.NextPace; pace != nil && state.PlanValid && (executor == nil || executor.Running) {
			fmt.Fprintf(&out, "  Slow down to %d%% of observed burn\n    From %s until %s\n",
				pace.Percent, formatCodexResetDisplayTime(pace.From), formatCodexResetDisplayTime(pace.Until))
		}
	}
	if state.PlanError != "" {
		fmt.Fprintf(&out, "  %s\n", codexResetScheduleExplanation(state.PlanError))
	}

	var upcoming, history []codex.ResetAutomationEntry
	for _, entry := range state.Entries {
		if entry.Terminal() {
			history = append(history, entry)
		} else {
			upcoming = append(upcoming, entry)
		}
	}
	sort.SliceStable(upcoming, func(i, j int) bool {
		left, right := upcoming[i], upcoming[j]
		leftInFlight := left.Claimed()
		rightInFlight := right.Claimed()
		if leftInFlight != rightInFlight {
			return leftInFlight
		}
		if left.At != nil {
			return right.At == nil || left.At.Before(*right.At)
		}
		return right.At == nil && left.ExpiresAt != nil && (right.ExpiresAt == nil || left.ExpiresAt.Before(*right.ExpiresAt))
	})
	sort.SliceStable(history, func(i, j int) bool { return history[i].UpdatedAt.After(history[j].UpdatedAt) })

	fmt.Fprintf(&out, "\nUpcoming (%d)\n", len(upcoming))
	if len(upcoming) == 0 {
		fmt.Fprintln(&out, "  No pending resets.")
	}
	for _, entry := range upcoming {
		details := []string{codexResetEntryStatus(entry)}
		if entry.Pinned {
			details = append(details, "Pinned")
		}
		if entry.Source == "adaptive" {
			details = append(details, "Auto-enrolled")
		}
		if entry.Confidence == "low" && entry.At != nil && !entry.Pinned && entry.State == codex.ResetAutomationPending {
			details = append(details, "Low confidence")
		}
		fmt.Fprintf(&out, "  %s · %s\n", codexResetAccountLabel(entry.Email, entry.AccountID), strings.Join(details, " · "))
		var timing []string
		if entry.NextAttemptAt != nil {
			timing = append(timing, "Retry "+formatCodexResetDisplayTime(*entry.NextAttemptAt))
		} else if entry.At != nil {
			timing = append(timing, "Planned "+formatCodexResetDisplayTime(*entry.At))
		}
		if entry.ExpiresAt != nil {
			expires := "Expires " + formatCodexResetDisplayTime(*entry.ExpiresAt)
			if entry.At != nil && entry.State == codex.ResetAutomationPending {
				margin := entry.ExpiresAt.Sub(*entry.At)
				if margin > 0 && margin <= 5*time.Minute {
					if margin%time.Minute == 0 {
						expires += fmt.Sprintf(" (%dm before expiry)", margin/time.Minute)
					} else {
						expires += fmt.Sprintf(" (%ds before expiry)", margin/time.Second)
					}
				}
			}
			timing = append(timing, expires)
		}
		if len(timing) != 0 {
			fmt.Fprintf(&out, "    %s\n", strings.Join(timing, " · "))
		}
		fmt.Fprintf(&out, "    Entry %s\n", entry.ID)
	}
	if len(history) != 0 {
		fmt.Fprintf(&out, "\nHistory (%d)\n", len(history))
	}
	for _, entry := range history {
		at := entry.UpdatedAt
		if at.IsZero() && entry.At != nil {
			at = *entry.At
		}
		status := codexResetEntryStatus(entry)
		if entry.QuotaRecoveryCompleted() {
			status += " · quota recovery"
		}
		fmt.Fprintf(&out, "  %s · %s · %s\n", formatCodexResetDisplayTime(at), codexResetAccountLabel(entry.Email, entry.AccountID), status)
		if entry.QuotaRecoveryCompleted() && entry.At != nil && entry.At.After(at) {
			fmt.Fprintf(&out, "    Planned %s\n", formatCodexResetDisplayTime(*entry.At))
		}
		for _, warning := range entry.Warnings {
			fmt.Fprintf(&out, "    %s\n", codexResetWarningMessage(warning))
		}
	}
	_, err := io.WriteString(w, out.String())
	return err
}

func codexResetEntryStatus(entry codex.ResetAutomationEntry) string {
	switch entry.State {
	case codex.ResetAutomationPending:
		if entry.LastError == "credit_unavailable" {
			return "Credit unavailable"
		}
		if entry.LastError == "quota_remaining" {
			return "Waiting for existing quota to be spent"
		}
		if entry.LastError == "announced_reset" {
			return "Held for announced global reset"
		}
		if entry.At == nil {
			return "Waiting for usage"
		}
		return "Scheduled"
	case codex.ResetAutomationRunning:
		return "Redeeming"
	case codex.ResetAutomationRetrying:
		return "Confirming previous attempt"
	case codex.ResetAutomationBlocked:
		if entry.Claimed() {
			if entry.NextAttemptAt != nil {
				return "Confirming previous attempt"
			}
			return "Redeeming"
		}
		return codexResetScheduleExplanation(entry.LastError)
	case codex.ResetAutomationCompleted:
		if entry.Outcome == codex.ConsumeAlreadyRedeemed {
			return "Already redeemed"
		}
		return "Reset succeeded"
	case codex.ResetAutomationSkipped:
		return "Skipped because quota was full"
	case codex.ResetAutomationMissed:
		if entry.LastError == "credit_expired" {
			return "Expired unused"
		}
		return "Credit unavailable"
	case codex.ResetAutomationCancelled:
		return "Cancelled"
	default:
		return string(entry.State)
	}
}

func codexResetScheduleExplanation(code string) string {
	switch code {
	case "account_roster_mismatch":
		return "Shared reset planning requires identical accounts on every device"
	case "recommendation_incomplete":
		return "Waiting for fresh quota and credit inventory"
	case "attempts_unavailable":
		return "Waiting for reset attempt storage"
	case "reserve_order_changed":
		return "Waiting for a plan that preserves the quota reserve"
	case "time_required":
		return "Needs a scheduled time"
	case "weekly_quota_unavailable":
		return "Waiting for weekly quota data"
	case "announced_reset":
		return "Held for announced global reset"
	case "":
		return "Blocked"
	default:
		return "Blocked · " + strings.ReplaceAll(code, "_", " ")
	}
}
