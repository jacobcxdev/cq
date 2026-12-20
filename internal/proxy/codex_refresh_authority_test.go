package proxy

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/jacobcxdev/cq/internal/auth"
	"github.com/jacobcxdev/cq/internal/fsutil"
	codex "github.com/jacobcxdev/cq/internal/provider/codex"
)

type refreshTestOwner struct{ err error }

func (o refreshTestOwner) AssertOwner() error { return o.err }

type refreshTestHome struct {
	fsutil.OSFileSystem
	root string
}

func (fs refreshTestHome) UserHomeDir() (string, error) { return fs.root, nil }

func TestCodexRefreshAuthority(t *testing.T) {
	base, disk := leaseJournalPrivateTestDir(t)
	root := filepath.Join(base, "state")
	if err := fsutil.EnsureSecureDirectory(disk, root); err != nil {
		t.Fatal(err)
	}
	fs := refreshTestHome{disk, root}
	ctx := t.Context()
	if _, _, err := OpenCodexRefreshAuthority(ctx, refreshTestOwner{codex.ErrCredentialOwnerRevoked}, fs, root); !errors.Is(err, codex.ErrCredentialOwnerRevoked) {
		t.Fatalf("revoked owner: %v", err)
	}
	path := filepath.Join(root, "codex-refresh", "authority.key")
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("revoked owner created state")
	}
	store, err := codex.NewManagedStore(fs)
	if err != nil {
		t.Fatal(err)
	}
	store.EnsureEpoch = func() error { return nil }
	record, err := store.SaveNew(codex.LoginCredential{Tokens: auth.CodexTokenResponse{AccessToken: "access-0", RefreshToken: "refresh-0", IDToken: "id"}, Claims: auth.CodexClaims{AccountID: "account", UserID: "user", Email: "test@example.test"}})
	if err != nil {
		t.Fatal(err)
	}
	ref := codex.CandidateRef{AccountKey: record.Metadata.AccountKey, CandidateID: record.Metadata.CandidateID}
	revision := record.Metadata.Revision
	// Reopen the real journal between every rotation. Exercise pruning too.
	for n := 1; n <= 4; n++ {
		func() {
			caps, closeAuthority, err := OpenCodexRefreshAuthority(ctx, refreshTestOwner{}, fs, root)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := closeAuthority(); err != nil {
					t.Error(err)
				}
			}()
			coordinator, err := codex.NewCredentialCoordinatorWithAuthority(store, root, caps)
			clear(caps.RootKey)
			if err != nil {
				t.Fatal(err)
			}
			defer coordinator.RefreshMutations.(*codex.RefreshMutationStore).Close()
			defer coordinator.CredentialOwner.(*codex.CredentialOwnerStore).Close()
			coordinator.RefreshExchange = func(_ context.Context, old string) (*auth.CodexTokenResponse, error) {
				if old != fmt.Sprintf("refresh-%d", n-1) {
					return nil, errors.New("wrong revision")
				}
				return &auth.CodexTokenResponse{AccessToken: fmt.Sprintf("access-%d", n), RefreshToken: fmt.Sprintf("refresh-%d", n), ExpiresIn: 3600}, nil
			}
			var broker codex.CredentialRefreshBroker = coordinator
			// The Unix socket path is covered by the scheduled CLI test. Exercise
			// Windows named-pipe delegation in this isolated store instead.
			if runtime.GOOS == "windows" {
				endpoint := codex.DefaultCredentialControlPath(root)
				owner, err := codex.OpenCredentialControl(endpoint, coordinator)
				if err != nil {
					t.Fatal(err)
				}
				defer owner.Close()
				peer, err := codex.OpenCredentialControl(endpoint, coordinator)
				if err != nil {
					t.Fatal(err)
				}
				defer peer.Close()
				if !owner.Owner() || peer.Owner() {
					t.Fatal("expected exactly one credential owner")
				}
				broker = peer
			}
			renewed, err := broker.Refresh(ctx, ref, revision)
			if err != nil {
				t.Fatalf("rotation %d: %v", n, err)
			}
			if renewed.Revision == revision {
				t.Fatal("revision did not advance")
			}
			revision = renewed.Revision
		}()
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, _, err := OpenCodexRefreshAuthority(ctx, refreshTestOwner{}, fs, root); err == nil {
		t.Fatal("accepted populated journal with missing key")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("regenerated missing key")
	}
}
