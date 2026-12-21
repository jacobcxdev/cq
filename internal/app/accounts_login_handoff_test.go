//go:build darwin || linux || freebsd || openbsd || netbsd || dragonfly || windows

package app

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/auth"
	"github.com/jacobcxdev/cq/internal/httputil"
	codexprov "github.com/jacobcxdev/cq/internal/provider/codex"
)

func TestRunCodexLoginSurvivesOwnerHandoffDuringOAuth(t *testing.T) {
	// Windows derives the pipe name from the path. Unix socket names need a short root.
	var dir string
	if runtime.GOOS == "windows" {
		dir = t.TempDir()
	} else {
		root, err := filepath.EvalSymlinks("/tmp")
		if err != nil {
			t.Fatal(err)
		}
		dir, err = os.MkdirTemp(root, "cq-login-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
	}
	path := filepath.Join(dir, "credential.sock")
	fs, _, state := codexLoginFixture(t)
	store, err := codexprov.NewManagedStore(fs)
	if err != nil {
		t.Fatal(err)
	}
	coordinator, err := codexprov.NewCredentialCoordinator(store, state)
	if err != nil {
		t.Fatal(err)
	}
	owner, err := codexprov.OpenCredentialControl(path, coordinator)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = owner.Close() }()
	login := func(context.Context, httputil.Doer) (*auth.CodexTokenResponse, *auth.CodexClaims, error) {
		if err := owner.Close(); err != nil {
			t.Fatal(err)
		}
		replacement, err := codexprov.OpenCredentialControl(path, coordinator)
		if err != nil {
			t.Fatal(err)
		}
		owner = replacement
		claims := auth.CodexClaims{Email: "user@example.test", AccountID: "account", UserID: "user"}
		return &auth.CodexTokenResponse{IDToken: appCodexJWT(claims.Email, claims.AccountID, claims.UserID), AccessToken: "test-access", RefreshToken: "test-refresh"}, &claims, nil
	}
	var output bytes.Buffer
	err = runCodexLoginWithAdmin(t.Context(), nil, false, login, time.Now, &output, func() (codexprov.CredentialAdmin, error) {
		return codexprov.OpenCredentialControl(path, nil)
	})
	if err != nil {
		t.Fatal(err)
	}
	inventory, err := owner.List(t.Context())
	if err != nil || len(inventory.Accounts) != 1 || inventory.Accounts[0].Identity.AccountID != "account" {
		t.Fatalf("account missing from replacement owner, error=%v", err)
	}
}
