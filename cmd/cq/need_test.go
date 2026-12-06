package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alecthomas/kong"

	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/history"
	"github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/proxy"
	"github.com/jacobcxdev/cq/internal/quota"
)

func TestNeedCommandAcceptsUnquotedDuration(t *testing.T) {
	var cli CLI
	p, err := kong.New(&cli, kong.Writers(io.Discard, io.Discard), kong.Exit(func(int) {}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Parse([]string{"need", "current", "2", "hours", "and", "30", "minutes"}); err != nil {
		t.Fatalf("parse temporary Codex load: %v", err)
	}
}

func TestNeedDuration(t *testing.T) {
	for text, want := range map[string]time.Duration{
		"00:10": 10 * time.Minute, "10m": 10 * time.Minute, "10 m": 10 * time.Minute, "10 min": 10 * time.Minute, "10 minutes": 10 * time.Minute,
		"2:30": 150 * time.Minute, "2h30": 150 * time.Minute, "2h30m": 150 * time.Minute, "2 h 30m": 150 * time.Minute,
		"2 hours 30 minutes": 150 * time.Minute, "2 hours and 30 minutes": 150 * time.Minute,
		"1d": 24 * time.Hour, "1 d": 24 * time.Hour, "1 day": 24 * time.Hour,
	} {
		got, err := needDuration(text)
		if err != nil || got != want {
			t.Errorf("%q: %v, %v; want %v", text, got, err, want)
		}
	}
	for _, text := range []string{"2", "2:60", "2:5", "-1h", "0m", "1hrandom", "999999999999999999999d", "2h and", "1d and minutes", "1hand 5m", "1 hour and 10", "2 hours 30"} {
		if got, err := needDuration(text); err == nil {
			t.Errorf("accepted %q: %v", text, got)
		}
	}
}

type needTestHistory struct {
	staticCodexResetCLIHistory
}

func (h needTestHistory) ReadUsageEstimates(map[string][]quota.Result, int64) (history.RateEstimates, error) {
	return h.estimates, nil
}

func TestNeedCommandDispatchPersistsHintAndPreservesInvalidReplacement(t *testing.T) {
	original, originalLocal := codexResetsDependenciesFactory, needLocalDependencies
	t.Cleanup(func() { codexResetsDependenciesFactory, needLocalDependencies = original, originalLocal })
	fixture := newCodexResetCLIFixture(nil)
	fixture.deps.App.Schedule = codex.NewResetAutomationStore(fsutil.OSFileSystem{}, filepath.Join(t.TempDir(), "state", "schedule.json"))
	rate := 6 / time.Hour.Seconds()
	key := history.BurnRateKey{ProviderID: "codex", AccountKey: "acct-1", Window: "7d"}
	fixture.deps.App.History = needTestHistory{staticCodexResetCLIHistory{estimates: history.RateEstimates{key: {Samples: 4, RecentRatePctPerS: &rate}}}}
	codexResetsDependenciesFactory = func(context.Context) (codexResetsDependencies, func(), error) { return fixture.deps, func() {}, nil }
	needLocalDependencies = func() (codexResetsDependencies, error) { return fixture.deps, nil }
	run := func(args ...string) error {
		cli, parsed, err := parseCodexResetCLI(t, args...)
		if err != nil {
			return err
		}
		return dispatch(parsed, cli)
	}
	if err := run("--json", "need", "2x", "2", "hours", "and", "30", "minutes"); err != nil {
		t.Fatal(err)
	}
	var output struct {
		Hint *quota.DemandHint `json:"demand_hint"`
	}
	if err := json.Unmarshal(fixture.out.Bytes(), &output); err != nil || output.Hint == nil || output.Hint.Multiplier != 2 || output.Hint.Until.Sub(output.Hint.Start) != 150*time.Minute || bytes.Contains(fixture.out.Bytes(), []byte("internal-account-key")) {
		t.Fatalf("unexpected public hint output %s, err=%v", fixture.out.Bytes(), err)
	}
	state, err := fixture.deps.App.Schedule.Load()
	if err != nil || state.DemandHint == nil || state.DemandHint.ReferenceRate != rate || state.Enabled {
		t.Fatalf("unexpected persisted hint %+v, err=%v", state, err)
	}
	for _, args := range [][]string{{"need", "current", "2:60"}, {"need", "0x", "10m"}, {"need", "-1x", "2h"}, {"need", "clear", "2h"}} {
		if run(args...) == nil {
			t.Fatalf("accepted %v", args)
		}
		check, _ := fixture.deps.App.Schedule.Load()
		if check.Revision != state.Revision {
			t.Fatalf("bad replacement changed revision: %+v", check)
		}
	}
	for _, tc := range []struct {
		load, duration string
		multiple       float64
	}{
		{"current", "2h", 1},
		{"0.5x", "30m", 0.5},
	} {
		fixture.out.Reset()
		if err := run("need", tc.load, tc.duration); err != nil {
			t.Fatal(err)
		}
		hinted, err := fixture.deps.App.Schedule.Load()
		if err != nil || hinted.DemandHint == nil || hinted.DemandHint.Multiplier != tc.multiple {
			t.Fatalf("attempt to replace hint: %+v, %v", hinted, err)
		}
		for _, field := range []string{"6 weighted weekly points/hour", tc.duration, hinted.DemandHint.Until.Local().Format(time.RFC3339)} {
			if !strings.Contains(fixture.out.String(), field) {
				t.Errorf("missing %q in %s", field, fixture.out.String())
			}
		}
	}
	fixture.out.Reset()
	codexResetsDependenciesFactory = func(context.Context) (codexResetsDependencies, func(), error) {
		t.Fatal("clear consulted credential authority")
		return codexResetsDependencies{}, nil, nil
	}
	if err := run("--json", "need", "clear"); err != nil {
		t.Fatal(err)
	}
	cleared, err := fixture.deps.App.Schedule.Load()
	var reply map[string]json.RawMessage
	if err != nil || cleared.DemandHint != nil || json.Unmarshal(fixture.out.Bytes(), &reply) != nil || string(reply["demand_hint"]) != "null" {
		t.Fatalf("clear did not resume automatic projection: %+v %s %v", cleared, fixture.out.String(), err)
	}
}

func TestHintedPaceAgreementUsesMeasuredBurn(t *testing.T) {
	f := newAgreementPortfolio(t, []int{18}, []int{96}, 4*time.Hour, 21*24*time.Hour)
	store, err := history.New(fsutil.OSFileSystem{}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f.deps.App.History = agreementHistory{staticCodexResetCLIHistory{f.estimates}, 4 / time.Hour.Seconds(), store}
	if _, err := f.deps.App.SetDemandHint(t.Context(), 2, 2*time.Hour); err != nil {
		t.Fatal(err)
	}
	f.accept(t)
	f.withWorker(t, func(worker *proxy.CodexResetScheduler) {
		s, err := f.deps.App.Schedule.Load()
		if err != nil || s.WeeklyPlan == nil {
			t.Fatalf("missing scheduler decision: %+v %v", s, err)
		}
		report, tty := f.report(t, worker, nil)
		p := report.Providers[0].Aggregate.Windows[quota.Window7Day].WeeklyPlan
		if p == nil || p.Revision != s.WeeklyPlan.Revision || p.TargetPct == nil || *p.TargetPct != 150 || s.WeeklyPlan.TargetPct == nil || *s.WeeklyPlan.TargetPct != 150 || len(p.PaceTargets) != 2 || *p.PaceTargets[1].Percent != 75 || !strings.Contains(tty, "󰓅    150%") || !strings.Contains(tty, "󱇼  2h") || !strings.Contains(tty, "󰾆     75%") {
			t.Fatalf("scheduler %+v, report %+v, TTY %s", s.WeeklyPlan, p, tty)
		}
	})
}

func TestNeedDispatchUsesCoordinatorForSharedSetAndClear(t *testing.T) {
	original := needLocalDependencies
	t.Cleanup(func() { needLocalDependencies = original })
	out := new(bytes.Buffer)
	control := &testSharedNeedController{}
	needLocalDependencies = func() (codexResetsDependencies, error) {
		return codexResetsDependencies{SharedMode: true, Out: out, SharedHints: control}, nil
	}

	if err := runNeed(t.Context(), NeedCmd{Load: "2x", Duration: []string{"30m"}}, true); err != nil {
		t.Fatal(err)
	}
	if control.multiple != 2 || control.duration != 30*time.Minute ||
		!strings.Contains(out.String(), "demand_hint") || strings.Contains(out.String(), "opaque") {
		t.Fatalf("unexpected shared hint write or public output: %v %v %s", control.multiple, control.duration, out)
	}
	if err := runNeed(t.Context(), NeedCmd{Load: "clear"}, true); err != nil || !control.cleared {
		t.Fatalf("the same coordinator must handle clear: %v", err)
	}
}

type testSharedNeedController struct {
	multiple float64
	duration time.Duration
	cleared  bool
}

func (c *testSharedNeedController) SetDemandHint(_ context.Context, multiple float64, duration time.Duration) (*quota.DemandHint, error) {
	c.multiple, c.duration = multiple, duration
	now := time.Unix(1000, 0)
	return &quota.DemandHint{Start: now, Until: now.Add(duration), Multiplier: multiple, AccountRates: map[string]float64{"opaque": 1}}, nil
}

func (c *testSharedNeedController) ClearDemandHint(context.Context) error {
	c.cleared = true
	return nil
}
