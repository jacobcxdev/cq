package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/app"
	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/output"
	"github.com/jacobcxdev/cq/internal/provider"
	codex "github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/proxy"
	"github.com/jacobcxdev/cq/internal/quota"
	"github.com/jacobcxdev/cq/internal/resetcoord"
)

func TestSharedResetAgreementPCTakesOverAndArchivesReceipt(t *testing.T) {
	s := newSharedResetAgreement(t)
	mac, pc := s.devices(t, 30, 20)
	if err := mac.deps.App.StepSchedule(t.Context()); err != nil {
		t.Fatal(err)
	}
	s.after(time.Second, mac, pc)
	if err := pc.deps.App.StepSchedule(t.Context()); err != nil {
		t.Fatal(err)
	}
	a := s.views(t, mac, "mac", quota.PaceSlowDown, 75)
	b := s.views(t, pc, "mac", quota.PaceSlowDown, 75)
	if a != b {
		t.Fatalf("published revisions disagree: Mac %d, PC %d", a, b)
	}
	s.after(36*time.Hour, mac, pc)
	s.remaining(pc, 0)
	resetAt := s.now.Add(7 * 24 * time.Hour)
	pc.backend.consumeFunc = func(id string) (codex.ConsumeResetResult, error) {
		if id != "cq-reset-shared-v1-"+s.grant {
			t.Errorf("provider request ID did not follow the physical grant: %q", id)
		}
		s.refill(pc, resetAt)
		return codex.ConsumeResetResult{Outcome: codex.ConsumeReset, WindowsReset: 1}, nil
	}
	account := pc.backend.snapshot.Accounts[0].AccountKey
	recovered, err := pc.deps.App.RedeemScheduledReset(t.Context(), []codex.AccountKey{account})
	if err != nil || recovered != account || pc.backend.consumeCalls != 1 || mac.backend.consumeCalls != 0 {
		t.Fatalf("Windows recovery = %q, %v, provider POSTs Mac=%d PC=%d", recovered, err, mac.backend.consumeCalls, pc.backend.consumeCalls)
	}
	s.after(time.Second, mac, pc)
	s.refill(mac, resetAt)
	if err := mac.deps.App.StepSchedule(t.Context()); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	claim, planner := s.claim, s.state.Lease.Device
	s.mu.Unlock()
	if planner != "pc" || claim.Account != s.account || claim.Grant != s.grant || claim.Outcome != resetcoord.Applied || claim.ResultResetAt != resetAt.Unix() {
		t.Fatalf("takeover lost confirmed grant or physical epoch: planner=%s claim=%+v", planner, claim)
	}

	if err := pc.deps.App.StepSchedule(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, device := range []*agreementPortfolio{mac, pc} {
		key := device.backend.snapshot.Accounts[0].AccountKey
		schedule, err := codex.NewResetAutomationStore(fsutil.OSFileSystem{}, device.deps.App.Schedule.Path).Load()
		if err != nil {
			t.Fatal(err)
		}
		record := schedule.Entry(s.grant)
		if record == nil || record.AccountKey != key || record.CreditID != "credit-1" || !record.Terminal() || record.Outcome != codex.ConsumeReset {
			t.Fatalf("device %s failed to archive the original grant: %+v", key, record)
		}
	}
}

func TestSharedNeedFollowsThePlannerAcrossDevices(t *testing.T) {
	s := newSharedResetAgreement(t)
	mac, pc := s.devices(t, 30, 20)
	original := needLocalDependencies
	t.Cleanup(func() { needLocalDependencies = original })
	needLocalDependencies = func() (codexResetsDependencies, error) { return pc.deps, nil }
	if err := mac.deps.App.StepSchedule(t.Context()); err != nil {
		t.Fatal(err)
	}
	start := s.now
	if err := runNeed(t.Context(), NeedCmd{Load: "2x", Duration: []string{"2h"}}, true); err != nil {
		t.Fatal(err)
	}
	s.after(time.Second, mac, pc)
	for _, host := range []*agreementPortfolio{mac, pc} {
		if err := host.deps.App.StepSchedule(t.Context()); err != nil {
			t.Fatal(err)
		}
		state, err := host.deps.App.Schedule.Load()
		if err != nil || state.DemandHint == nil || state.WeeklyPlan == nil ||
			!state.WeeklyPlan.HintUntil.Equal(start.Add(2*time.Hour)) || state.DemandHint.Multiplier != 2 {
			t.Fatalf("shared hint did not reach both machines: %+v, %v", state.SharedPlan, err)
		}
	}
	// The follower acquires the lease and the old frozen burn remains unchanged.
	s.after(46*time.Second, mac, pc)
	s.remaining(pc, 29)
	s.remaining(mac, 29)
	if err := pc.deps.App.StepSchedule(t.Context()); err != nil {
		t.Fatal(err)
	}
	state, err := pc.deps.App.Schedule.Load()
	if err != nil || state.SharedPlan.Owner != "pc" || state.DemandHint == nil ||
		math.Abs(state.DemandHint.ReferenceRate-20/(24*time.Hour).Seconds()) > 1e-12 ||
		!state.WeeklyPlan.HintUntil.Equal(start.Add(2*time.Hour)) {
		t.Fatalf("hint was lost or recaptured after takeover: %+v, %v", state.SharedPlan, err)
	}
	if err := runNeed(t.Context(), NeedCmd{Load: "clear"}, true); err != nil {
		t.Fatal(err)
	}
	if err := pc.deps.App.StepSchedule(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := mac.deps.App.StepSchedule(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, host := range []*agreementPortfolio{mac, pc} {
		state, err := host.deps.App.Schedule.Load()
		if err != nil || state.DemandHint != nil || state.WeeklyPlan == nil || !state.WeeklyPlan.HintUntil.IsZero() {
			t.Fatalf("clear did not replan both machines: %+v, %v", state.SharedPlan, err)
		}
		if host.backend.consumeCalls != 0 {
			t.Fatal("a workload hint spent a credit before depletion")
		}
	}
}

func TestSharedResetAgreementTimeoutDoesNotPermitASecondProviderPOST(t *testing.T) {
	s := newSharedResetAgreement(t)
	mac, pc := s.devices(t, 0, 20)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	dispatched := make(chan struct{})
	providerLost := make(chan struct{})
	macDone := make(chan error, 1)
	mac.backend.consumeFunc = func(string) (codex.ConsumeResetResult, error) {
		close(dispatched)
		select {
		case <-providerLost:
		case <-ctx.Done():
		}
		return codex.ConsumeResetResult{}, errSharedResetSimulatedTimeout
	}
	go func() { macDone <- mac.deps.App.StepSchedule(ctx) }()
	select {
	case <-dispatched:
	case err := <-macDone:
		t.Fatalf("Mac failed before ambiguous provider POST: %v", err)
	case <-ctx.Done():
		t.Fatal("Mac did not reach provider POST")
	}
	account := pc.backend.snapshot.Accounts[0].AccountKey
	recovered, _ := pc.deps.App.RedeemScheduledReset(ctx, []codex.AccountKey{account})
	close(providerLost)
	if recovered != "" || pc.backend.consumeCalls != 0 {
		t.Fatalf("PC bypassed a provider POST already in flight: result=%q requests=%d", recovered, pc.backend.consumeCalls)
	}
	select {
	case err := <-macDone:
		if err == nil || mac.backend.consumeCalls != 1 {
			t.Fatalf("Mac must submit one ambiguous POST: %v (calls=%d)", err, mac.backend.consumeCalls)
		}
	case <-ctx.Done():
		t.Fatal("Mac did not record the ambiguous outcome")
	}
	s.after(time.Minute+time.Second, mac, pc)
	_, _ = pc.deps.App.RedeemScheduledReset(t.Context(), []codex.AccountKey{account})
	_, _ = mac.deps.App.RedeemScheduledReset(t.Context(), []codex.AccountKey{mac.backend.snapshot.Accounts[0].AccountKey})
	s.mu.Lock()
	claim, planner := s.claim, s.state.Lease.Device
	s.mu.Unlock()
	if planner != "pc" || pc.backend.consumeCalls != 0 || mac.backend.consumeCalls != 1 || (claim.State != resetcoord.Armed && claim.State != resetcoord.ClaimIndeterminate) {
		t.Fatalf("ambiguous provider receipt must remain exclusive across takeover: planner=%s Mac=%d PC=%d claim=%+v", planner, mac.backend.consumeCalls, pc.backend.consumeCalls, claim)
	}

	pending, err := mac.deps.App.Attempts.Pending(mac.backend.snapshot.Accounts[0].AccountKey)
	if err != nil || len(pending) != 1 || pending[0].Shared == nil || pending[0].Shared.ClaimID != claim.ID ||
		pending[0].Shared.RequestID != claim.RequestID {
		t.Fatalf("lost exact attempt identity after ambiguous dispatch (%d records, %v)", len(pending), err)
	}
}

const sharedAgreementInstance = "agreement-instance"

var errSharedResetSimulatedTimeout = errors.New("provider response lost after dispatch")

type sharedResetAgreement struct {
	mu             sync.Mutex
	now            time.Time
	state          resetcoord.State
	claim          resetcoord.Claim
	account, grant string
	revision       uint64
}

func newSharedResetAgreement(t *testing.T) *sharedResetAgreement {
	t.Helper()
	return &sharedResetAgreement{now: newCodexResetCLIFixture(nil).deps.App.Clock.Now(),
		state: resetcoord.State{InstanceID: sharedAgreementInstance, Policy: resetcoord.Policy{Revision: 1, Enabled: true, AutoEnrol: true}}}
}

func (s *sharedResetAgreement) devices(t *testing.T, remaining, burn int) (*agreementPortfolio, *agreementPortfolio) {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(s.remote))
	t.Cleanup(srv.Close)
	var accounts, grants [2]string
	var devices [2]*agreementPortfolio
	for i, name := range []string{"mac", "pc"} {
		f := newAgreementPortfolio(t, []int{remaining}, []int{burn}, 48*time.Hour, 21*24*time.Hour)
		account := &f.backend.snapshot.Accounts[0]
		logical := &f.backend.snapshot.Inventory.Accounts[0]
		accountKey := codex.AccountKey(name + "-local")
		f.backend.credits[accountKey] = f.backend.credits[account.AccountKey]
		delete(f.backend.credits, account.AccountKey)
		account.AccountKey, logical.Key, f.usage.results[0].AccountKey = accountKey, accountKey, string(accountKey)
		logical.Candidates[0].Ref.AccountKey = accountKey
		ids, err := resetcoord.NewIdentityMap(bytes.Repeat([]byte{12}, 32), f.backend.snapshot.Inventory.Accounts)
		if err != nil {
			t.Fatal(err)
		}
		accounts[i], _ = ids.Account(accountKey)
		grants[i], err = ids.Grant(accountKey, f.backend.credits[accountKey].Credits[0].ID)
		if err != nil {
			t.Fatal(err)
		}
		client, err := resetcoord.New(srv.URL, name+"-fixture", srv.Client())
		if err != nil {
			t.Fatal(err)
		}
		client, err = client.BindInstance(sharedAgreementInstance)
		if err != nil {
			t.Fatal(err)
		}
		service := f.deps.App
		service.Attempts, err = codex.NewResetAttemptStore(fsutil.OSFileSystem{}, filepath.Join(t.TempDir(), "cache"))
		if err != nil {
			t.Fatal(err)
		}
		service.SharedPlanning = app.NewCodexSharedPlanning(client, func(context.Context) (*resetcoord.IdentityMap, error) { return ids, nil })
		service.SharedPlanning.View = service.Schedule
		service.SharedReset = sharedResetRuntime{client: client, instanceID: sharedAgreementInstance,
			identity: func(context.Context) (*resetcoord.IdentityMap, error) { return ids, nil },
			revision: func() (uint64, error) {
				state, err := service.Schedule.Load()
				if err != nil || state.SharedPlan == nil {
					return 0, errors.New("shared schedule revision unavailable")
				}
				return state.SharedPlan.Revision, nil
			},
			identify: func(_ context.Context, request app.CodexSharedResetRequest) (resetcoord.GrantRef, error) {
				grant, err := ids.Grant(request.AccountKey, request.CreditID)
				key, _ := ids.Account(request.AccountKey)
				return resetcoord.GrantRef{Account: key, Grant: grant}, err
			},
		}
		f.deps.SharedHints = app.SharedDemandHints{Client: client}
		f.deps.SharedMode = true
		f.deps.ExecutorStatus = func(context.Context) proxy.CodexResetSchedulerStatus {
			return proxy.CodexResetSchedulerStatus{Running: true, State: "running"}
		}
		devices[i] = f
	}
	if accounts[0] == "" || accounts[0] != accounts[1] || grants[0] == "" || grants[0] != grants[1] {
		t.Fatal("fixture devices do not share the same provider account/grant")
	}
	s.mu.Lock()
	s.account, s.grant = accounts[0], grants[0]
	s.state.Accounts = []string{s.account}
	s.mu.Unlock()
	return devices[0], devices[1]
}

func (s *sharedResetAgreement) after(delta time.Duration, devices ...*agreementPortfolio) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.now = s.now.Add(delta)
	for _, device := range devices {
		device.deps.App.Clock = codexResetCLIClock{s.now}
	}
}

func (s *sharedResetAgreement) remaining(f *agreementPortfolio, balance int) {
	w := f.usage.results[0].Windows[quota.Window7Day]
	w.RemainingPct = balance
	f.usage.results[0].Windows[quota.Window7Day] = w
}

func (s *sharedResetAgreement) refill(f *agreementPortfolio, resetAt time.Time) {
	f.usage.results[0].Windows[quota.Window7Day] = quota.Window{RemainingPct: 100, ResetAtUnix: resetAt.Unix()}
	delete(f.backend.credits, f.backend.snapshot.Accounts[0].AccountKey)
}

func (s *sharedResetAgreement) views(t *testing.T, f *agreementPortfolio, owner string, advice quota.PaceAdvice, target int) uint64 {
	t.Helper()
	f.out.Reset()
	deps := f.deps
	deps.App = &app.CodexResetApp{Clock: f.deps.App.Clock, Backend: f.backend, Schedule: codex.NewResetAutomationStore(fsutil.OSFileSystem{}, f.deps.App.Schedule.Path)}
	if err := runCodexResetScheduleStatus(t.Context(), true, deps); err != nil {
		t.Fatal(err)
	}
	var schedule codexAutomationJSON
	if err := json.Unmarshal(f.out.Bytes(), &schedule); err != nil {
		t.Fatal(err)
	}
	if schedule.SharedPlan == nil || schedule.SharedPlan.State != "current" || schedule.SharedPlan.Owner != owner || schedule.WeeklyPlan == nil ||
		schedule.WeeklyPlan.Advice != advice || schedule.WeeklyPlan.TargetPct == nil || *schedule.WeeklyPlan.TargetPct != target ||
		schedule.WeeklyPlan.Revision != schedule.SharedPlan.Revision {
		t.Fatalf("schedule status wanted shared %s %d%% from %s, got %s", advice, target, owner, f.out.String())
	}
	statusJSON := f.out.String()
	f.out.Reset()
	if err := runCodexResetsRecommend(t.Context(), true, deps); err != nil {
		t.Fatal(err)
	}
	if got := f.out.String(); got != statusJSON {
		t.Fatalf("recommend and schedule status disagree: recommend=%s status=%s", got, statusJSON)
	}
	now := deps.App.Clock.Now()
	runner := app.Runner{
		Clock: deps.App.Clock, History: f.deps.App.History,
		Services: map[provider.ID]provider.Services{provider.Codex: {Usage: f.usage}},
		CodexResetForecast: func(ctx context.Context, now, announced time.Time) map[string]quota.BankedResetForecast {
			return codexResetForecastFrom(ctx, now, announced, deps.App.Schedule, deps.ExecutorStatus)
		},
		CodexSharedResetStatus: func(time.Time) *quota.SharedResetPlanStatus { return schedule.SharedPlan },
	}
	report, err := runner.BuildReport(t.Context(), app.RunRequest{Providers: []provider.ID{provider.Codex}, Refresh: true})
	if err != nil {
		t.Fatal(err)
	}
	var tty, wire bytes.Buffer
	if err := (&output.TTYRenderer{W: &tty, Now: now}).Render(t.Context(), report); err != nil {
		t.Fatal(err)
	}
	if err := (&output.JSONRenderer{W: &wire}).Render(t.Context(), report); err != nil {
		t.Fatal(err)
	}
	var main app.Report
	if err := json.Unmarshal(wire.Bytes(), &main); err != nil {
		t.Fatal(err)
	}
	plan := main.Providers[0].Aggregate.Windows[quota.Window7Day].WeeklyPlan
	text := output.SharedResetStatusSummary(*schedule.SharedPlan, now)
	if plan == nil || plan.Revision != schedule.WeeklyPlan.Revision || plan.Advice != advice ||
		plan.TargetPct == nil || *plan.TargetPct != target || !strings.Contains(tty.String(), text) ||
		!strings.Contains(tty.String(), fmt.Sprintf("%d%% of current burn", target)) {
		t.Errorf("main and schedule disagree: schedule=%+v main=%+v and TTY %s", schedule.WeeklyPlan, plan, tty.String())
	}
	return schedule.WeeklyPlan.Revision
}

// This HTTPS fixture deliberately implements only the boundaries these tests
// observe. Coordinator persistence and contention get separate Worker tests.
func (s *sharedResetAgreement) remote(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now.Unix()
	device := strings.TrimSuffix(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), "-fixture")
	if device != "mac" && device != "pc" {
		w.WriteHeader(401)
		return
	}
	var response any
	invalid := func() { w.WriteHeader(409) }
	switch r.URL.Path {
	case "/v1/state":
	case "/v1/hint":
		var request resetcoord.HintRequest
		if json.NewDecoder(r.Body).Decode(&request) != nil || request.PolicyRevision != s.state.Policy.Revision {
			invalid()
			return
		}
		s.state.Policy.Revision++
		s.state.Hint, s.state.Plan = request.Hint, nil
	case "/v1/observations":
		var request resetcoord.ObserveRequest
		if json.NewDecoder(r.Body).Decode(&request) != nil || request.Sequence > 1<<53-1 || len(request.Accounts) != 1 || request.Accounts[0].Account != s.account {
			invalid()
			return
		}
		record := request.Accounts[0]
		material := len(s.state.Observations) == 0
		if !material {
			previous := s.state.Observations[0]
			previous.ObservedAt = record.ObservedAt
			material = !reflect.DeepEqual(previous, record)
		}
		if material {
			s.state.ObservationGeneration++
		}
		s.state.Observations = request.Accounts
	case "/v1/lease":
		if lease := s.state.Lease; lease != nil && lease.Device != device && lease.ExpiresAt > now {
			invalid()
			return
		}
		term := uint64(1)
		if s.state.Lease != nil {
			term = s.state.Lease.Term
			if s.state.Lease.ExpiresAt <= now {
				term++
			}
		}
		s.state.Lease = &resetcoord.Lease{Device: device, Term: term, ExpiresAt: now + 45}
	case "/v1/plan":
		var request resetcoord.PublishRequest
		if json.NewDecoder(r.Body).Decode(&request) != nil || s.state.Lease == nil || s.state.Lease.Device != device ||
			request.Term != s.state.Lease.Term || request.ObservationGeneration != s.state.ObservationGeneration || request.PolicyRevision != s.state.Policy.Revision {
			invalid()
			return
		}
		s.revision++
		balances := make(map[string]float64, len(s.state.Observations))
		for _, observed := range s.state.Observations {
			balances[observed.Account] = observed.Remaining
		}
		s.state.Plan = &resetcoord.Plan{PublishRequest: request, Balances: balances, Revision: s.revision, Device: device}
	case "/v1/reserve":
		var request resetcoord.ReserveRequest
		if json.NewDecoder(r.Body).Decode(&request) != nil || s.claim.ID != "" || s.state.Plan == nil || request.Revision != s.state.Plan.Revision ||
			request.Account != s.account || request.Grant != s.grant {
			invalid()
			return
		}
		for _, action := range s.state.Plan.Actions {
			if action.Account != s.account || action.Grant != s.grant {
				continue
			}
			s.claim = resetcoord.Claim{ID: "claim-1", Account: s.account, Grant: s.grant, Device: device, State: resetcoord.Reserved,
				RequestID: request.RequestID, ExpiresAt: now + 20, ResetAt: action.ResetAt}
			break
		}
		if s.claim.ID == "" {
			invalid()
			return
		}
		response = map[string]resetcoord.Claim{"claim": s.claim}
	case "/v1/arm":
		var request resetcoord.ArmRequest
		if json.NewDecoder(r.Body).Decode(&request) != nil || request.ClaimID != s.claim.ID || s.claim.Device != device ||
			s.claim.State != resetcoord.Reserved || request.ResetAt != s.claim.ResetAt || request.Remaining != 0 {
			invalid()
			return
		}
		s.claim.State = resetcoord.Armed
		response = map[string]resetcoord.Claim{"claim": s.claim}
	case "/v1/complete":
		var request resetcoord.CompleteRequest
		if json.NewDecoder(r.Body).Decode(&request) != nil || request.ClaimID != s.claim.ID || s.claim.Device != device ||
			s.claim.State != resetcoord.Armed || request.Outcome != resetcoord.Applied || request.ResetAt <= now {
			invalid()
			return
		}
		s.claim.State, s.claim.Outcome, s.claim.ResultResetAt, s.claim.CompletedAt = resetcoord.Completed, request.Outcome, request.ResetAt, now
		s.state.Observations = nil
		s.state.ObservationGeneration++
		response = map[string]resetcoord.Claim{"claim": s.claim}
	default:
		w.WriteHeader(404)
		return
	}
	if response == nil {
		view := s.state
		view.Now, view.Device = now, device
		if s.claim.ID != "" {
			view.Claims = []resetcoord.Claim{s.claim}
		}
		response = view
	}
	w.Header().Set("CQ-Reset-Instance", sharedAgreementInstance)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(response)
}
