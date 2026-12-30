package history

import (
	"slices"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/fsutil"
)

func TestWorkloadEligibilitySurvivesRestartAndRejectsMixedRoutes(t *testing.T) {
	at := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	fs := fsutil.NewMemFS()
	store, err := New(fs, "/cache")
	if err != nil {
		t.Fatal(err)
	}
	rec := store.NewWorkloadRecorder(at)
	turn := WorkloadTurn{Provider: "codex", Account: "a", Model: "model", EligibleAccounts: []string{"b", "a", "b"}}
	first := rec.Start(at, turn)
	rec.Finish(at.Add(5*time.Minute), first, "served")
	if err := rec.Flush(at.Add(5 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	fresh, err := New(fs, "/cache")
	if err != nil {
		t.Fatal(err)
	}
	read := func(now time.Time) []string {
		t.Helper()
		snap, err := fresh.ReadWorkload(now)
		if err != nil {
			t.Fatal(err)
		}
		return snap.CodexEligibleAccounts("a", now)
	}
	if got := read(at.Add(5 * time.Minute)); !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("eligible accounts on restart = %q, want a,b", got)
	}
	if got := read(at.Add(8 * time.Minute)); len(got) != 0 {
		t.Fatalf("stale eligibility = %q", got)
	}
	for i, keys := range [][]string{{"a", "b"}, {"a"}} {
		turn.EligibleAccounts = keys
		start := at.Add(5*time.Minute + time.Duration(i)*time.Minute)
		id := rec.Start(start, turn)
		rec.Finish(start.Add(time.Minute), id, "served")
	}
	if err := rec.Flush(at.Add(10 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got := read(at.Add(10 * time.Minute)); len(got) != 0 {
		t.Fatalf("mixed eligibility = %q", got)
	}
	now := at.Add(10 * time.Minute)
	snap, err := fresh.ReadWorkload(now)
	if err != nil {
		t.Fatal(err)
	}
	if _, active := snap.codexWorkloadScope("a", now); active == nil || !*active {
		t.Fatal("mixed routes lost evidence of local activity")
	}
	if _, active := snap.codexWorkloadScope("b", now); active == nil || *active {
		t.Fatal("idle account with complete observation should report no local activity")
	}
	if _, active := snap.codexWorkloadScope("b", now.Add(3*time.Minute)); active != nil {
		t.Fatal("stale snapshot reported local activity status")
	}
}
