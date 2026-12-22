package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/jacobcxdev/cq/internal/app"
	"github.com/jacobcxdev/cq/internal/history"
	codex "github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/quota"
	"github.com/jacobcxdev/cq/internal/testutil"
)

// This provider owns both the balance read during preflight and the quota
// gate on the loopback upstream. Only a successful, identified redemption
// lets the original request reach that upstream again.
type agreementResetProvider struct {
	now      time.Time
	accounts []*agreementResetAccount
}

type agreementResetAccount struct {
	account  codex.ResetAccount
	credit   codex.ResetCredit
	weekly   quota.Window
	short    quota.Window
	receipts []string
	onRefill func()
}

func (p *agreementResetProvider) Now() time.Time { return p.now }

func (p *agreementResetProvider) Snapshot(context.Context) (codex.ResetAccountSnapshot, error) {
	var snapshot codex.ResetAccountSnapshot
	for _, item := range p.accounts {
		account := item.account
		snapshot.Accounts = append(snapshot.Accounts, account)
		snapshot.Inventory.Accounts = append(snapshot.Inventory.Accounts, codex.LogicalAccount{
			Key: account.AccountKey, Identity: codex.AccountIdentity{AccountID: account.AccountID},
		})
	}
	return snapshot, nil
}

func (p *agreementResetProvider) ListCredits(_ context.Context, account codex.ResetAccount) (codex.ResetCreditInventory, error) {
	for _, item := range p.accounts {
		if item.account.AccountKey == account.AccountKey && len(item.receipts) == 0 {
			return codex.ResetCreditInventory{AvailableCount: 1, Credits: []codex.ResetCredit{item.credit}}, nil
		}
	}
	return codex.ResetCreditInventory{}, nil
}

func (p *agreementResetProvider) Fetch(context.Context, time.Time) ([]quota.Result, error) {
	var rows []quota.Result
	for _, item := range p.accounts {
		windows := map[quota.WindowName]quota.Window{quota.Window7Day: item.weekly}
		if item.short.ResetAtUnix != 0 {
			windows[quota.Window5Hour] = item.short
		}
		rows = append(rows, quota.Result{Status: quota.StatusOK, AccountKey: string(item.account.AccountKey),
			AccountID: item.account.AccountID, RateLimitTier: "codex_pro_1x", Windows: windows})
	}
	return rows, nil
}

func (p *agreementResetProvider) Consume(_ context.Context, account codex.ResetAccount, creditID, requestID string) (codex.ConsumeResetResult, error) {
	for _, item := range p.accounts {
		if item.account.AccountKey != account.AccountKey || item.credit.ID != creditID {
			continue
		}
		item.receipts = append(item.receipts, requestID)
		if len(item.receipts) != 1 || requestID != codex.ResetIdempotencyKey(account.AccountKey, creditID) {
			break
		}
		item.weekly = quota.Window{RemainingPct: 100, ResetAtUnix: p.now.Add(7 * 24 * time.Hour).Unix()}
		windows := int64(1)
		if item.short.ResetAtUnix != 0 {
			item.short = quota.Window{RemainingPct: 100, ResetAtUnix: p.now.Add(5 * time.Hour).Unix()}
			windows++
		}
		if item.onRefill != nil {
			item.onRefill()
		}
		return codex.ConsumeResetResult{Outcome: codex.ConsumeReset, WindowsReset: windows}, nil
	}
	return codex.ConsumeResetResult{}, fmt.Errorf("unexpected redemption account=%q credit=%q attempt=%q", account.AccountKey, creditID, requestID)
}

func newAgreementResetService(t *testing.T, backend *agreementResetProvider) *app.CodexResetApp {
	t.Helper()
	dir := testutil.PrivateRoot(t)
	state := filepath.Join(dir, "state")
	fs := testutil.PrivateFS(t, state)
	attempts, err := codex.NewResetAttemptStore(fs, dir)
	if err != nil {
		t.Fatal(err)
	}
	schedule := codex.NewResetAutomationStore(fs, filepath.Join(state, "schedule.json"))
	return &app.CodexResetApp{Backend: backend, Usage: backend, Clock: backend, Schedule: schedule, Attempts: attempts}
}

func TestNormalProxyTransportQuotaPlanningAgreement(t *testing.T) {
	for _, transport := range []string{"http", "websocket"} {
		for _, cause := range []string{"weekly depletion", "short window", "announced free refill", "healthy fallback"} {
			t.Run(transport+"/"+cause, func(t *testing.T) {
				scenario := normalTransportGateHTTPAllHardLimit
				if transport == "websocket" {
					scenario = normalTransportGateWSAllApplicationHardLimit
				}
				h := newNormalTransportGateCodexCallerHarness(t, scenario)
				planner := h.httpPlanner
				if transport == "websocket" {
					planner = h.webSocketPlanner
				}
				// The installed transport fixture uses exactly two accounts on
				// the all-limited path. Quota state is subsequently changeable.
				h.backend.scenario = normalTransportGateHTTPSuccess
				h.backend.quotaRejectedAccounts = map[string]bool{"validation-upstream-a": true, "validation-upstream-b": true}
				now := time.Now().UTC()
				expiry := now.Add(21 * 24 * time.Hour)
				account := &agreementResetAccount{
					account: codex.ResetAccount{AccountKey: codexInstalledHTTPValidationAccountA, AccountID: "validation-upstream-a", PlanType: "pro"},
					credit:  codex.ResetCredit{ID: "weekly-credit", Status: codex.ResetCreditAvailable, ResetType: codex.ResetTypeCodexRateLimits, GrantedAt: now.Add(-time.Hour), ExpiresAt: &expiry},
					weekly:  quota.Window{RemainingPct: 30, ResetAtUnix: now.Add(6 * 24 * time.Hour).Unix()},
					short:   quota.Window{RemainingPct: 100, ResetAtUnix: now.Add(4 * time.Hour).Unix()},
					onRefill: func() {
						h.backend.mu.Lock()
						defer h.backend.mu.Unlock()
						delete(h.backend.quotaRejectedAccounts, "validation-upstream-a")
					},
				}
				backend := &agreementResetProvider{now: now, accounts: []*agreementResetAccount{account}}
				service := newAgreementResetService(t, backend)
				schedule := service.Schedule
				for _, change := range []app.CodexResetScheduleChange{{Action: "mode", Mode: codex.ResetAutomationAdaptive}, {Action: "enable"}} {
					plan, err := service.PrepareSchedule(t.Context(), change)
					if err != nil {
						t.Fatal(err)
					}
					if _, err := service.ApplySchedule(t.Context(), plan); err != nil {
						t.Fatal(err)
					}
				}
				state, err := schedule.Load()
				if err != nil || len(state.Entries) != 1 || state.Entries[0].At == nil || !state.Entries[0].At.After(now) || !state.FreshAdaptivePlan(now) {
					t.Fatalf("adaptive worker did not plan a conditional recovery: entries=%+v err=%v", state.Entries, err)
				}
				account.weekly.RemainingPct = 0
				switch cause {
				case "short window":
					account.short.RemainingPct = 0
					account.weekly.RemainingPct = 25
				case "announced free refill":
					service.AnnouncedReset = func(context.Context, time.Time) time.Time { return now.Add(time.Hour) }
				case "healthy fallback":
					delete(h.backend.quotaRejectedAccounts, "validation-upstream-b")
				}
				service.AfterReset = func(ctx context.Context, key codex.AccountKey, id string) error {
					rows, err := backend.Fetch(ctx, time.Now())
					if err != nil {
						return err
					}
					planner.Capacity.ObserveLivePositiveQuotaSnapshot(planner.Capacity.NewObservationStream(), key, QuotaSnapshot{FetchedAt: time.Now(), Result: rows[0]})
					_, err = h.continuity.RedistributeTaskAffinitiesForReset(ctx, key, id)
					return err
				}
				planner.RecoverScheduledQuota = func(ctx context.Context, keys []codex.AccountKey) bool {
					key, err := service.RedeemScheduledReset(ctx, keys)
					return err == nil && key != "" && planner.Capacity.Capacity(key, CapacityBucketBase).State == CapacityPositive
				}
				redeem := cause == "weekly depletion"
				served := redeem || cause == "healthy fallback"
				timeout := 5 * time.Second
				if redeem {
					// Allow the scheduled refill budget for two rejections, durable redemption, and replay.
					timeout = 12 * time.Second
				}
				receiptKind := "http"
				if transport == "http" {
					meta := CodexTurnMetadata{SessionID: "agreement-session", ThreadID: "agreement-thread", TurnID: "agreement-turn", RequestKind: CodexRequestTurn}
					code, body := normalTransportGateHTTPCallWithTimeout(t, h, normalTransportGateHTTPBody(t, meta), timeout)
					if served && (code != http.StatusOK || !bytes.Contains(body, []byte("response.completed"))) {
						t.Fatalf("recovered response = %d %s", code, body)
					}
					if !served && code != http.StatusTooManyRequests {
						t.Fatalf("protected response = %d %s", code, body)
					}
				} else {
					receiptKind = "websocket_frame"
					connection := normalTransportGateWebSocket(t, h)
					defer connection.Close()
					if err := connection.WriteMessage(websocket.TextMessage, normalTransportGateWSFrame("agreement-turn", "")); err != nil {
						t.Fatal(err)
					}
					if served {
						normalTransportGateReadWSCompletionWithTimeout(t, connection, timeout)
					} else {
						normalTransportGateReadWSFinalProviderFailure(t, connection, http.StatusTooManyRequests)
					}
				}
				// Reload the durable result after the request. The two rejected
				// attempts are the same logical demand as the successful replay.
				saved, err := codex.NewResetAutomationStore(schedule.FS, schedule.Path).Load()
				if err != nil {
					t.Fatal(err)
				}
				wire := normalTransportGateReceipts(h.backend.snapshot(), receiptKind)
				if redeem {
					if len(account.receipts) != 1 || len(wire) != 3 || saved.Entries[0].State != codex.ResetAutomationCompleted ||
						wire[0].accountID != "validation-upstream-a" || wire[1].accountID != "validation-upstream-b" || wire[2].accountID != wire[0].accountID || wire[2].payload != wire[0].payload {
						t.Fatalf("failed to replay original request on redeemed account; consumes=%v entry=%+v upstream=%+v", account.receipts, saved.Entries[0], wire)
					}
				} else if len(account.receipts) != 0 || len(wire) != 2 || wire[0].accountID != "validation-upstream-a" ||
					wire[1].accountID != "validation-upstream-b" || wire[0].payload != wire[1].payload || saved.Revision != state.Revision {
					t.Fatalf("protected credit changed or request replayed; consumes=%v revisions=%d/%d upstream=%+v", account.receipts, state.Revision, saved.Revision, wire)
				}
			})
		}
	}
}

type agreementResetRates history.RateEstimates

func (r agreementResetRates) UpdateAndGetEstimates(context.Context, map[string][]quota.Result, int64) (history.BurnRates, history.RateEstimates, error) {
	return nil, history.RateEstimates(r), nil
}

func TestNormalProxyHTTPWeeklyPortfolioOrder(t *testing.T) {
	h := newNormalTransportGateCodexCallerHarness(t, normalTransportGateHTTPAllHardLimit)
	h.backend.scenario = normalTransportGateHTTPSuccess
	now := time.Now().UTC()
	expiry := now.Add(48 * time.Hour)
	natural := now.Add(5 * 24 * time.Hour)
	backend := &agreementResetProvider{now: now}
	rates := agreementResetRates{}
	for _, entry := range []struct {
		key       codex.AccountKey
		id        string
		remaining int
	}{
		{codexInstalledHTTPValidationAccountA, "validation-upstream-a", 70},
		{codexInstalledHTTPValidationAccountB, "validation-upstream-b", 20},
	} {
		account := &agreementResetAccount{
			account: codex.ResetAccount{AccountKey: entry.key, AccountID: entry.id, PlanType: "pro"},
			credit:  codex.ResetCredit{ID: "same-grant", Status: codex.ResetCreditAvailable, ResetType: codex.ResetTypeCodexRateLimits, GrantedAt: now.Add(-time.Hour), ExpiresAt: &expiry},
			weekly:  quota.Window{RemainingPct: entry.remaining, ResetAtUnix: natural.Unix()},
		}
		backend.accounts = append(backend.accounts, account)
		rate := 24.0 / (24 * time.Hour).Seconds()
		rates[history.BurnRateKey{ProviderID: "codex", AccountKey: entry.id, Window: string(quota.Window7Day)}] = history.RateEstimate{RatePctPerS: rate, RecentRatePctPerS: &rate, Samples: 6, LastSeenUnix: now.Unix()}
	}
	large, small := backend.accounts[0], backend.accounts[1]
	service := newAgreementResetService(t, backend)
	service.History = rates
	enable, err := service.PrepareSchedule(t.Context(), app.CodexResetScheduleChange{Action: "accept", Mode: codex.ResetAutomationAdaptive})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.ApplySchedule(t.Context(), enable); err != nil {
		t.Fatal(err)
	}
	// Each request uses a new session with full input. Its upstream receipt
	// identifies the actual account admitted by the normal proxy handler.
	checkRequest := func(session string, cyber bool, want string) {
		t.Helper()
		meta := CodexTurnMetadata{SessionID: session, ThreadID: session, TurnID: session, RequestKind: CodexRequestTurn}
		body := normalTransportGateHTTPBody(t, meta)
		if cyber {
			var request map[string]any
			if err := json.Unmarshal(body, &request); err != nil {
				t.Fatal(err)
			}
			request["access_programs"] = map[string]string{"cyber": "daybreak_blue"}
			body, err = json.Marshal(request)
			if err != nil {
				t.Fatal(err)
			}
		}
		before := len(normalTransportGateReceipts(h.backend.snapshot(), "http"))
		status, result := normalTransportGateHTTPCall(t, h, body)
		wire := normalTransportGateReceipts(h.backend.snapshot(), "http")
		if status != http.StatusOK || !bytes.Contains(result, []byte("response.completed")) || len(wire) != before+1 {
			t.Fatalf("%s status=%d, body=%s, upstream attempts=%d", session, status, result, len(wire)-before)
		}
		if wire[before].accountID != want {
			t.Errorf("%s reached %q, want %q", session, wire[before].accountID, want)
		}
	}

	runWorker := func(check func()) {
		t.Helper()
		stepped := make(chan error, 1)
		worker := NewCodexResetScheduler(func(ctx context.Context) error {
			err := service.StepSchedule(ctx)
			select {
			case stepped <- err:
			default:
			}
			return err
		}, backend.Now)
		worker.LoadSchedule = service.Schedule.Load
		gate := NewRuntimeUpgradeAdmission()
		if err := worker.Activate(t.Context(), gate); err != nil {
			t.Fatal(err)
		}
		defer worker.Stop()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		select {
		case err := <-stepped:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		if err := gate.AwaitQuiescence(ctx); err != nil {
			t.Fatal(err)
		}
		ledger := h.httpPlanner.Capacity
		ledger.ResetCreditExpiry = worker.CreditExpiry
		ledger.WeeklyRoutePriority = worker.WeeklyRoutePriority
		rows, err := backend.Fetch(ctx, backend.Now())
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			ledger.ObserveLivePositiveQuotaSnapshot(ledger.NewObservationStream(), codex.AccountKey(row.AccountKey), QuotaSnapshot{FetchedAt: time.Now(), Result: row})
		}
		check()
	}

	runWorker(func() {
		checkRequest("before-redemption", false, small.account.AccountID)
		policy := RoutingPolicyV2{SchemaVersion: 2, AuthorityGeneration: 1, RoutingGeneration: 1, EffectiveGeneration: 1, Pools: []AccountPoolV2{{ID: testPoolIDA, Name: "Cyber", Members: []codex.AccountKey{large.account.AccountKey}}}}
		eligibility := NewCyberEligibilityStore(&RoutingPolicyStore{current: &policy})
		eligibility.ReplaceAccount(small.account.AccountKey, map[string]map[string]CyberAccessState{"gpt-5.6-sol": {"daybreak_blue": CyberAccessIneligible}})
		eligibility.ReplaceAccount(large.account.AccountKey, map[string]map[string]CyberAccessState{"gpt-5.6-sol": {"daybreak_blue": CyberAccessEligible}})
		h.httpPlanner.CyberEligibility = eligibility
		h.httpPlanner.SessionPolicy = NewSessionPolicyResolver(make([]byte, 32), policy)
		h.httpPlanner.DispatchPermits = &sessionPolicyPermitRecorder{}
		checkRequest("cyber-limited-to-large", true, large.account.AccountID)
	})

	small.weekly.RemainingPct = 0
	use, err := service.PrepareUse(t.Context(), string(small.account.AccountKey), small.credit.ID)
	if err != nil {
		t.Fatal(err)
	}
	redeemed, err := service.ExecuteUse(t.Context(), use)
	if err != nil || redeemed.Outcome != codex.ConsumeReset || len(small.receipts) != 1 || len(large.receipts) != 0 {
		t.Fatalf("redeem smaller account: %+v, err=%v, receipts=%v/%v", redeemed, err, small.receipts, large.receipts)
	}
	runWorker(func() {
		checkRequest("after-redemption", false, large.account.AccountID)
	})
}

func TestCodexNormalTransportWaitsForScheduledWeeklyRefill(t *testing.T) {
	for _, transport := range []string{"http", "websocket"} {
		t.Run(transport, func(t *testing.T) {
			t.Parallel()
			scenario := normalTransportGateHTTPAllHardLimit
			if transport == "websocket" {
				scenario = normalTransportGateWSAllApplicationHardLimit
			}
			h := newNormalTransportGateCodexCallerHarness(t, scenario)
			h.backend.mu.Lock()
			h.backend.scenario = normalTransportGateHTTPSuccess
			h.backend.quotaRejectedAccounts = map[string]bool{"validation-upstream-a": true, "validation-upstream-b": true}
			h.backend.mu.Unlock()
			now := time.Now()
			a, b := codexInstalledHTTPValidationAccountA, codexInstalledHTTPValidationAccountB
			ledger := h.httpPlanner.Capacity
			for _, account := range []codex.AccountKey{a, b} {
				zero := resetTestSnapshot(now, quota.Window7Day, 0)
				weekly := zero.Result.Windows[quota.Window7Day]
				weekly.ResetAtUnix = now.Add(6 * 24 * time.Hour).Unix()
				zero.Result.Windows[quota.Window7Day] = weekly
				ledger.ObserveLivePositiveQuotaSnapshot(ledger.NewObservationStream(), account, zero)
			}
			at := now.Add(3 * time.Second)
			state := codex.ResetAutomationState{Enabled: true, Mode: codex.ResetAutomationFixed, Entries: []codex.ResetAutomationEntry{
				{AccountKey: b, CreditID: "weekly-credit", Pinned: true, At: &at, State: codex.ResetAutomationPending},
			}}
			state.Mode = codex.ResetAutomationAdaptive
			state.Entries[0].Pinned = false
			state.PlanValid = true
			if transport == "websocket" {
				until := now.Add(time.Minute)
				state.LastReplanAt, state.NextReplanAt = &now, &until
				state.SharedPlan = &quota.SharedResetPlanStatus{Revision: 1, Owner: "peer", AsOf: now, ExpiresAt: until}
			} else {
				// Exact projected exhaustion has just asked the running worker
				// for another plan. An already eligible refill remains close.
				last := now.Add(-5 * time.Minute)
				state.LastReplanAt, state.NextReplanAt = &last, &now
			}
			var published bool
			scheduler := NewCodexResetScheduler(func(context.Context) error {
				if published || time.Now().Before(at) {
					return nil
				}
				published = true
				h.backend.mu.Lock()
				delete(h.backend.quotaRejectedAccounts, "validation-upstream-b")
				h.backend.mu.Unlock()
				ledger.ObserveLivePositiveQuotaSnapshot(ledger.NewObservationStream(), b, resetTestSnapshot(time.Now(), quota.Window7Day, 100))
				entry := state.Entries[0]
				entry.State, entry.Outcome, entry.UpdatedAt = codex.ResetAutomationCompleted, codex.ConsumeReset, time.Now()
				state.Entries = []codex.ResetAutomationEntry{entry}
				return nil
			}, time.Now)
			initial := make(chan struct{})
			scheduler.LoadRefillSchedule = func() (codex.ResetAutomationState, error) {
				select {
				case <-initial:
				default:
					close(initial)
				}
				return state, nil
			}
			if err := scheduler.Activate(t.Context(), NewRuntimeUpgradeAdmission()); err != nil {
				t.Fatal(err)
			}
			defer scheduler.Stop()
			<-initial
			if transport == "http" {
				h.httpPlanner.ResetScheduler = scheduler
				meta := CodexTurnMetadata{SessionID: "wait-session", ThreadID: "wait-thread", TurnID: "wait-turn", RequestKind: CodexRequestTurn}
				status, body := normalTransportGateHTTPCallWithTimeout(t, h, normalTransportGateHTTPBody(t, meta), 12*time.Second)
				if status != http.StatusOK || !bytes.Contains(body, []byte("response.completed")) {
					t.Fatalf("held HTTP/SSE request = %d %s", status, body)
				}
			} else {
				h.webSocketPlanner.ResetScheduler = scheduler
				connection := normalTransportGateWebSocket(t, h)
				defer connection.Close()
				if err := connection.WriteMessage(websocket.TextMessage, normalTransportGateWSFrame("wait-turn", "")); err != nil {
					t.Fatal(err)
				}
				normalTransportGateReadWSCompletionWithTimeout(t, connection, 12*time.Second)
			}
			kind := "http"
			if transport == "websocket" {
				kind = "websocket_frame"
			}
			wire := normalTransportGateReceipts(h.backend.snapshot(), kind)
			if len(wire) != 3 || wire[2].accountID != "validation-upstream-b" || wire[2].payload != wire[0].payload || time.Now().Before(at) {
				t.Fatalf("request did not wait for the scheduled account: %+v", wire)
			}
		})
	}
}
