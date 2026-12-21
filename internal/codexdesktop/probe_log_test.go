package codexdesktop

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/fsutil"
)

func TestProbeEventLogReclaimsSpaceAtLimit(t *testing.T) {
	root := filepath.Join(probeLogTestAnchor(t), "runtime")
	if err := PrivateDirectory(root); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "events.jsonl")
	record := []byte("{\"operation\":\"test\"}\n")
	for range 4 {
		if err := appendProbeLog(path, record, int64(3*len(record))); err != nil {
			t.Fatal(err)
		}
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, record) {
		t.Fatalf("event log after reaching limit = %q, %v", got, err)
	}
}

func TestProbeEventLogRepairsLegacyPermissions(t *testing.T) {
	root := filepath.Join(probeLogTestAnchor(t), "runtime")
	if err := PrivateDirectory(root); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "events.jsonl")
	if err := os.WriteFile(path, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	setLegacyProbeLogPermissions(t, path)
	if err := appendProbeLog(path, []byte("{}\n"), 32); err != nil {
		t.Fatal(err)
	}
	info, err := (fsutil.OSFileSystem{}).Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 || info.Size() != 6 {
		t.Fatalf("legacy event log mode = %o, size = %d", info.Mode().Perm(), info.Size())
	}
}

func TestProbeEventLogSkipsRoutineSuccess(t *testing.T) {
	root := filepath.Join(probeLogTestAnchor(t), "runtime")
	if err := PrivateDirectory(root); err != nil {
		t.Fatal(err)
	}
	probe := &Probe{settings: Settings{RuntimeRoot: root}, options: ProbeOptions{Now: time.Now}}
	probe.event(map[string]any{"method": "GET", "status": 200})
	probe.event(map[string]any{"method": "GET", "status": 503})
	got, err := os.ReadFile(filepath.Join(root, "events.jsonl"))
	if err != nil || bytes.Contains(got, []byte(`"status":200`)) || !bytes.Contains(got, []byte(`"status":503`)) {
		t.Fatalf("persisted events = %q, %v", got, err)
	}
}
