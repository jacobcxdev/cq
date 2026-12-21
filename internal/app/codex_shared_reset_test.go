package app

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/desktopnotify"
	codex "github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/quota"
)

type testSharedResetAuthority struct {
	events      []string
	reserveErr  error
	armErr      error
	completeErr error
	reserveHook func()
	active      bool
	completedAt time.Time
}

func (a *testSharedResetAuthority) Reserve(_ context.Context, req CodexSharedResetRequest) (CodexSharedResetReservation, error) {
	a.events = append(a.events, "reserve")
	if req.AccountID != "acct-a" || req.CreditID != "credit-account-a" || (req.Manual && req.WeeklyRemaining != 40) {
		return CodexSharedResetReservation{}, errors.New("incorrect provider preflight")
	}
	if a.reserveHook != nil {
		a.reserveHook()
	}
	return CodexSharedResetReservation{ClaimID: "claim", RequestID: "shared-request", AuthorityID: "authority"}, a.reserveErr
}
func (a *testSharedResetAuthority) Arm(context.Context, CodexSharedResetReservation, CodexSharedResetRequest) error {
	a.events = append(a.events, "arm")
	return a.armErr
}
func (a *testSharedResetAuthority) Complete(_ context.Context, _ CodexSharedResetReservation, outcome CodexSharedResetOutcome) error {
	a.events = append(a.events, string(outcome.Outcome))
	a.completedAt = outcome.WeeklyResetAt
	return a.completeErr
}

func TestSharedResetRequiresClaimBeforeDispatch(t *testing.T) {
	now := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	app, backend, _, _ := completeResetApp(now)
	store := newSharedResetTestStore(t)
	app.Attempts = store
	authority := &testSharedResetAuthority{reserveErr: errors.New("offline")}
	app.SharedReset = authority
	plan, err := app.PrepareUse(t.Context(), "account-a", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.ExecuteUse(t.Context(), plan); err == nil || backend.consumeCalls != 0 {
		t.Fatalf("offline coordinator must prevent a provider POST: %d, %v", backend.consumeCalls, err)
	}
	authority.reserveErr = nil
	authority.armErr = errors.New("arm response lost")
	if _, err := app.ExecuteUse(t.Context(), plan); err == nil || backend.consumeCalls != 0 {
		t.Fatalf("unconfirmed arm must prevent a provider POST: %d, %v", backend.consumeCalls, err)
	}
	if _, err := app.ExecuteUse(t.Context(), plan); err == nil || backend.consumeCalls != 0 {
		t.Fatalf("restart of ambiguous arm must never dispatch: %d, %v", backend.consumeCalls, err)
	}
	if got := authority.events; !reflect.DeepEqual(got, []string{"reserve", "reserve", "arm"}) {
		t.Fatalf("authority calls = %v", got)
	}
}

func TestSharedResetReplaysDurableCompletionWithoutProviderPOST(t *testing.T) {
	now := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	app, backend, usage, _ := completeResetApp(now)
	app.Attempts = newSharedResetTestStore(t)
	authority := &testSharedResetAuthority{completeErr: errors.New("completion acknowledgement lost")}
	app.SharedReset = authority
	plan, err := app.PrepareUse(t.Context(), "account-a", "")
	if err != nil {
		t.Fatal(err)
	}
	backend.consume = codex.ConsumeResetResult{Outcome: codex.ConsumeReset, WindowsReset: 1}
	backend.consumeHook = func() {
		authority.events = append(authority.events, "post")
		usage.results[0].Windows[quota.Window7Day] = quota.Window{RemainingPct: 100, ResetAtUnix: now.Add(8 * 24 * time.Hour).Unix()}
	}
	result, err := app.ExecuteUse(t.Context(), plan)
	if err == nil || backend.consumeCalls != 1 || result.Outcome != codex.ConsumeReset {
		t.Fatalf("missing durable unacknowledged completion: %+v, %d, %v", result, backend.consumeCalls, err)
	}
	authority.completeErr = nil
	if err := app.ReconcileSharedResetAttempts(t.Context()); err != nil || backend.consumeCalls != 1 {
		t.Fatalf("completion must replay without another POST: %d, %v", backend.consumeCalls, err)
	}
	if got := authority.events; !reflect.DeepEqual(got, []string{"reserve", "arm", "post", "reset", "reset"}) {
		t.Fatalf("authority calls = %v", got)
	}
}

func newSharedResetTestStore(t *testing.T) *codex.ResetAttemptStore {
	t.Helper()
	dir, fsys := resetAutomationTestDir(t)
	store, err := codex.NewResetAttemptStore(fsys, dir)
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func TestSharedAutomaticResetRechecksWeeklyEpochAndExactQuota(t *testing.T) {
	now := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	app, backend, usage, _ := completeResetApp(now)
	app.Attempts = newSharedResetTestStore(t)
	remaining := 0.2
	usage.results[0].Windows[quota.Window7Day] = quota.Window{
		RemainingPct: 0, RemainingPctExact: &remaining, ResetAtUnix: now.Add(time.Hour).Unix(),
	}
	authority := &testSharedResetAuthority{}
	app.SharedReset = authority
	plan, err := app.prepareUse(t.Context(), "account-a", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.executeUse(t.Context(), plan, true); err == nil || len(authority.events) != 0 || backend.consumeCalls != 0 {
		t.Fatalf("rounded zero overrode exact remaining quota: %v, %v", authority.events, err)
	}

	authority.reserveHook = func() {
		usage.results[0].Windows[quota.Window7Day] = quota.Window{RemainingPct: 0, ResetAtUnix: now.Add(2 * time.Hour).Unix()}
	}
	usage.results[0].Windows[quota.Window7Day] = quota.Window{RemainingPct: 0, ResetAtUnix: now.Add(time.Hour).Unix()}
	if _, err := app.executeUse(t.Context(), plan, true); err == nil || !reflect.DeepEqual(authority.events, []string{"reserve"}) || backend.consumeCalls != 0 {
		t.Fatalf("changed weekly epoch reached dispatch: %v, %v", authority.events, err)
	}
}

func TestSharedResetPersistsItsRequestIDWhenProviderOutcomeUnknown(t *testing.T) {
	now := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	app, backend, _, _ := completeResetApp(now)
	store := newSharedResetTestStore(t)
	app.Attempts = store
	authority := &testSharedResetAuthority{}
	app.SharedReset = authority
	plan, err := app.PrepareUse(t.Context(), "account-a", "")
	if err != nil {
		t.Fatal(err)
	}
	backend.consumeErr = errors.New("request response lost")
	if _, err := app.ExecuteUse(t.Context(), plan); err == nil || backend.consumeCalls != 1 || backend.consumeKey != "shared-request" {
		t.Fatalf("expected exact shared request ID and ambiguous outcome, got %q calls %d, %v", backend.consumeKey, backend.consumeCalls, err)
	}
	// Simulate process restart with a fresh durable store handle.
	app.Attempts = &codex.ResetAttemptStore{FS: store.FS, Dir: store.Dir}
	if _, err := app.ExecuteUse(t.Context(), plan); err == nil || backend.consumeCalls != 1 {
		t.Fatalf("restart resent an ambiguous provider POST: %d, %v", backend.consumeCalls, err)
	}
	app.SharedReset = nil
	if _, err := app.ExecuteUse(t.Context(), plan); err == nil || backend.consumeCalls != 1 {
		t.Fatalf("legacy fallback resent an ambiguous provider POST: %d, %v", backend.consumeCalls, err)
	}
}

func TestLocalResetChecksSharedModeBeforeProviderPOST(t *testing.T) {
	app, backend, _, _ := completeResetApp(time.Now())
	plan, err := app.PrepareUse(t.Context(), "account-a", "")
	if err != nil {
		t.Fatal(err)
	}
	app.BeginLocalResetAuthority = func() (func(), error) {
		return nil, errors.New("shared mode has been selected since process startup")
	}
	if _, err := app.ExecuteUse(t.Context(), plan); err == nil || backend.consumeCalls != 0 {
		t.Fatalf("an old local process ignored shared authority: %d, %v", backend.consumeCalls, err)
	}
}

func TestSharedResetOnlyDropsAttemptAfterCoordinatorFencesItsClaim(t *testing.T) {
	now := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	app, backend, _, _ := completeResetApp(now)
	app.Attempts = newSharedResetTestStore(t)
	authority := &testSharedResetAuthority{armErr: errors.New("connection reset"), active: true}
	app.SharedReset = authority
	plan, err := app.PrepareUse(t.Context(), "account-a", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.ExecuteUse(t.Context(), plan); err == nil {
		t.Fatal("expected ambiguous arm")
	}
	if err := app.ReconcileSharedResetAttempts(t.Context()); err != nil {
		t.Fatal(err)
	}
	attempts, err := app.Attempts.Pending("account-a")
	if err != nil || len(attempts) != 1 {
		t.Fatalf("discarded active claim: %+v, %v", attempts, err)
	}
	authority.active = false // A fresh coordinator read confirms the reservation is closed.
	if err := app.ReconcileSharedResetAttempts(t.Context()); err != nil {
		t.Fatal(err)
	}
	attempts, err = app.Attempts.Pending("account-a")
	if err != nil || len(attempts) != 0 || backend.consumeCalls != 0 {
		t.Fatalf("old unarmed claim was not discarded safely: %+v, calls=%d, %v", attempts, backend.consumeCalls, err)
	}
}

func (a *testSharedResetAuthority) Inspect(context.Context, CodexSharedResetReservation) (CodexSharedResetClaimStatus, error) {
	return CodexSharedResetClaimStatus{Active: a.active}, nil
}

func TestSharedResetWaitsForProviderToPublishNewWeeklyEpoch(t *testing.T) {
	now := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	app, backend, usage, _ := completeResetApp(now)
	app.Attempts = newSharedResetTestStore(t)
	authority := &testSharedResetAuthority{}
	app.SharedReset = authority
	plan, err := app.PrepareUse(t.Context(), "account-a", "")
	if err != nil {
		t.Fatal(err)
	}
	backend.consume = codex.ConsumeResetResult{Outcome: codex.ConsumeReset, WindowsReset: 1}
	if result, err := app.ExecuteUse(t.Context(), plan); err == nil || result.Outcome != codex.ConsumeReset || backend.consumeCalls != 1 {
		t.Fatalf("refill must await a fresh provider epoch after POST: %+v, %d, %v", result, backend.consumeCalls, err)
	}
	if !reflect.DeepEqual(authority.events, []string{"reserve", "arm"}) {
		t.Fatalf("old weekly epoch was published as a reset: %v", authority.events)
	}
	after := now.Add(7*24*time.Hour + time.Minute)
	usage.results[0].Windows[quota.Window7Day] = quota.Window{RemainingPct: 100, ResetAtUnix: after.Unix()}
	if err := app.ReconcileSharedResetAttempts(t.Context()); err != nil || backend.consumeCalls != 1 {
		t.Fatalf("reconciling after provider refresh must not send another POST: %v", err)
	}
	if !reflect.DeepEqual(authority.events, []string{"reserve", "arm", "reset"}) || !authority.completedAt.Equal(after) {
		t.Fatalf("did not record changed provider epoch: %v at %s", authority.events, authority.completedAt)
	}
}

type competingSharedAuthority struct {
	reserved atomic.Bool
}

func (a *competingSharedAuthority) Reserve(_ context.Context, req CodexSharedResetRequest) (CodexSharedResetReservation, error) {
	if req.AccountID != "acct-a" || req.CreditID != "credit-account-a" || req.WeeklyRemaining != 0 {
		return CodexSharedResetReservation{}, errors.New("incorrect recovery request")
	}
	if !a.reserved.CompareAndSwap(false, true) {
		return CodexSharedResetReservation{}, errors.New("claim already owned")
	}
	return CodexSharedResetReservation{ClaimID: "claim", RequestID: "shared-request", AuthorityID: "authority"}, nil
}

func (a *competingSharedAuthority) Arm(context.Context, CodexSharedResetReservation, CodexSharedResetRequest) error {
	return nil
}

func (a *competingSharedAuthority) Complete(context.Context, CodexSharedResetReservation, CodexSharedResetOutcome) error {
	return nil
}

func TestSharedResetConcurrentHostsSendOneProviderRequest(t *testing.T) {
	now := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	authority := &competingSharedAuthority{}
	var backends []*recordingResetBackend
	start := make(chan struct{})
	outcomes := make(chan error, 2)
	type preparedRequest struct {
		app  *CodexResetApp
		plan CodexResetUsePlan
	}
	requests := make([]preparedRequest, 0, 2)
	for range 2 {
		app, backend, usage, _ := completeResetApp(now)
		app.Attempts = newSharedResetTestStore(t)
		app.SharedReset = authority
		usage.results[0].Windows[quota.Window7Day] = quota.Window{ResetAtUnix: now.Add(time.Hour).Unix()}
		plan, err := app.prepareUse(t.Context(), "account-a", "", false)
		if err != nil {
			t.Fatal(err)
		}
		plan.sharedRecovery = true
		backend.consume = codex.ConsumeResetResult{Outcome: codex.ConsumeReset, WindowsReset: 1}
		backend.consumeHook = func() {
			usage.results[0].Windows[quota.Window7Day] = quota.Window{RemainingPct: 100, ResetAtUnix: now.Add(7 * 24 * time.Hour).Unix()}
		}
		backends = append(backends, backend)
		requests = append(requests, preparedRequest{app, plan})
	}
	for _, req := range requests {
		go func() {
			<-start
			_, err := req.app.executeUse(t.Context(), req.plan, false)
			outcomes <- err
		}()
	}
	close(start)
	first, second := <-outcomes, <-outcomes
	if (first == nil) == (second == nil) || backends[0].consumeCalls+backends[1].consumeCalls != 1 {
		t.Fatalf("expected one logical redemption across distinct journals, outcomes %v and %v, calls %d+%d", first, second, backends[0].consumeCalls, backends[1].consumeCalls)
	}
}

func TestSharedResetReportsDefinitiveRejectionWithoutPublishingRefill(t *testing.T) {
	app, backend, _, _ := completeResetApp(time.Now())
	app.Attempts = newSharedResetTestStore(t)
	authority := &testSharedResetAuthority{}
	app.SharedReset = authority
	backend.consume = codex.ConsumeResetResult{Outcome: codex.ConsumeNothingToReset}
	plan, err := app.PrepareUse(t.Context(), "account-a", "")
	if err != nil {
		t.Fatal(err)
	}
	if result, err := app.ExecuteUse(t.Context(), plan); err != nil || result.Outcome != codex.ConsumeNothingToReset || backend.consumeCalls != 1 {
		t.Fatalf("provider rejection was not recorded: %+v, calls=%d, %v", result, backend.consumeCalls, err)
	}
	if !reflect.DeepEqual(authority.events, []string{"reserve", "arm", "nothing_to_reset"}) || !authority.completedAt.IsZero() {
		t.Fatalf("provider rejection falsely announced a refill: authority events %v, completion %s", authority.events, authority.completedAt)
	}
}

type peerRecoveryTestAuthority struct {
	testSharedResetAuthority
	views [][]CodexSharedResetPeerClaim
}

func (a *peerRecoveryTestAuthority) ObserveRecovery(context.Context, []codex.AccountKey, time.Time) ([]CodexSharedResetPeerClaim, error) {
	if len(a.views) == 0 {
		return nil, nil
	}
	view := a.views[0]
	a.views = a.views[1:]
	return view, nil
}

func TestSharedRequestContinuesAfterPeerRefillWithoutAnotherRedemption(t *testing.T) {
	now := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	app, backend, usage, _ := completeResetApp(now)
	app.Attempts = newSharedResetTestStore(t)
	dir, fsys := resetAutomationTestDir(t)
	app.Schedule = codex.NewResetAutomationStore(fsys, filepath.Join(dir, "state", "schedule.json"))
	previous := now.Add(time.Hour)
	refilled := now.Add(quota.PeriodFor(quota.Window7Day))
	active := CodexSharedResetPeerClaim{AccountKey: "account-a", RequestID: "peer-request", Active: true, BeforeResetAt: previous}
	finished := active
	finished.Active, finished.WeeklyResetAt = false, refilled
	app.SharedReset = &peerRecoveryTestAuthority{views: [][]CodexSharedResetPeerClaim{{active}, {finished}}}
	usage.results[0].Windows[quota.Window7Day] = quota.Window{RemainingPct: 100, ResetAtUnix: refilled.Unix()}
	var routingNotices int
	var applied []desktopnotify.Event
	app.Notify = func(_ context.Context, event desktopnotify.Event) {
		if event.Kind == desktopnotify.CreditApplied {
			applied = append(applied, event)
		}
	}
	app.AfterReset = func(_ context.Context, key codex.AccountKey, requestID string) error {
		if key != "account-a" || requestID != "peer-request" {
			return errors.New("wrong account or claim")
		}
		routingNotices++
		return nil
	}
	got, err := app.RedeemScheduledReset(t.Context(), []codex.AccountKey{"account-a"})
	if err != nil || got != "account-a" || routingNotices != 1 || backend.consumeCalls != 0 {
		t.Fatalf("peer recovery = %q, %v; routing=%d provider=%d", got, err, routingNotices, backend.consumeCalls)
	}
	if len(applied) != 1 || applied[0].Key != "peer-request" || applied[0].Body != "a@example.com" {
		t.Fatalf("peer notifications = %+v", applied)
	}
}

func TestSharedRequestRejectsUncorroboratedPeerRefill(t *testing.T) {
	now := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	app, backend, _, _ := completeResetApp(now)
	app.Attempts = newSharedResetTestStore(t)
	dir, fsys := resetAutomationTestDir(t)
	app.Schedule = codex.NewResetAutomationStore(fsys, filepath.Join(dir, "state", "schedule.json"))
	unconfirmed := CodexSharedResetPeerClaim{
		AccountKey: "account-a", RequestID: "peer-request", BeforeResetAt: now.Add(time.Hour),
		WeeklyResetAt: now.Add(5 * time.Hour),
	}
	app.SharedReset = &peerRecoveryTestAuthority{views: [][]CodexSharedResetPeerClaim{{unconfirmed}}}
	app.AfterReset = func(context.Context, codex.AccountKey, string) error {
		t.Error("reported a peer refill without corroborating the epoch")
		return nil
	}
	app.Notify = func(_ context.Context, event desktopnotify.Event) {
		if event.Kind == desktopnotify.CreditApplied {
			t.Error("sent a desktop alert for an uncorroborated peer refill")
		}
	}
	got, err := app.RedeemScheduledReset(t.Context(), []codex.AccountKey{"account-a"})
	if err != nil || got != "" || backend.consumeCalls != 0 {
		t.Fatalf("uncorroborated peer refill = %q, %v; provider=%d", got, err, backend.consumeCalls)
	}
}
