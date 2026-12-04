package app

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/history"
	"github.com/jacobcxdev/cq/internal/provider"
	"github.com/jacobcxdev/cq/internal/quota"
)

func TestReportShowsLocalWorkloadAndUnattributedBurn(t *testing.T) {
	t0 := time.Unix(1800000000, 0).UTC().Truncate(5 * time.Minute)
	store, err := history.New(fsutil.NewMemFS(), "/cache")
	if err != nil {
		t.Fatal(err)
	}
	r := &Runner{History: store, Services: map[provider.ID]provider.Services{}}
	p := &mockProvider{}
	r.Services[provider.Codex] = provider.Services{Usage: p}
	req := RunRequest{Providers: []provider.ID{provider.Codex}, Refresh: true}
	rec := store.NewWorkloadRecorder(t0)
	rec.Start(t0, history.WorkloadTurn{Provider: "grok", Model: "test", Session: "redacted", Turn: "redacted"})
	var report Report
	for i := 0; i < 3; i++ {
		now := t0.Add(time.Duration(i) * 5 * time.Minute)
		r.Clock = fixedClock(now)
		p.results = []quota.Result{{AccountID: "a", AccountKey: "key", Status: quota.StatusOK, Windows: map[quota.WindowName]quota.Window{quota.Window7Day: {RemainingPct: 90 - i, ResetAtUnix: t0.Add(7 * 24 * time.Hour).Unix()}}}}
		if err = rec.Flush(now); err != nil {
			t.Fatal(err)
		}
		if report, err = r.BuildReport(context.Background(), req); err != nil {
			t.Fatal(err)
		}
	}
	data, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Workload *struct {
			ActiveSessions int                           `json:"active_sessions"`
			Coverage       string                        `json:"coverage"`
			Classes        []history.WorkloadClassBucket `json:"classes"`
			Unattributed   map[string]float64            `json:"unattributed_weekly_points"`
		} `json:"local_workload"`
	}
	if err = json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if got.Workload == nil || got.Workload.ActiveSessions != 1 || got.Workload.Coverage != "local_proxy" || len(got.Workload.Classes) != 1 || got.Workload.Classes[0].Provider != "grok" || got.Workload.Unattributed["a"] < 1 {
		t.Fatalf("missing cross-provider workload and unexplained weekly depletion: %s", data)
	}
}
