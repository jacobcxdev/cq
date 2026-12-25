package proxy

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/fsutil"
	zaiprov "github.com/jacobcxdev/cq/internal/provider/zai"
	"github.com/jacobcxdev/cq/internal/quota"
)

func TestZAIAdaptiveResetObservesBothWindowsAndPreservesFreeRefills(t *testing.T) {
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	short := zaiAdaptiveTestCard("5h", "short", now.Add(time.Hour))
	weekly := zaiAdaptiveTestCard("7d", "weekly", now.Add(3*time.Hour))
	for _, tc := range []struct {
		name                          string
		shortRemaining, weekRemaining float64
		shortRefill                   time.Duration
		want                          string
	}{
		{"short depleted", 0, 25, 2 * time.Hour, short.ID},
		{"weekly depleted strands short quota", 60, 0, 2 * time.Hour, weekly.ID},
		{"both depleted prioritises weekly", 0, 0, 2 * time.Hour, weekly.ID},
		{"free refill before the credit expiry", 0, 25, 30 * time.Minute, ""},
		{"precise fractional quota remains", .2, 25, 2 * time.Hour, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			usage := zaiAdaptiveTestUsage(now, tc.shortRemaining, tc.weekRemaining, tc.shortRefill)
			_, due := planZAIAdaptiveAccount(now, usage, []zaiprov.ResetCredit{short, weekly}, nil, zaiPeakPolicy{})
			if due.ID != tc.want {
				t.Fatalf("due card = %q, want %q", due.ID, tc.want)
			}
		})
	}
}

func TestZAIAdaptiveResetProjectsExpiryRiskAndPace(t *testing.T) {
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	usage := zaiAdaptiveTestUsage(now, 50, 90, 4*time.Hour)
	card := zaiAdaptiveTestCard("5h", "short", now.Add(30*time.Minute))
	windows, due := planZAIAdaptiveAccount(now, usage, []zaiprov.ResetCredit{card}, nil, zaiPeakPolicy{})
	short := windows[quota.Window5Hour]
	if due.ID != "" || short.Count != 1 || short.PlannedAt != nil || short.AtRisk != 1 || short.RecommendedPacePct == nil || *short.RecommendedPacePct != 201 {
		t.Fatalf("short plan = %+v, due = %q", short, due.ID)
	}
	usage = zaiAdaptiveTestUsage(now, 25, 90, 4*time.Hour)
	card = zaiAdaptiveTestCard("5h", "short", now.Add(time.Hour))
	windows, due = planZAIAdaptiveAccount(now, usage, []zaiprov.ResetCredit{card}, nil, zaiPeakPolicy{})
	short = windows[quota.Window5Hour]
	if due.ID != "" || short.PlannedAt == nil || !short.PlannedAt.Equal(now.Add(20*time.Minute)) || short.AtRisk != 0 {
		t.Fatalf("short plan = %+v, due = %q", short, due.ID)
	}
}

func zaiAdaptiveTestCard(window, id string, expiry time.Time) zaiprov.ResetCredit {
	return zaiprov.ResetCredit{ID: window + ":" + id, Window: window, Available: true, ExpiresAt: &expiry}
}

func zaiAdaptiveTestUsage(now time.Time, short, week float64, shortRefill time.Duration) quota.Result {
	return quota.Result{Windows: map[quota.WindowName]quota.Window{
		quota.Window5Hour: {RemainingPct: int(short), RemainingPctExact: &short, ResetAtUnix: now.Add(shortRefill).Unix()},
		quota.Window7Day:  {RemainingPct: int(week), RemainingPctExact: &week, ResetAtUnix: now.Add(6 * 24 * time.Hour).Unix()},
	}}
}

func TestZAIAdaptiveResetWaitsForNaturalRefillAndReplansAfterwards(t *testing.T) {
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	usage := zaiAdaptiveTestUsage(now, 0, 80, time.Hour)
	card := zaiAdaptiveTestCard("5h", "short", now.Add(6*time.Hour))
	windows, due := planZAIAdaptiveAccount(now, usage, []zaiprov.ResetCredit{card}, nil, zaiPeakPolicy{})
	short := windows[quota.Window5Hour]
	if due.ID != "" || short.PlannedAt == nil || !short.PlannedAt.Equal(now.Add(5*time.Hour)) {
		t.Fatalf("forecast = %+v, due = %q", short, due.ID)
	}
}

func TestZAIAdaptiveResetProjectsCloselySpacedCardsWithoutOverwritingRefills(t *testing.T) {
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	usage := zaiAdaptiveTestUsage(now, 0, 0, 4*time.Hour)
	weekly := zaiAdaptiveTestCard("7d", "weekly", now.Add(2*time.Hour))
	short := zaiAdaptiveTestCard("5h", "short", now.Add(30*time.Minute))
	windows, due := planZAIAdaptiveAccount(now, usage, []zaiprov.ResetCredit{weekly, short}, nil, zaiPeakPolicy{})
	if due.ID != weekly.ID || windows[quota.Window5Hour].PlannedAt != nil || windows[quota.Window5Hour].AtRisk != 1 {
		t.Fatalf("forecast = %+v, due = %q", windows, due.ID)
	}
}

func TestZAIAdaptiveResetPeakHoldDefersToOffPeakAndPreservesFixedDates(t *testing.T) {
	now := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
	usage := zaiAdaptiveTestUsage(now, 0, 70, 4*time.Hour)
	card := zaiAdaptiveTestCard("5h", "short", now.Add(3*time.Hour))
	windows, due := planZAIAdaptiveAccount(now, usage, []zaiprov.ResetCredit{card}, nil, zaiPeakPolicy{enabled: true})
	if plan := windows[quota.Window5Hour]; due.ID != "" || plan.PlannedAt == nil || !plan.PlannedAt.Equal(now.Add(2*time.Hour)) {
		t.Fatalf("forecast during peak = %+v, due = %q", plan, due.ID)
	}
	paused := zaiPeakPolicy{enabled: true, skipUntil: now.Add(2 * time.Hour).Unix()}
	_, due = planZAIAdaptiveAccount(now, usage, []zaiprov.ResetCredit{card}, nil, paused)
	if due.ID != card.ID {
		t.Fatal("current peak pause did not release adaptive plan")
	}
	tomorrow := now.Add(24 * time.Hour)
	later := zaiAdaptiveTestCard("5h", "later", tomorrow.Add(3*time.Hour))
	windows, due = planZAIAdaptiveAccount(tomorrow, zaiAdaptiveTestUsage(tomorrow, 0, 70, 4*time.Hour), []zaiprov.ResetCredit{later}, nil, paused)
	if plan := windows[quota.Window5Hour]; due.ID != "" || plan.PlannedAt == nil || !plan.PlannedAt.Equal(tomorrow.Add(2*time.Hour)) {
		t.Fatal("pause leaked into tomorrow's projection")
	}
	fixed := []ZAIResetScheduleEntry{{ID: "pin", CreditID: card.ID, State: "pending", At: now.Add(time.Minute)}}
	windows, due = planZAIAdaptiveAccount(now, usage, []zaiprov.ResetCredit{card}, fixed, zaiPeakPolicy{enabled: true})
	if plan := windows[quota.Window5Hour]; due.ID != "" || plan.PlannedAt != nil || plan.Count != 1 {
		t.Fatalf("pinned card included in adaptive forecast: %+v, due = %q", plan, due.ID)
	}
}

type zaiAdaptiveFixture struct {
	scheduler     *ZAIResetScheduler
	now           time.Time
	cardAvailable bool
	shortUsed     float64
	postError     bool
	quotaCalls    []float64
	posts         int
}

func newZAIAdaptiveFixture(t *testing.T) *zaiAdaptiveFixture {
	t.Helper()
	f := &zaiAdaptiveFixture{now: time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC), shortUsed: 100}
	start := f.now
	account := zaiprov.Account{ID: "zai_0123456789abcdef", APIKey: "adaptive-test-key"}
	fs := fsutil.NewMemFS()
	client := zaiprov.ResetClient{HTTP: zaiScheduleHTTP(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != account.APIKey {
			t.Error("wrong Z.ai account")
		}
		var body string
		switch r.URL.Path {
		case "/api/monitor/usage/quota/limit":
			if len(f.quotaCalls) > 0 {
				f.shortUsed, f.quotaCalls = f.quotaCalls[0], f.quotaCalls[1:]
			}
			body = fmt.Sprintf(`{"code":200,"data":{"level":"pro","limits":[{"type":"CREDIT_LIMIT","unit":3,"percentage":%g,"nextResetTime":%d},{"type":"CREDIT_LIMIT","unit":6,"percentage":5,"nextResetTime":%d}]}}`, f.shortUsed, start.Add(3*time.Hour).UnixMilli(), start.Add(6*24*time.Hour).UnixMilli())
		case "/api/biz/customer-package-reset/list":
			cards := "[]"
			if f.cardAvailable {
				cards = fmt.Sprintf(`[{"recordId":51,"available":true,"expireTime":%q,"grantType":"ACTIVITY"}]`, start.Add(2*time.Hour).Format(time.RFC3339))
			}
			body = fmt.Sprintf(`{"code":200,"success":true,"data":{"fiveHourResets":%s,"weekResets":[]}}`, cards)
		case "/api/biz/customer-package-reset/use":
			f.posts++
			if f.postError {
				return nil, errors.New("connection lost after reset dispatch")
			}
			f.cardAvailable, f.shortUsed = false, 0
			body = `{"code":200,"success":true}`
		default:
			t.Errorf("unexpected Z.ai request %s", r.URL.Path)
			return nil, errors.New("unexpected request")
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	executor := zaiprov.ResetExecutor{Client: client, FS: fs, StateDir: "/state/zai-reset-attempts", Now: func() time.Time { return f.now }, RequestID: func() string { return "adaptive-test-request" }}
	scheduler, err := NewZAIResetScheduler(fs, "/state", func() ([]zaiprov.Account, error) { return []zaiprov.Account{account}, nil }, executor)
	if err != nil {
		t.Fatal(err)
	}
	f.scheduler = scheduler
	state, err := f.scheduler.Store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.scheduler.Store.EnableReviewedMode(state, true); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestZAIAdaptiveResetObservesNewCardAndRedeemsAtMostOnce(t *testing.T) {
	f := newZAIAdaptiveFixture(t)
	if err := f.scheduler.RunOnce(t.Context(), f.now); err != nil || f.posts != 0 {
		t.Fatalf("empty observation: %v, posts = %d", err, f.posts)
	}
	state := f.scheduler.Health().State
	if state.AdaptivePlan == nil || len(state.AdaptivePlan.Accounts) != 1 || len(state.AdaptivePlan.Accounts[0].Windows) != 2 {
		t.Fatalf("empty inventory lacks two confirmed zero counts: %+v", state.AdaptivePlan)
	}
	f.cardAvailable = true
	f.now = f.now.Add(zaiAdaptiveRefresh)
	if err := f.scheduler.RunOnce(t.Context(), f.now); err != nil {
		t.Fatal(err)
	}
	state = f.scheduler.Health().State
	if f.posts != 1 || len(state.AdaptiveEntries) != 1 || state.AdaptiveEntries[0].State != "accepted" {
		t.Fatalf("new card not accepted: %+v, posts = %d", state.AdaptiveEntries, f.posts)
	}
	f.now = f.now.Add(zaiAdaptiveRefresh)
	if err := f.scheduler.RunOnce(t.Context(), f.now); err != nil || f.posts != 1 {
		t.Fatalf("accepted card replayed: %v, posts = %d", err, f.posts)
	}
}

func TestZAIAdaptiveResetRechecksQuotaInsideExecutorAndOldVersionsIgnoreClaim(t *testing.T) {
	f := newZAIAdaptiveFixture(t)
	f.cardAvailable = true
	f.quotaCalls = []float64{100, 95}
	if err := f.scheduler.RunOnce(t.Context(), f.now); err != nil {
		t.Fatal(err)
	}
	state := f.scheduler.Health().State
	if f.posts != 0 || len(state.AdaptiveEntries) != 1 || state.AdaptiveEntries[0].State != "pending" {
		t.Fatalf("new quota was overwritten: %+v, posts = %d", state.AdaptiveEntries, f.posts)
	}
	var legacyView struct {
		Enabled bool
		Entries []ZAIResetScheduleEntry
	}
	data, err := f.scheduler.Store.FS.ReadFile(f.scheduler.Store.Path)
	if err != nil || json.Unmarshal(data, &legacyView) != nil || !legacyView.Enabled || len(legacyView.Entries) != 0 {
		t.Fatal("older CQ would see an adaptive claim in its fixed schedule")
	}
}

func TestZAIAdaptiveResetNeverReplaysAmbiguousDispatch(t *testing.T) {
	f := newZAIAdaptiveFixture(t)
	f.cardAvailable, f.postError = true, true
	if err := f.scheduler.RunOnce(t.Context(), f.now); err == nil || f.posts != 1 {
		t.Fatalf("expected one ambiguous request: %v, posts = %d", err, f.posts)
	}
	f.now = f.now.Add(zaiAdaptiveRefresh)
	if err := f.scheduler.RunOnce(t.Context(), f.now); err != nil || f.posts != 1 {
		t.Fatalf("ambiguous request replayed: %v, posts = %d", err, f.posts)
	}
	state := f.scheduler.Health().State
	if len(state.AdaptiveEntries) != 1 || state.AdaptiveEntries[0].State != "ambiguous" {
		t.Fatalf("uncertain dispatch was lost: %+v", state.AdaptiveEntries)
	}
}

func TestZAIAdaptiveResetClosesExpiredEntryDuringRetryBackoff(t *testing.T) {
	f := newZAIAdaptiveFixture(t)
	f.cardAvailable = true
	f.quotaCalls = []float64{100, 95}
	if err := f.scheduler.RunOnce(t.Context(), f.now); err != nil {
		t.Fatal(err)
	}
	state := f.scheduler.Health().State
	if len(state.AdaptiveEntries) != 1 || state.AdaptiveEntries[0].State != "pending" ||
		state.AdaptiveEntries[0].ExpiresAt == nil {
		t.Fatalf("expected an eligible pending entry, got %+v", state.AdaptiveEntries)
	}
	f.now = *state.AdaptiveEntries[0].ExpiresAt
	next := f.now.Add(time.Minute)
	state.AdaptiveEntries[0].NextAttemptAt = &next
	state.AdaptiveEntries[0].LastError = "pre_dispatch_failed"
	if err := f.scheduler.Store.save(state); err != nil {
		t.Fatal(err)
	}
	f.cardAvailable = false
	if err := f.scheduler.RunOnce(t.Context(), f.now); err != nil {
		t.Fatal(err)
	}
	entry := f.scheduler.Health().State.AdaptiveEntries[0]
	if entry.State != "unavailable" || entry.NextAttemptAt != nil || f.posts != 0 {
		t.Fatalf("expired entry did not close during backoff: %+v, posts = %d", entry, f.posts)
	}
}

func TestZAIAdaptiveResetPreservesCardWhenWeeklyQuotaIsUnknown(t *testing.T) {
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	usage := zaiAdaptiveTestUsage(now, 0, 90, time.Hour)
	delete(usage.Windows, quota.Window7Day)
	card := zaiAdaptiveTestCard("5h", "short", now.Add(30*time.Minute))
	windows, due := planZAIAdaptiveAccount(now, usage, []zaiprov.ResetCredit{card}, nil, zaiPeakPolicy{})
	if plan := windows[quota.Window5Hour]; due.ID != "" || plan.Count != 1 || plan.PlannedAt != nil || plan.RecommendedPacePct != nil {
		t.Fatalf("forecast without weekly observation = %+v, due = %q", plan, due.ID)
	}
}

func TestZAIAdaptiveSharedBurn(t *testing.T) {
	now := time.Unix(1800000000, 0)
	for _, tc := range []struct {
		name            string
		short, weekly   *float64
		forecast, donor float64
	}{
		{"short average only informs projections", nil, nil, 50.0 / 3600, 0},
		{"short observation has finer resolution", new(0.05), new(0.02), 0.05, 0.05},
		{"weekly observation beats short average", nil, new(0.01), 0.05, 0.05},
		{"observed idle suppresses averages", new(0.0), nil, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			usage := zaiAdaptiveTestUsage(now, 50, 80, 4*time.Hour)
			for name, recent := range map[quota.WindowName]*float64{quota.Window5Hour: tc.short, quota.Window7Day: tc.weekly} {
				w := usage.Windows[name]
				w.RecentBurnRate = recent
				usage.Windows[name] = w
			}
			windows := zaiAdaptiveWindows(now, usage)
			for name, scale := range map[quota.WindowName]float64{quota.Window5Hour: 1, quota.Window7Day: 5} {
				if got := windows[name].rate; got != tc.forecast/scale {
					t.Errorf("%s forecast = %g, want %g", name, got, tc.forecast/scale)
				}
				if got := zaiAdaptiveRecentRate(usage, name, now); got != tc.donor/scale {
					t.Errorf("%s donor = %g, want %g", name, got, tc.donor/scale)
				}
			}
		})
	}
}
