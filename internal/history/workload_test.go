package history

import (
	"context"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/quota"
)

func TestWorkloadRecorderKeepsCountsAcrossRestart(t *testing.T) {
	at := time.Date(2026, 12, 4, 14, 0, 0, 0, time.UTC)
	store, err := New(fsutil.NewMemFS(), "/cache")
	if err != nil {
		t.Fatal(err)
	}
	rec := store.NewWorkloadRecorder(at)
	turn := WorkloadTurn{Provider: "codex", Model: "effective", Session: "raw-chat-secret", Turn: "raw-turn-secret", Account: "a", Effort: "high"}
	first := rec.Start(at, turn)
	other := turn
	other.Turn = "another"
	second := rec.Start(at.Add(time.Minute), other)
	if err := rec.Flush(at.Add(90 * time.Second)); err != nil {
		t.Fatal(err)
	}
	active, err := store.ReadWorkload(at.Add(90 * time.Second))
	if err != nil || active.ActiveSessions != 1 || active.ActiveTurns != 2 {
		t.Fatalf("active = %+v err=%v", active, err)
	}
	rec.Finish(at.Add(2*time.Minute), first, "failed")
	retry := rec.Start(at.Add(2*time.Minute), turn)
	rec.Finish(at.Add(3*time.Minute), retry, "served")
	rec.Finish(at.Add(4*time.Minute), second, "blocked")
	if err := rec.Flush(at.Add(5 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	read, err := store.ReadWorkload(at.Add(5 * time.Minute))
	if err != nil || len(read.Buckets) == 0 {
		t.Fatalf("snapshot %+v err %v", read, err)
	}
	b := read.Buckets[0]
	c := b.Classes[0]
	if b.ActiveTurnMS != int64(6*time.Minute/time.Millisecond) || b.ActiveSessionMS != int64(4*time.Minute/time.Millisecond) || c.Demand != 2 || c.Served != 1 || c.Blocked != 1 || c.Failed != 1 || read.ActiveTurns != 0 || read.ActiveSessions != 0 {
		t.Fatalf("unexpected snapshot %+v, class %+v", read, c)
	}
	files, _ := store.fs.ReadDir(store.workloadDir())
	for _, file := range files {
		data, _ := store.fs.ReadFile(store.workloadDir() + "/" + file.Name())
		if strings.Contains(string(data), "raw-") {
			t.Fatalf("raw identifier in workload bucket: %s", file.Name())
		}
	}
	stale, err := store.ReadWorkload(at.Add(time.Hour))
	if err != nil || stale.Coverage != "unknown" {
		t.Fatalf("stale %+v, err %v", stale, err)
	}
}

func TestWorkloadRateUsesPriorOrdinaryObservations(t *testing.T) {
	at := time.Date(2026, 12, 4, 14, 0, 0, 0, time.UTC)
	s, err := New(fsutil.NewMemFS(), "/cache")
	if err != nil {
		t.Fatal(err)
	}
	key := BurnRateKey{"codex", "a", "7d"}
	remaining := 90.0
	for i := 0; i <= 20; i++ {
		if i > 0 {
			if i <= 14 {
				remaining -= 0.2
			} else {
				remaining -= 1
			}
		}
		w := quota.Window{RemainingPct: int(remaining), RemainingPctExact: &remaining, ResetAtUnix: at.Add(7 * 24 * time.Hour).Unix()}
		_, _, err = s.UpdateAndGetEstimates(context.Background(), map[string][]quota.Result{"codex": {{AccountID: "a", AccountKey: "key-a", Status: quota.StatusOK, Windows: map[quota.WindowName]quota.Window{quota.Window7Day: w}}}}, at.Add(time.Duration(i)*5*time.Minute).Unix())
		if err != nil {
			t.Fatal(err)
		}
	}
	now := at.Add(100 * time.Minute)
	r, ok := s.OrdinaryWorkloadRate(key, now)
	if !ok || math.Abs(r-0.2/300) > 1e-9 {
		t.Fatalf("want pre-burst %.9f pct/s, got %.9f %v", 0.2/300, r, ok)
	}
	if _, ok := s.PlanningWorkloadRate(key, now, 1.0/300); ok {
		t.Fatal("derived model-specific cost without observed traffic")
	}
}

type failWorkloadRename struct {
	fsutil.FileSystem
	fail bool
}

func (f *failWorkloadRename) Rename(src, dst string) error {
	if f.fail {
		f.fail = false
		return os.ErrPermission
	}
	return f.FileSystem.Rename(src, dst)
}

func TestWorkloadFlushFailureRetriesCompletedBuckets(t *testing.T) {
	at := time.Unix(1800000000, 0).UTC().Truncate(workloadInterval)
	fs := &failWorkloadRename{FileSystem: fsutil.NewMemFS()}
	s, err := New(fs, "/cache")
	if err != nil {
		t.Fatal(err)
	}
	r := s.NewWorkloadRecorder(at)
	handle := r.Start(at, WorkloadTurn{Provider: "codex", Session: "s", Turn: "t"})
	r.Finish(at.Add(time.Minute), handle, "served")
	fs.fail = true
	if err := r.Flush(at.Add(workloadInterval)); err == nil {
		t.Fatal("missing simulated storage failure")
	}
	if err := r.Flush(at.Add(workloadInterval + time.Minute)); err != nil {
		t.Fatal(err)
	}
	snap, err := s.ReadWorkload(at.Add(workloadInterval + time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Buckets) != 2 || len(snap.Buckets[0].Classes) != 1 || snap.Buckets[0].Classes[0].Served != 1 {
		t.Fatalf("lost closed bucket after failure: %+v", snap.Buckets)
	}
}

func TestWorkloadConcurrentTurnsAndRetention(t *testing.T) {
	at := time.Unix(1800000000, 0).UTC().Truncate(workloadInterval)
	store, err := New(fsutil.NewMemFS(), "/cache")
	if err != nil {
		t.Fatal(err)
	}
	r := store.NewWorkloadRecorder(at)
	handles := make([]uint64, 12)
	var g sync.WaitGroup
	for i := range handles {
		g.Go(func() {
			handles[i] = r.Start(at, WorkloadTurn{Provider: "codex", Session: "single", Turn: strconv.Itoa(i)})
		})
	}
	g.Wait()
	if err := r.Flush(at.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	read, err := store.ReadWorkload(at.Add(time.Minute))
	if err != nil || read.ActiveSessions != 1 || read.ActiveTurns != 12 {
		t.Fatalf("concurrent counts: %+v %v", read, err)
	}
	for _, h := range handles {
		g.Go(func() { r.Finish(at.Add(2*time.Minute), h, "served") })
	}
	g.Wait()
	later := at.Add(workloadRetention + 2*workloadInterval)
	if err := r.Flush(later); err != nil {
		t.Fatal(err)
	}
	files, err := store.fs.ReadDir(store.workloadDir())
	if err != nil || len(files) != 1 {
		t.Fatalf("expired samples still retained: %d %v", len(files), err)
	}
}

func TestWorkloadConfirmedSpeedKeepsRequestedTier(t *testing.T) {
	start := time.Unix(1800000000, 0).UTC()
	s, err := New(fsutil.NewMemFS(), "/cache")
	if err != nil {
		t.Fatal(err)
	}
	r := s.NewWorkloadRecorder(start)
	h := r.Start(start, WorkloadTurn{Provider: "codex", Session: "s", Turn: "t", Speed: "fast"})
	r.ConfirmSpeed(start.Add(time.Second), h, "default")
	r.Finish(start.Add(2*time.Second), h, "served")
	r.ConfirmSpeed(start.Add(3*time.Second), h, "late")
	if err := r.Flush(start.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	summary, err := s.ReadWorkloadSummary(start.Add(time.Minute))
	if err != nil || len(summary.Classes) != 2 {
		t.Fatalf("report = %+v err=%v", summary, err)
	}
	for _, c := range summary.Classes {
		if c.Speed != "fast" || c.ActiveMS != 1000 || (c.ConfirmedSpeed == "" && c.Demand != 1) || (c.ConfirmedSpeed == "default" && c.Served != 1) || c.ConfirmedSpeed == "late" {
			t.Fatalf("unexpected workload tier counts: %+v", c)
		}
	}
}

func TestWorkloadCountsCompactionIndependentlyInSameTurn(t *testing.T) {
	now := time.Unix(1800000000, 0).UTC()
	s, err := New(fsutil.NewMemFS(), "/cache")
	if err != nil {
		t.Fatal(err)
	}
	r := s.NewWorkloadRecorder(now)
	r.Start(now, WorkloadTurn{Provider: "grok", Session: "s", Turn: "t", Kind: "turn"})
	r.Start(now, WorkloadTurn{Provider: "codex", Session: "s", Turn: "t", Kind: "compaction"})
	if err := r.Flush(now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	snap, err := s.ReadWorkloadSummary(now.Add(time.Minute))
	if err != nil || snap.ActiveSessions != 1 || snap.ActiveTurns != 2 || len(snap.Classes) != 2 || snap.Classes[0].Demand != 1 || snap.Classes[1].Demand != 1 {
		t.Fatalf("snapshot %+v: %v", snap, err)
	}
}
