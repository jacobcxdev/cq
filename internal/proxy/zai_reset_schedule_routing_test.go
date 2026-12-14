package proxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/history"
	zaiprov "github.com/jacobcxdev/cq/internal/provider/zai"
	"github.com/jacobcxdev/cq/internal/quota"
)

func TestZAIAdaptiveResetPriorityRoutesPortableWebSocketAndPreservesHTTP(t *testing.T) {
	for _, adaptive := range []bool{true, false} {
		t.Run(fmt.Sprintf("adaptive=%t", adaptive), func(t *testing.T) {
			now := time.Now()
			store, accounts, results := zaiPriorityPlanFixture(t, now)
			var scheduler *ZAIResetScheduler
			if adaptive {
				scheduler = &ZAIResetScheduler{Store: store}
			} else {
				w := results[0].Windows[quota.Window7Day]
				w.ResetAtUnix += 86400
				results[0].Windows[quota.Window7Day] = w
			}
			s := &Server{Config: &Config{}, Catalog: zaiTestCatalog(), ZAIResetScheduler: scheduler,
				ZAIAccounts: func() ([]zaiprov.Account, error) { return accounts, nil },
				ZAIQuota:    func() []quota.Result { return results },
				ZAITransport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					id := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
					body := fmt.Sprintf("data: {\"type\":\"response.completed\",\"response\":{\"id\":%q,\"output\":[]}}\n\n", id)
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
				})}
			w := httptest.NewRecorder()
			s.handleCodexResponsesRoute(w, httptest.NewRequest(http.MethodPost, "/responses", strings.NewReader(`{"model":"glm-5.3-flash","stream":true,"input":[]}`)))
			if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "first-key") {
				t.Fatalf("ordinary HTTP lost its preferred owner: status %d, body %s", w.Code, w.Body)
			}
			c := openZAITestWebSocket(t, s, nil)
			if err := c.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"glm-5.3-flash","input":[]}`)); err != nil {
				t.Fatal(err)
			}
			if got := readZAITestCompletion(t, c); got.Response.ID != "second-key" {
				t.Fatalf("portable WebSocket reached %q instead of the earlier deadline", got.Response.ID)
			}
		})
	}
}

func TestZAIAdaptiveResetPriorityPreservesBoundUnavailableAndTokenPlanAccounts(t *testing.T) {
	now := time.Now()
	store, accounts, usage := zaiPriorityPlanFixture(t, now)
	s := &ZAIResetScheduler{Store: store}
	ctx := context.WithValue(t.Context(), zaiPortableWebSocketKey{}, true)
	const portable = `{"input":[]}`
	for _, test := range []struct {
		name, body, firstTransport, secondTransport string
		wait                                        time.Duration
		depleted                                    bool
	}{
		{name: "opaque response", body: `{"previous_response_id":"opaque","input":[]}`},
		{name: "opaque item", body: `{"input":[{"type":"item_reference","id":"opaque"}]}`},
		{name: "Start Plan preferred", body: portable, firstTransport: "zcode-start"},
		{name: "candidate has a different transport", body: portable, secondTransport: "zcode"},
		{name: "plan stale", body: portable, wait: 3 * time.Minute},
		{name: "candidate depleted", body: portable, depleted: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			accounts[0].Transport, accounts[1].Transport = test.firstTransport, test.secondTransport
			if test.depleted {
				week := usage[1].Windows[quota.Window7Day]
				week.RemainingPctExact = zaiTestFloatPointer(0)
				usage[1].Windows[quota.Window7Day] = week
			}
			ordered := s.prioritisePortable(ctx, accounts, usage, []byte(test.body), now.Add(test.wait))
			if ordered[0].ID != accounts[0].ID {
				t.Fatalf("unsafe account reorder: %q", ordered[0].ID)
			}
		})
	}
}

func zaiPriorityPlanFixture(t *testing.T, now time.Time) (*ZAIResetScheduleStore, []zaiprov.Account, []quota.Result) {
	t.Helper()
	accounts, _ := zaiTestAccounts()
	results := make([]quota.Result, 0, len(accounts))
	for _, account := range accounts {
		usage := zaiAdaptiveTestUsage(now, 50, 75, 2*time.Hour)
		usage.AccountID, usage.Status, usage.RateLimitTier = account.ID, quota.StatusOK, "zai_coding_6x"
		results = append(results, usage)
	}
	expiry := now.Add(time.Hour)
	pace := 155
	store := &ZAIResetScheduleStore{FS: fsutil.NewMemFS(), Path: "/state/zai-reset-schedule.json"}
	_, err := store.change(func(state *ZAIResetScheduleState) error {
		state.Enabled, state.Adaptive = true, true
		state.AdaptivePlan = &ZAIAdaptiveResetPlan{AsOf: now, Accounts: []ZAIAdaptiveResetAccount{{AccountID: accounts[1].ID, RoutingTier: "zai_coding_6x", Windows: map[quota.WindowName]ZAIAdaptiveResetWindowPlan{
			quota.Window5Hour: {Count: 1, NextExpiry: &expiry, RoutingDeadline: &expiry, AtRisk: 1, RecommendedPacePct: &pace},
		}}}}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return store, accounts, results
}

func TestZAIAdaptiveResetRoutingDeadlineRequiresSufficientComparableMeasuredDemand(t *testing.T) {
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		name, tier, transport string
		donorRate             float64
		want                  bool
	}{
		{name: "same-tier demand can finish before expiry", tier: "zai_coding_6x", donorRate: 1.0 / 36, want: true},
		{name: "insufficient demand", tier: "zai_coding_6x", donorRate: 1.0 / 360},
		{name: "different tier", tier: "zai_coding_14x", donorRate: 1.0 / 36},
		{name: "different transport", tier: "zai_coding_6x", transport: "zcode", donorRate: 1.0 / 36},
		{name: "cold start", tier: "zai_coding_6x"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fs := fsutil.NewMemFS()
			store := &ZAIResetScheduleStore{FS: fs, Path: "/state/zai-reset-schedule.json"}
			if err := fs.MkdirAll("/state", 0o700); err != nil {
				t.Fatal(err)
			}
			scheduler := &ZAIResetScheduler{Store: store}
			state := ZAIResetScheduleState{SchemaVersion: 1, Enabled: true, Adaptive: true}
			target, donor := zaiAdaptiveTestUsage(now, 50, 80, 2*time.Hour), zaiAdaptiveTestUsage(now, 70, 90, 2*time.Hour)
			target.Status, target.RateLimitTier = quota.StatusOK, "zai_coding_6x"
			donor.Status, donor.RateLimitTier = quota.StatusOK, test.tier
			w := target.Windows[quota.Window5Hour]
			w.RecentBurnRate = zaiTestFloatPointer(1.0 / 72)
			target.Windows[quota.Window5Hour] = w
			if test.donorRate > 0 {
				w := donor.Windows[quota.Window5Hour]
				w.RecentBurnRate = &test.donorRate
				donor.Windows[quota.Window5Hour] = w
			}
			accounts := []zaiprov.Account{{ID: "target"}, {ID: "donor", Transport: test.transport}}
			observed := map[string]zaiAdaptiveObservation{
				"target": {usage: target, cards: []zaiprov.ResetCredit{zaiAdaptiveTestCard("5h", "imminent", now.Add(30*time.Minute))}},
				"donor":  {usage: donor},
			}
			if _, err := scheduler.planAdaptive(&state, accounts, observed, now); err != nil {
				t.Fatal(err)
			}
			plan := state.AdaptivePlan.Accounts[0].Windows[quota.Window5Hour]
			if plan.AtRisk != 1 || plan.RecommendedPacePct == nil || (plan.RoutingDeadline != nil) != test.want {
				t.Fatalf("plan = %+v, routing priority wanted = %t", plan, test.want)
			}
		})
	}
}

func TestZAINaturalRolloverWithoutScheduler(t *testing.T) {
	now := time.Unix(1800000000, 0)
	_, accounts, results := zaiPriorityPlanFixture(t, now)
	accounts = append(accounts, zaiprov.Account{ID: "third"})
	results = append(results, results[0])
	for i, d := range []time.Duration{164 * time.Hour, 58 * time.Hour, 19 * time.Hour} {
		results[i].AccountID = accounts[i].ID
		results[i].Windows = map[quota.WindowName]quota.Window{
			quota.Window5Hour: {RemainingPct: 77, ResetAtUnix: now.Add(time.Hour).Unix()},
			quota.Window7Day:  {RemainingPct: []int{80, 99, 58}[i], ResetAtUnix: now.Add(d).Unix()},
		}
	}
	ctx := context.WithValue(t.Context(), zaiPortableWebSocketKey{}, true)
	var s *ZAIResetScheduler
	check := func(want string) {
		t.Helper()
		got := s.prioritisePortable(ctx, eligibleZAIAccounts(accounts, results, now), results, []byte(`{"input":[]}`), now)
		var ids []string
		for _, a := range got {
			ids = append(ids, a.ID)
		}
		if strings.Join(ids, ",") != want {
			t.Errorf("got %v want %s", ids, want)
		}
	}
	check("third,second,first")
	delete(results[0].Windows, quota.Window5Hour)
	check("third,second,first")
	results[0].Windows[quota.Window5Hour] = results[2].Windows[quota.Window5Hour]
	calls := 0
	s = &ZAIResetScheduler{ReadUsageEstimates: func(_ map[string][]quota.Result, _ int64) (history.RateEstimates, error) {
		calls++
		rates := history.RateEstimates{}
		for _, a := range accounts {
			for k, v := range map[string]float64{"7d": 0.1, "5h": 1} {
				rates[history.BurnRateKey{ProviderID: "zai", AccountKey: a.ID, Window: k}] = history.RateEstimate{RecentRatePctPerS: zaiTestFloatPointer(v / 3600)}
			}
		}
		return rates, nil
	}}
	check("third,second,first")
	check("third,second,first")
	if calls != 1 {
		t.Fatalf("history read %d times", calls)
	}
	now = now.Add(time.Minute)
	s.ReadUsageEstimates = func(_ map[string][]quota.Result, _ int64) (history.RateEstimates, error) {
		calls++
		return nil, fmt.Errorf("history unavailable")
	}
	check("third,second,first")
	if calls != 2 {
		t.Fatal("history not refreshed")
	}
	short := results[2].Windows[quota.Window5Hour]
	results[2].Windows[quota.Window5Hour] = quota.Window{ResetAtUnix: short.ResetAtUnix}
	check("second,first")
	results[2].Windows[quota.Window5Hour] = short
	results[2].Windows[quota.Window7Day] = quota.Window{RemainingPct: 100, ResetAtUnix: now.Add(168 * time.Hour).Unix()}
	check("second,first,third")
	if calls != 4 {
		t.Fatalf("changed quota did not invalidate estimates, calls=%d", calls)
	}
}

func TestZAISpendBeforeShortRefillWhenLaterCyclesCannotCoverWeekly(t *testing.T) {
	now := time.Unix(1800000000, 0)
	_, accounts, results := zaiPriorityPlanFixture(t, now)
	for i, hours := range []int{6, 7} {
		w := results[i].Windows[quota.Window7Day]
		w.ResetAtUnix = now.Add(time.Duration(hours) * time.Hour).Unix()
		w.RemainingPctExact = zaiTestFloatPointer([]float64{1, 90}[i])
		results[i].Windows[quota.Window7Day] = w
	}
	ctx := context.WithValue(t.Context(), zaiPortableWebSocketKey{}, true)
	scheduler := &ZAIResetScheduler{ReadUsageEstimates: func(_ map[string][]quota.Result, _ int64) (history.RateEstimates, error) {
		rates := history.RateEstimates{}
		for _, a := range accounts {
			for k, v := range map[string]float64{"7d": 10, "5h": 25} {
				rates[history.BurnRateKey{ProviderID: "zai", AccountKey: a.ID, Window: k}] = history.RateEstimate{RecentRatePctPerS: zaiTestFloatPointer(v / 3600)}
			}
		}
		return rates, nil
	}}
	got := scheduler.prioritisePortable(ctx, accounts, results, []byte(`{"input":[]}`), now)
	if got[0].ID != "second" {
		t.Errorf("later account needs current short cycle, got %s", got[0].ID)
	}
	if results[1].Windows[quota.Window7Day].RecentBurnRate != nil {
		t.Fatal("modified cached observation")
	}
}
