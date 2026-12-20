//go:build darwin || linux

package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/auth"
	"github.com/jacobcxdev/cq/internal/fsutil"
	codexprov "github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/proxy"
	"github.com/jacobcxdev/cq/internal/userdirs"
)

// Use a short, private socket path. Both the proxy owner and standalone job
// must discover only this synthetic account, never the developer's profile.
func TestCodexManagedRenewalAcrossOwners(t *testing.T) {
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
	fs := fsutil.OSFileSystem{}
	owner, err := codexprov.OpenDefaultRecoveringCredentialRefreshControlWithLegacyMaintenanceVerifierAndRecoveryRecorder(
		ctx, fs, client, nil,
		codexprov.CredentialEndpointRecoveryRecorderFunc(func() error { return nil }),
		proxy.OpenCodexRefreshAuthority,
	)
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
		changed, err := refreshCodexAccounts(ctx, client, at.UnixMilli())
		if err != nil || changed != wantChanged || calls.Load() != wantCalls {
			t.Fatalf("scheduled refresh changed=%t calls=%d err=%v, want %t and %d", changed, calls.Load(), err, wantChanged, wantCalls)
		}
	}
	check(now, true, 1)
	peer, err := codexprov.OpenDefaultCredentialRefreshControl(ctx, fs, client, proxy.OpenCodexRefreshAuthority)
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
