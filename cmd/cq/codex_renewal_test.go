//go:build darwin || linux || freebsd || openbsd || netbsd || dragonfly || windows

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/auth"
	"github.com/jacobcxdev/cq/internal/compat"
	"github.com/jacobcxdev/cq/internal/fsutil"
	codexprov "github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/proxy"
	"github.com/jacobcxdev/cq/internal/testutil"
	"github.com/jacobcxdev/cq/internal/userdirs"
)

func TestCodexManagedRenewalAcrossOwners(t *testing.T) {
	var calls atomic.Int32
	client := testDoer(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/oauth/token" || r.Method != http.MethodPost {
			return nil, errors.New("unexpected request")
		}
		n := calls.Add(1)
		body := fmt.Sprintf(`{"access_token":"access-%d","refresh_token":"refresh-%d","expires_in":7200}`, n, n)
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	ctx := t.Context()
	open, refresh := managedRenewalFixture(t, client)
	owner, err := open(true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if owner != nil {
			_ = owner.Close()
		}
	})
	if !owner.Owner() {
		t.Fatal("expected isolated owner")
	}
	now := time.Now()
	id := fakeRefreshCodexJWT("test@example.test", "acct", "user", now.Add(-time.Hour))
	ref, rev, err := owner.SaveLogin(ctx, codexprov.LoginCredential{
		Tokens: auth.CodexTokenResponse{AccessToken: id, IDToken: id, RefreshToken: "refresh-0"},
		Claims: auth.DecodeCodexClaims(id), CreatedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	check := func(at time.Time, wantChanged bool, wantCalls int32) {
		t.Helper()
		changed, err := refresh(at)
		if err != nil || changed != wantChanged || calls.Load() != wantCalls {
			t.Fatalf("scheduled refresh changed=%t calls=%d err=%v, want %t and %d", changed, calls.Load(), err, wantChanged, wantCalls)
		}
	}
	check(now, true, 1)
	peer, err := open(false)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	if peer.Owner() {
		t.Fatal("worker also became owner")
	}
	if _, err := peer.Refresh(ctx, ref, rev); !errors.Is(err, codexprov.ErrStaleRevision) {
		t.Fatalf("old revision: %v", err)
	}
	if err := owner.Close(); err != nil {
		t.Fatal(err)
	}
	owner = nil
	check(now, false, 1)
	check(now.Add(105*time.Minute), true, 2)
	check(now, false, 2)
}

type renewalHomeFS struct {
	fsutil.OSFileSystem
	home string
}

func (fs renewalHomeFS) UserHomeDir() (string, error) { return fs.home, nil }

func managedRenewalFixture(t *testing.T, client testDoer) (func(bool) (*codexprov.CredentialControl, error), func(time.Time) (bool, error)) {
	t.Helper()
	ctx := t.Context()
	unexpectedRecovery := codexprov.CredentialEndpointRecoveryRecorderFunc(func() error {
		t.Error("fresh owner election reported recovery of a stale endpoint")
		return nil
	})
	if runtime.GOOS == "windows" {
		// The registered Windows folders ignore HOME and XDG overrides. Scope both
		// the named pipe and every new coordinator to the same temporary profile.
		home := testutil.PrivateRoot(t)
		state := filepath.Join(home, "state")
		fs := renewalHomeFS{testutil.PrivateFS(t, state), home}
		open := func(recovering bool) (*codexprov.CredentialControl, error) {
			store, err := codexprov.NewManagedStore(fs)
			if err != nil {
				return nil, err
			}
			store.EnsureEpoch = func() error { return compat.EnsureEpoch(fs, filepath.Join(state, "epoch"), compat.CurrentEpoch) }
			coordinator, err := codexprov.NewCredentialCoordinator(store, state)
			if err != nil {
				return nil, err
			}
			coordinator.RefreshExchange = func(ctx context.Context, token string) (*auth.CodexTokenResponse, error) {
				return auth.RefreshCodexToken(ctx, client, token)
			}
			path := codexprov.DefaultCredentialControlPath(state)
			initialise := codexprov.RefreshOwnerInitializer(proxy.OpenCodexRefreshAuthority)
			if recovering {
				return codexprov.OpenRecoveringCredentialControlPreparedWithLegacyMaintenanceVerifierAndRecoveryRecorder(
					ctx, path, coordinator, initialise, nil, unexpectedRecovery,
				)
			}
			return codexprov.OpenCredentialControlPrepared(ctx, path, coordinator, initialise)
		}
		return open, func(at time.Time) (bool, error) {
			control, err := open(false)
			if err != nil {
				return false, err
			}
			defer control.Close()
			return refreshManagedCodexAuthority(ctx, control, at)
		}
	}
	// Keep the default path integration check on Unix with a short socket path.
	tmp, err := os.MkdirTemp("/tmp", "cq-renew-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(tmp); err != nil {
			t.Error(err)
		}
	})
	home, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
	t.Setenv("XDG_CONFIG_HOME", home)
	roots, err := userdirs.Default()
	if err != nil || roots.State != filepath.Join(home, "cq", "state") {
		t.Fatal("failed to isolate credential state")
	}
	fs := fsutil.OSFileSystem{}
	return func(recovering bool) (*codexprov.CredentialControl, error) {
		if recovering {
			return codexprov.OpenDefaultRecoveringCredentialRefreshControlWithLegacyMaintenanceVerifierAndRecoveryRecorder(
				ctx, fs, client, nil, unexpectedRecovery, proxy.OpenCodexRefreshAuthority,
			)
		}
		return codexprov.OpenDefaultCredentialRefreshControl(ctx, fs, client, proxy.OpenCodexRefreshAuthority)
	}, func(at time.Time) (bool, error) { return refreshCodexAccounts(ctx, client, at.UnixMilli()) }
}
