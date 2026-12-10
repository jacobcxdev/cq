package opencodego

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/credentials"
	"github.com/jacobcxdev/cq/internal/fsutil"
)

func TestSessionAuthoritySavesPrivateEncryptedSession(t *testing.T) {
	ctx := context.Background()
	a, fsys, session, _ := sessionAuthorityFixture(t)
	if _, err := a.Read(); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read absent session: %v", err)
	}
	if err := a.Save(ctx, session); err != nil {
		t.Fatal(err)
	}
	if got, err := a.Fresh(ctx); err != nil || !sameSession(got, session) {
		t.Fatalf("read saved session: %v", err)
	}
	for _, filename := range []string{oauthSessionFile, oauthKeyFile, oauthLockFile} {
		if err := fsutil.ValidateSecureRegularFile(fsys, filepath.Join(a.ConfigDir, filename)); err != nil {
			t.Fatalf("%s is not private: %v", filename, err)
		}
	}
	path := filepath.Join(a.ConfigDir, oauthSessionFile)
	data, err := fsys.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{session.AccessToken, session.RefreshToken, session.Email} {
		if bytes.Contains(data, []byte(value)) {
			t.Fatal("stored session contains plaintext")
		}
	}
	data[len(data)-1] ^= 1
	if err := fsys.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Read(); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("corrupt OAuth file must fail closed: %v", err)
	}
}

func TestSessionAuthorityKeepsSeparateLogins(t *testing.T) {
	a, _, first, _ := sessionAuthorityFixture(t)
	second := first
	second.MemberID = "second-member"
	second.WorkspaceID = "second-workspace"
	second.Email = "second@example.test"
	second.AccessToken = "second-access"
	second.RefreshToken = "second-refresh"
	if err := a.Save(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	if err := a.Save(t.Context(), second); err != nil {
		t.Fatal(err)
	}
	accounts, err := a.ReadAll()
	if err != nil || len(accounts) != 2 || !sameSession(accounts[0], first) || !sameSession(accounts[1], second) {
		t.Fatalf("separate logins not retained: count=%d, err=%v", len(accounts), err)
	}
	updated := first
	updated.AccessToken = "updated-first-access"
	updated.RefreshToken = "updated-first-refresh"
	if err := a.Save(t.Context(), updated); err != nil {
		t.Fatal(err)
	}
	accounts, err = a.ReadAll()
	if err != nil || len(accounts) != 2 || !sameSession(accounts[0], updated) || !sameSession(accounts[1], second) {
		t.Fatalf("re-login changed another account: count=%d, err=%v", len(accounts), err)
	}
}

func TestSessionAuthoritySelectsUniquePreferredEmail(t *testing.T) {
	a, _, first, _ := sessionAuthorityFixture(t)
	second := first
	second.MemberID, second.WorkspaceID, second.Email = "other", "other-workspace", "other@example.test"
	second.AccessToken, second.RefreshToken = "other-access", "other-refresh"
	for _, session := range []OAuthSession{first, second} {
		if err := a.Save(t.Context(), session); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.Preferred(); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected automatic account selection: %v", err)
	}
	if _, err := a.SetPreferred(t.Context(), "unknown@example.test"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected unknown account to fail: %v", err)
	}
	if got, err := a.SetPreferred(t.Context(), strings.ToUpper(second.Email)); err != nil || !sameSession(got, second) {
		t.Fatalf("select account by email: %v", err)
	}
	if got, err := a.Preferred(); err != nil || !sameSession(got, second) {
		t.Fatalf("read preferred account: %v", err)
	}
	if _, err := a.SetPreferred(t.Context(), first.Email); err != nil {
		t.Fatal(err)
	}
	duplicate := second
	duplicate.WorkspaceID = "duplicate-workspace"
	duplicate.Email = strings.ToUpper(second.Email)
	if err := a.Save(t.Context(), duplicate); err != nil {
		t.Fatal(err)
	}
	if _, err := a.SetPreferred(t.Context(), second.Email); err == nil {
		t.Fatal("accepted an email shared by multiple workspaces")
	}
	if got, err := a.Preferred(); err != nil || !sameSession(got, first) {
		t.Fatalf("ambiguous selection changed preference: %v", err)
	}
	accounts, err := a.ReadAll()
	if err != nil || len(accounts) != 3 || !sameSession(accounts[0], first) ||
		!sameSession(accounts[1], second) || !sameSession(accounts[2], duplicate) {
		t.Fatalf("preference changed saved logins: count=%d, err=%v", len(accounts), err)
	}
}

func TestSessionAuthorityPreservesPreferenceAcrossRefreshAndRelogin(t *testing.T) {
	a, _, first, now := sessionAuthorityFixture(t)
	if err := a.Save(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	if _, err := a.SetPreferred(t.Context(), first.Email); err != nil {
		t.Fatal(err)
	}
	*now = first.ExpiresAt
	refreshed := first
	refreshed.AccessToken, refreshed.RefreshToken = "refreshed-access", "refreshed-refresh"
	refreshed.ExpiresAt = now.Add(time.Hour)
	a.Exchange = func(context.Context, OAuthSession) (OAuthSession, error) { return refreshed, nil }
	if _, err := a.FreshFor(t.Context(), first.MemberID, first.WorkspaceID); err != nil {
		t.Fatal(err)
	}
	if got, err := a.Preferred(); err != nil || !sameSession(got, refreshed) {
		t.Fatalf("refresh lost preference: %v", err)
	}
	relogin := refreshed
	relogin.AccessToken, relogin.RefreshToken = "relogin-access", "relogin-refresh"
	relogin.Email = "updated@example.test"
	if err := a.Save(t.Context(), relogin); err != nil {
		t.Fatal(err)
	}
	if got, err := a.Preferred(); err != nil || !sameSession(got, relogin) {
		t.Fatalf("re-login lost preference: %v", err)
	}
}

func TestSessionAuthorityMigratesLegacyRecord(t *testing.T) {
	a, fsys, first, _ := sessionAuthorityFixture(t)
	if err := a.Save(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	store, err := a.open()
	if err != nil {
		t.Fatal(err)
	}
	aead, err := store.cipher()
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := json.Marshal(sessionRecord{Session: first})
	if err != nil {
		t.Fatal(err)
	}
	sealed := aead.Seal([]byte{oauthFileVersion}, nil, legacy, []byte(oauthSessionFile))
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := fsys.WriteFile(filepath.Join(a.ConfigDir, oauthSessionFile), sealed, 0o600); err != nil {
		t.Fatal(err)
	}
	second := first
	second.MemberID, second.WorkspaceID, second.Email = "other", "other-workspace", "other@example.test"
	second.AccessToken, second.RefreshToken = "other-access", "other-refresh"
	if err := a.Save(t.Context(), second); err != nil {
		t.Fatal(err)
	}
	accounts, err := a.ReadAll()
	if err != nil || len(accounts) != 2 || !sameSession(accounts[0], first) || !sameSession(accounts[1], second) {
		t.Fatalf("legacy migration lost an account: count=%d, err=%v", len(accounts), err)
	}
}

func TestSessionAuthorityRefreshFailureIsAccountScoped(t *testing.T) {
	a, _, first, now := sessionAuthorityFixture(t)
	second := first
	second.MemberID, second.WorkspaceID, second.Email = "other", "other-workspace", "other@example.test"
	second.AccessToken, second.RefreshToken = "other-access", "other-refresh"
	second.ExpiresAt = now.Add(2 * time.Hour)
	if err := a.Save(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	if err := a.Save(t.Context(), second); err != nil {
		t.Fatal(err)
	}
	*now = first.ExpiresAt
	a.Exchange = func(context.Context, OAuthSession) (OAuthSession, error) { return OAuthSession{}, ErrOAuthRejected }
	if _, err := a.FreshFor(t.Context(), first.MemberID, first.WorkspaceID); !errors.Is(err, ErrOAuthRejected) {
		t.Fatalf("first refresh: %v", err)
	}
	if got, err := a.FreshFor(t.Context(), second.MemberID, second.WorkspaceID); err != nil || !sameSession(got, second) {
		t.Fatalf("other account blocked by failed refresh: %v", err)
	}
}

func TestSessionAuthorityAbsentInInheritedConfigDirectory(t *testing.T) {
	authority, fsys, _, _ := sessionAuthorityFixture(t)
	if err := fsys.Chmod(authority.ConfigDir, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := authority.Fresh(t.Context()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("absent session: %v", err)
	}
	if err := fsys.WriteFile(filepath.Join(authority.ConfigDir, oauthSessionFile), []byte("untrusted"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := authority.Fresh(t.Context()); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("session under non-private directory must fail closed: %v", err)
	}
}

func TestSessionAuthoritySerialisesConcurrentRefresh(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	a, _, session, now := sessionAuthorityFixture(t)
	if err := a.Save(ctx, session); err != nil {
		t.Fatal(err)
	}
	*now = session.ExpiresAt.Add(-time.Second)
	refreshed := session
	refreshed.AccessToken = "new-access-to-open-code"
	refreshed.RefreshToken = "new-refresh-to-open-code"
	refreshed.ExpiresAt = now.Add(time.Hour)
	entered, release := make(chan struct{}), make(chan struct{})
	var attempts atomic.Int32
	a.Exchange = func(ctx context.Context, prior OAuthSession) (OAuthSession, error) {
		if attempts.Add(1) == 1 {
			close(entered)
		}
		if !sameSession(prior, session) {
			t.Error("exchange received a different session")
		}
		select {
		case <-ctx.Done():
			return OAuthSession{}, ctx.Err()
		case <-release:
			return refreshed, nil
		}
	}
	results := make(chan error, 2)
	run := func(authority SessionAuthority) {
		defer func() {
			if recover() != nil {
				results <- errors.New("session fetch panicked")
			}
		}()
		if got, err := authority.Fresh(ctx); err != nil {
			results <- err
		} else if !sameSession(got, refreshed) {
			results <- errors.New("unexpected session after refresh")
		} else {
			results <- nil
		}
	}
	go run(a)
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("refresh exchange did not start")
	}

	// The first exchange has marked the record pending, but still owns the
	// lock. A second process must wait for the committed result.
	go run(a)
	select {
	case err := <-results:
		close(release)
		t.Fatalf("returned while another refresh owned the store: %v", err)
	case <-time.After(35 * time.Millisecond):
		close(release)
	}
	for range 2 {
		select {
		case err := <-results:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal("refresh readers did not complete")
		}
	}
	if got := attempts.Load(); got != 1 {
		t.Fatalf("refresh attempts = %d, want 1", got)
	}
}

func TestSessionAuthorityRequiresLoginAfterFailedRotation(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
		want error
	}{
		{"uncertain", errors.New("refresh failed for secret-access-token"), credentials.ErrOutcomeIndeterminate},
		{"rejected", ErrOAuthRejected, ErrOAuthRejected},
		{"changed workspace", nil, credentials.ErrOutcomeIndeterminate},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			a, _, session, now := sessionAuthorityFixture(t)
			if err := a.Save(ctx, session); err != nil {
				t.Fatal(err)
			}
			*now = session.ExpiresAt
			var attempts int
			a.Exchange = func(context.Context, OAuthSession) (OAuthSession, error) {
				attempts++
				other := session
				other.RefreshToken = "new-refresh"
				other.WorkspaceID = "another-workspace"
				other.ExpiresAt = now.Add(time.Hour)
				return other, test.err
			}
			for range 2 {
				if _, err := a.Fresh(ctx); !errors.Is(err, test.want) || strings.Contains(err.Error(), session.AccessToken) {
					t.Fatalf("failed rotation classification: %v", err)
				}
			}
			if attempts != 1 {
				t.Fatalf("refresh attempts = %d, want 1", attempts)
			}
			if got, err := a.Read(); err != nil || !sameSession(got, session) {
				t.Fatalf("failed rotation changed saved identity: %v", err)
			}
			newLogin := session
			newLogin.WorkspaceID = "new-approved-workspace"
			newLogin.MemberID = "different-verified-member"
			newLogin.RefreshToken = "fresh-login-refresh"
			newLogin.ExpiresAt = now.Add(time.Hour)
			if err := a.Save(ctx, newLogin); err != nil {
				t.Fatal(err)
			}
			if got, err := a.Fresh(ctx); err != nil || !sameSession(got, newLogin) {
				t.Fatalf("new login did not replace expired session: %v", err)
			}
		})
	}
}

func TestSessionAuthorityRejectsRefreshCommitAfterLockReplacement(t *testing.T) {
	ctx := context.Background()
	a, fsys, session, now := sessionAuthorityFixture(t)
	if err := a.Save(ctx, session); err != nil {
		t.Fatal(err)
	}
	*now = session.ExpiresAt
	a.Exchange = func(context.Context, OAuthSession) (OAuthSession, error) {
		lock := filepath.Join(a.ConfigDir, oauthLockFile)
		if err := fsys.Remove(lock); err != nil {
			t.Fatal(err)
		}
		if err := fsys.WriteFile(lock, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		next := session
		next.AccessToken = "new-access"
		next.RefreshToken = "new-refresh"
		next.ExpiresAt = now.Add(time.Hour)
		return next, nil
	}
	if _, err := a.Fresh(ctx); !errors.Is(err, credentials.ErrOutcomeIndeterminate) {
		t.Fatalf("refresh after owner-lock replacement: %v", err)
	}
	if got, err := a.Read(); err != nil || !sameSession(got, session) {
		t.Fatalf("replaced owner lock admitted refresh commit: %v", err)
	}
}

func TestSessionAuthorityRejectsInsecureExistingFile(t *testing.T) {
	ctx := context.Background()
	a, fsys, session, _ := sessionAuthorityFixture(t)
	if err := a.Save(ctx, session); err != nil {
		t.Fatal(err)
	}
	if err := fsys.Chmod(filepath.Join(a.ConfigDir, oauthSessionFile), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Read(); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("insecure OAuth file must fail closed: %v", err)
	}
	if err := a.Save(ctx, session); err == nil {
		t.Fatal("save accepted an insecure OAuth file")
	}
}

func sessionAuthorityFixture(t *testing.T) (SessionAuthority, *fsutil.MemFS, OAuthSession, *time.Time) {
	t.Helper()
	fsys := fsutil.NewMemFS()
	dir := filepath.Join(string(filepath.Separator), "cq")
	if err := fsys.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, time.November, 18, 15, 30, 0, 0, time.UTC)
	a := SessionAuthority{FS: fsys, ConfigDir: dir, Now: func() time.Time { return now }}
	session := OAuthSession{
		AccessToken: "secret-access-token", RefreshToken: "secret-refresh-token",
		MemberID: "verified-member", WorkspaceID: "approved-workspace",
		Email: "go-member@example.test", ExpiresAt: now.Add(time.Hour),
	}
	return a, fsys, session, &now
}

func sameSession(a, b OAuthSession) bool {
	return a.AccessToken == b.AccessToken && a.RefreshToken == b.RefreshToken &&
		a.MemberID == b.MemberID && a.WorkspaceID == b.WorkspaceID && a.Email == b.Email &&
		a.ExpiresAt.Equal(b.ExpiresAt)
}

func TestSessionAuthorityRemovesOnlySelectedWorkspace(t *testing.T) {
	ctx := context.Background()
	a, _, first, _ := sessionAuthorityFixture(t)
	second := first
	second.WorkspaceID = "another-workspace"
	for _, session := range []OAuthSession{first, second} {
		if err := a.Save(ctx, session); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.Remove(ctx, []string{first.Email}, "", false); err == nil {
		t.Fatal("ambiguous email removed an account")
	}
	if _, err := a.Remove(ctx, []string{"missing@example.test"}, "", false); err == nil {
		t.Fatalf("unknown email: %v", err)
	}
	if emails, err := a.Remove(ctx, []string{strings.ToUpper(second.Email)}, second.WorkspaceID, false); err != nil || len(emails) != 1 || emails[0] != second.Email {
		t.Fatalf("remove workspace: %q, %v", emails, err)
	}
	if _, err := a.FreshFor(ctx, second.MemberID, second.WorkspaceID); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("removed workspace still available for routing: %v", err)
	}
	if _, err := a.SetPreferred(ctx, first.Email); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Remove(ctx, []string{first.Email}, "", false); err != nil {
		t.Fatalf("remove last account: %v", err)
	}
	if _, err := a.ReadAll(); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("removed accounts remain discoverable: %v", err)
	}
	if _, err := a.Preferred(); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("removed preference remains active: %v", err)
	}
	if err := a.Save(ctx, second); err != nil {
		t.Fatalf("sign in again after removing all accounts: %v", err)
	}
	if got, err := a.Read(); err != nil || !sameSession(got, second) {
		t.Fatalf("read new login: %v", err)
	}
}

func TestSessionAuthorityRemovesBatchAtomically(t *testing.T) {
	ctx := context.Background()
	a, _, first, _ := sessionAuthorityFixture(t)
	second := first
	second.Email = "second@example.test"
	second.MemberID = "second-member"
	for _, session := range []OAuthSession{first, second} {
		if err := a.Save(ctx, session); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.Remove(ctx, []string{first.Email, "missing@example.test"}, "", false); err == nil {
		t.Fatal("batch containing a missing account succeeded")
	}
	if got, err := a.ReadAll(); err != nil || len(got) != 2 || !sameSession(got[0], first) || !sameSession(got[1], second) {
		t.Fatalf("failed batch mutated account store: %v", err)
	}
	if removed, err := a.Remove(ctx, []string{second.Email, first.Email, strings.ToUpper(first.Email)}, "", false); err != nil || !slices.Equal(removed, []string{second.Email, first.Email}) {
		t.Fatalf("batch remove returned %v: %v", removed, err)
	}
	if _, err := a.ReadAll(); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("removed logins remain discoverable: %v", err)
	}
	for _, session := range []OAuthSession{first, second} {
		if err := a.Save(ctx, session); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.Remove(ctx, []string{first.Email}, "", true); err == nil {
		t.Fatal("--all accepted explicit emails")
	}
	if removed, err := a.Remove(ctx, nil, "", true); err != nil || !slices.Equal(removed, []string{first.Email, second.Email}) {
		t.Fatalf("remove all returned %v: %v", removed, err)
	}
	if removed, err := a.Remove(ctx, nil, "", true); err != nil || len(removed) != 0 {
		t.Fatalf("remove all should be idempotent: %v, %v", removed, err)
	}
}
