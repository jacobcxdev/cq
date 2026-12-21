package codex

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/auth"
	"github.com/jacobcxdev/cq/internal/fsutil"
)

func TestManagedRefreshStartupRecovery(t *testing.T) {
	for _, tc := range []struct {
		phase  string
		state  OperationState
		access string
	}{
		{"selected_anchor_durable", OperationReady, "access"},
		{"continuation_durable", OperationReady, "access"},
		{"refresh_attempt_durable", OperationRotationUncertain, "access"},
		{"refresh_result_durable", OperationReady, "refreshed-access"},
	} {
		t.Run(tc.phase, func(t *testing.T) {
			ctx := t.Context()
			store, state := renewalTestStore(t)
			m := newMemoryCredentialAuthorityBackend()
			o := newMemoryCredentialAuthorityBackendSharing(m)
			crashed := errors.New("simulated shutdown")
			stop := false
			hook := func(phase string) error {
				if stop && phase == tc.phase {
					return crashed
				}
				return nil
			}
			c := openTestRefreshOwner(t, store, state, m, o, hook, hook)
			ref, rev, err := c.SaveLogin(ctx, testLoginCredential())
			if err != nil {
				t.Fatal(err)
			}
			issued := time.Unix(1700000000, 0).UTC()
			c.Now = func() time.Time { return issued }
			c.RefreshExchange = successfulRefresh
			if _, err := c.Refresh(ctx, ref, rev); err != nil {
				t.Fatal(err)
			}
			another, err := c.Store.SaveNew(testLoginCredential())
			if err != nil {
				t.Fatal(err)
			}
			stop = true
			if _, err := c.Refresh(ctx, recordRef(another), another.Metadata.Revision); !errors.Is(err, crashed) {
				t.Fatalf("expected interruption: %v", err)
			}
			closeAuthorityCoordinator(t, c)

			restarted, err := NewCredentialCoordinator(c.Store, c.StateDir)
			if err != nil {
				t.Fatal(err)
			}
			restarted.Now = func() time.Time { return issued.Add(2 * time.Hour) }
			restarted.RefreshExchange = func(context.Context, string) (*auth.CodexTokenResponse, error) {
				t.Fatal("startup must never send OAuth requests")
				return nil, nil
			}
			control := &CredentialControl{owner: true, coordinator: restarted}
			defer control.Close()
			open := func(context.Context, CredentialOwnerCapability, fsutil.DurableFileSystem, string) (CredentialAuthorityCapabilities, func() error, error) {
				return CredentialAuthorityCapabilities{Role: CredentialAuthorityPrimary, LifecycleBound: true, RootKey: bytes.Repeat([]byte{0x73}, 32), RefreshMutationBackend: m, CredentialOwnerBackend: o}, func() error { return nil }, nil
			}
			if err := RefreshOwnerInitializer(open)(ctx, restarted, control); err != nil {
				t.Fatal(err)
			}
			if restarted.refreshAuthorityErr != nil {
				t.Fatal(restarted.refreshAuthorityErr)
			}
			loaded, err := restarted.Store.Load(another.Path)
			if err != nil {
				t.Fatal(err)
			}
			if loaded.Metadata.OperationState != tc.state || loaded.Credential.AccessToken != tc.access {
				t.Fatalf("recovery state %s, expected %s and matching material", loaded.Metadata.OperationState, tc.state)
			}
			if tc.phase == "refresh_result_durable" {
				if loaded.Document["cq_expires_at"] != float64(issued.Add(time.Hour).UnixMilli()) {
					t.Fatal("restart extended the opaque access token lifetime")
				}
			}
			first, err := restarted.loadRef(ref)
			if err != nil {
				t.Fatal(err)
			}
			restarted.RefreshExchange = successfulRefresh
			if _, err := restarted.Refresh(ctx, ref, first.Metadata.Revision); err != nil {
				t.Fatalf("unrelated account blocked: %v", err)
			}
		})
	}
}

func TestNewLoginRestoresRenewalAfterUncertainRotation(t *testing.T) {
	store, state := renewalTestStore(t)
	m := newMemoryCredentialAuthorityBackend()
	c := openTestRefreshOwner(t, store, state, m, newMemoryCredentialAuthorityBackendSharing(m), nil, nil)
	defer closeAuthorityCoordinator(t, c)
	login := testLoginCredential()
	login.Tokens.IDToken = fakeCodexJWT("refresh@test.invalid", "acct-refresh", "user-refresh", "plus")
	login.Claims = auth.DecodeCodexClaims(login.Tokens.IDToken)
	ref, rev, err := c.SaveLogin(t.Context(), login)
	if err != nil {
		t.Fatal(err)
	}
	c.RefreshExchange = func(context.Context, string) (*auth.CodexTokenResponse, error) { return nil, errors.New("lost reply") }
	if _, err := c.Refresh(t.Context(), ref, rev); err == nil {
		t.Fatal("missing failure")
	}
	login.Tokens.ExpiresIn = 3600
	login.Tokens.RefreshToken = "replacement"
	next, _, err := c.SaveLogin(t.Context(), login)
	if err != nil {
		t.Fatal(err)
	}
	if next != ref {
		t.Fatal("unexpected replacement candidate")
	}
	rec, err := c.loadRef(ref)
	if err != nil {
		t.Fatal(err)
	}
	if !RefreshEligible(rec) {
		t.Fatal("fresh login still blocked by prior operation")
	}
	account, ok := parseAccountDataFromRecord(rec)
	if !ok || account.ExpiresAt != login.CreatedAt.Add(time.Hour).UnixMilli() {
		t.Fatal("fresh login did not publish its new expiry")
	}
}

func TestNewLoginSupersedesUncommittedRefreshResult(t *testing.T) {
	store, state := renewalTestStore(t)
	m := newMemoryCredentialAuthorityBackend()
	o := newMemoryCredentialAuthorityBackendSharing(m)
	fail := true
	interrupted := errors.New("failed publication")
	c := openTestRefreshOwner(t, store, state, m, o, nil, func(phase string) error {
		if fail && phase == "refresh_result_durable" {
			return interrupted
		}
		return nil
	})
	defer closeAuthorityCoordinator(t, c)
	login := testLoginCredential()
	login.Tokens.IDToken = fakeCodexJWT("refresh@test.invalid", "acct-refresh", "user-refresh", "plus")
	login.Claims = auth.DecodeCodexClaims(login.Tokens.IDToken)
	ref, rev, err := c.SaveLogin(t.Context(), login)
	if err != nil {
		t.Fatal(err)
	}
	c.RefreshExchange = successfulRefresh
	if _, err := c.Refresh(t.Context(), ref, rev); !errors.Is(err, interrupted) {
		t.Fatalf("missing interruption: %v", err)
	}
	fail = false
	login.Tokens.RefreshToken = "fresh-sign-in"
	next, rev, err := c.SaveLogin(t.Context(), login)
	if err != nil {
		t.Fatal(err)
	}
	if next != ref || len(c.refreshRetained) != 0 {
		t.Fatal("retained exchange survived a newer login")
	}
	c.RefreshExchange = func(ctx context.Context, token string) (*auth.CodexTokenResponse, error) {
		if token != login.Tokens.RefreshToken {
			t.Fatal("attempted superseded credentials")
		}
		return successfulRefresh(ctx, token)
	}
	if _, err := c.Refresh(t.Context(), next, rev); err != nil {
		t.Fatal(err)
	}
}
