package proxy

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/testutil"
)

func TestWindowsRoutingJournalUpgrade(t *testing.T) {
	for _, tc := range []struct {
		name                              string
		shared, linked, damaged, readable bool
	}{
		{name: "inherited"},
		{name: "read-only access for others", readable: true},
		{name: "writable by others", shared: true},
		{name: "hard link", linked: true},
		{name: "damaged", damaged: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := testutil.PrivateRoot(t)
			path := filepath.Join(dir, "codex-routing-mode.json")
			http, ws := DefaultCodexRoutingRequirements("build", "client")
			open := func() (*CodexRoutingRuntime, error) { return openCodexRoutingRuntimeAt(dir, &Config{}, http, ws) }
			first, err := open()
			if err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			// The old writer created a sibling with os.WriteFile and renamed
			// it over the journal. On Windows 0600 still inherits the ACL.
			if tc.damaged {
				data = []byte("{")
			}
			if err := os.WriteFile(path+".tmp", data, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(path+".tmp", path); err != nil {
				t.Fatal(err)
			}
			if tc.readable {
				testutil.SetMode(t, path, 0o644)
			}
			if tc.shared {
				testutil.SetMode(t, path, 0o666)
			}
			if tc.linked {
				if err := os.Link(path, path+".link"); err != nil {
					t.Fatal(err)
				}
			}
			fs := fsutil.OSFileSystem{}
			before, err := fs.Lstat(path)
			if err != nil || before.Mode().Perm() == 0o600 {
				t.Fatal("expected legacy ACL", err)
			}
			// Elevated Windows writers can default to the Administrators group.
			// Ordinary cache files must still require the individual user.
			if fsutil.ValidateSecureOwner(fs, before) != nil && fsutil.ValidateExternalCacheFile(fs, before) == nil {
				t.Fatal("accepted a group-owned file as a user-owned cache")
			}
			if !tc.damaged {
				if _, err := loadCodexRoutingJournal(dir); err != nil {
					t.Fatal(err)
				}
				if info, err := fs.Lstat(path); err != nil || info.Mode() != before.Mode() {
					t.Fatal("status read changed journal permissions")
				}
			}
			next, err := open()
			if tc.shared || tc.linked || tc.damaged {
				if err == nil {
					t.Fatal("accepted unsafe journal")
				}
				after, readErr := os.ReadFile(path)
				info, statErr := fs.Lstat(path)
				if readErr != nil || statErr != nil || !bytes.Equal(after, data) || info.Mode() != before.Mode() {
					t.Fatal("changed unsafe journal")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			info, err := fs.Lstat(path)
			if err != nil || info.Mode().Perm() != 0o600 {
				t.Fatal("replacement is not private", err)
			}
			if err := fsutil.ValidateSecureOwner(fs, info); err != nil {
				t.Fatal("routing journal owner was not restored", err)
			}
			again, err := open()
			if err != nil {
				t.Fatal(err)
			}
			for _, got := range []*CodexRoutingRuntime{next, again} {
				if got.HTTP.ModeEpoch != first.HTTP.ModeEpoch || got.WebSocket.ModeEpoch != first.WebSocket.ModeEpoch {
					t.Fatal("upgrade reset routing epochs")
				}
			}
		})
	}
}
