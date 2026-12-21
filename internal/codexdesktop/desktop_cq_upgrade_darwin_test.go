package codexdesktop

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/jacobcxdev/cq/internal/dots"
	"github.com/jacobcxdev/cq/internal/installstate"
)

func TestDarwinDesktopUpgradeRequiresSameIdleInstance(t *testing.T) {
	for _, test := range []struct {
		name                       string
		first, last                int
		idle, exited, failed, want bool
	}{
		{"closed or unmanaged", 0, 0, true, true, false, false},
		{"turn running", 25, 25, false, true, false, false},
		{"changed ownership", 25, 26, true, true, false, false},
		{"declined quit", 25, 25, true, false, false, false},
		{"failed quit", 25, 25, true, false, true, false},
		{"idle", 25, 25, true, true, false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			match := func() int {
				calls++
				if calls == 1 {
					return test.first
				}
				return test.last
			}
			closed, err := closeIdleDarwinDesktop(t.Context(), match, func() bool { return test.idle }, func(_ context.Context, pid int) (bool, error) {
				if pid != 25 || !test.idle || test.first != test.last {
					t.Fatal("unsafe quit")
				}
				if test.failed {
					return false, errors.New("quit failed")
				}
				return test.exited, nil
			})
			if closed != test.want || (err != nil) != test.failed {
				t.Fatalf("closed %t error %v", closed, err)
			}
		})
	}
}

func TestDarwinDesktopStagedRuntimeIdentity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "helper")
	if err := os.WriteFile(path, []byte("old"), 0o700); err != nil {
		t.Fatal(err)
	}
	digest, err := installstate.DigestFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var cache darwinDesktopDigest
	if current, err := cache.matches(path, digest); err != nil || !current {
		t.Fatalf("current %t %v", current, err)
	}
	next := path + ".new"
	if err := os.WriteFile(next, []byte("new"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(next, path); err != nil {
		t.Fatal(err)
	}
	if current, err := cache.matches(path, digest); err != nil || current {
		t.Fatalf("replaced %t %v", current, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(next, path); err != nil {
		t.Fatal(err)
	}
	if current, err := cache.matches(path, digest); err == nil || current {
		t.Fatalf("symlink %t %v", current, err)
	}
}

func TestDarwinDesktopCatalogueLaunchRecord(t *testing.T) {
	c, s := controllerFixture(t)
	if stale, err := c.DesktopCatalogueStale(); err != nil || stale {
		t.Fatalf("unlaunched: %v %v", stale, err)
	}
	if err := SaveJSON(filepath.Join(s.RuntimeRoot, "launch.json"), desktopLaunchRevision{Revision: s.CatalogueRevision(), Archive: s.ASARSHA256}); err != nil {
		t.Fatal(err)
	}
	delete(s.Dots, dots.StableHandle("fixture-secondary", "profile-fixture-secondary"))
	if err := SaveJSON(filepath.Join(c.Root, "settings.json"), s); err != nil {
		t.Fatal(err)
	}
	if stale, err := c.DesktopCatalogueStale(); err != nil || !stale {
		t.Fatalf("changed roster: %v %v", stale, err)
	}
}
