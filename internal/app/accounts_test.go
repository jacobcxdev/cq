package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/auth"
	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/httputil"
	"github.com/jacobcxdev/cq/internal/provider"
	codexprov "github.com/jacobcxdev/cq/internal/provider/codex"
)

type appStaticCodexInventory struct {
	inventory codexprov.Inventory
}

func (s appStaticCodexInventory) List(context.Context) (codexprov.Inventory, error) {
	return s.inventory, nil
}

func appCodexJWT(email, accountID, userID string) string {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256"}`))
	payload, _ := json.Marshal(map[string]any{
		"email": email,
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": accountID,
			"chatgpt_user_id":    userID,
			"chatgpt_plan_type":  "plus",
		},
	})
	return header + "." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"
}

func fakeAppCodexLogin(tokens auth.CodexTokenResponse, claims auth.CodexClaims) codexLoginFunc {
	return func(context.Context, httputil.Doer) (*auth.CodexTokenResponse, *auth.CodexClaims, error) {
		return &tokens, &claims, nil
	}
}

func codexLoginFixture(t *testing.T) (*fsutil.MemFS, string, string) {
	t.Helper()
	root := t.TempDir()
	home := filepath.Join(root, "home")
	fs := fsutil.NewMemFSWithHome(home)
	if err := fs.MkdirAll(filepath.VolumeName(root)+string(filepath.Separator), 0o755); err != nil {
		t.Fatal(err)
	}
	return fs, home, filepath.Join(root, "cq", "state")
}

type disconnectedLoginAdmin struct {
	codexprov.CredentialAdmin
	saves int
}

func (a *disconnectedLoginAdmin) SaveLogin(context.Context, codexprov.LoginCredential) (codexprov.CandidateRef, codexprov.Revision, error) {
	a.saves++
	return codexprov.CandidateRef{}, "", codexprov.ErrCredentialAuthorityUnavailable
}

func TestRunCodexLoginDoesNotReplayUnconfirmedSave(t *testing.T) {
	admin := &disconnectedLoginAdmin{}
	login := fakeAppCodexLogin(auth.CodexTokenResponse{}, auth.CodexClaims{AccountID: "account", UserID: "user"})
	var output bytes.Buffer
	err := runCodexLoginWithAdmin(t.Context(), nil, true, login, time.Now, &output, func() (codexprov.CredentialAdmin, error) {
		return admin, nil
	})
	if !errors.Is(err, codexprov.ErrCredentialAuthorityUnavailable) || admin.saves != 1 || output.Len() != 0 {
		t.Fatalf("save attempts=%d, error=%v, output=%q", admin.saves, err, output.String())
	}
}

func TestRunCodexLoginCancelledBeforeSave(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	login := func(context.Context, httputil.Doer) (*auth.CodexTokenResponse, *auth.CodexClaims, error) {
		cancel()
		return &auth.CodexTokenResponse{}, &auth.CodexClaims{AccountID: "account", UserID: "user"}, nil
	}
	var output bytes.Buffer
	err := runCodexLoginWithAdmin(ctx, nil, false, login, time.Now, &output, func() (codexprov.CredentialAdmin, error) {
		t.Fatal("opened credential control for cancelled sign-in")
		return nil, nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("login error=%v", err)
	}
}

func TestRunCodexLoginWithoutActivatePreservesSystemAndActiveProjection(t *testing.T) {
	fs, home, stateDir := codexLoginFixture(t)
	systemPath := filepath.Join(home, ".codex", "auth.json")
	registryPath := filepath.Join(home, ".codex", "accounts", "registry.json")
	systemBefore := []byte(`{"system":"untouched"}`)
	registryBefore := []byte(`{"schema_version":3,"active_account_key":"existing::active","accounts":[]}`)
	_ = fs.WriteFile(systemPath, systemBefore, 0o600)
	_ = fs.WriteFile(registryPath, registryBefore, 0o600)
	claims := auth.CodexClaims{Email: "new@test.com", AccountID: "acct-new", UserID: "user-new", PlanType: "plus"}
	tokens := auth.CodexTokenResponse{IDToken: appCodexJWT(claims.Email, claims.AccountID, claims.UserID), AccessToken: "new-access", RefreshToken: "new-refresh"}

	var output bytes.Buffer
	err := runCodexLogin(context.Background(), nil, false, fs, stateDir, fakeAppCodexLogin(tokens, claims), func() time.Time { return time.Unix(100, 0) }, &output)
	if err != nil {
		t.Fatalf("runCodexLogin: %v", err)
	}
	if got, _ := fs.ReadFile(systemPath); string(got) != string(systemBefore) {
		t.Fatalf("system auth changed: %s", got)
	}
	var registry map[string]any
	data, _ := fs.ReadFile(registryPath)
	_ = json.Unmarshal(data, &registry)
	if registry["active_account_key"] != "existing::active" {
		t.Fatalf("active projection changed: %#v", registry["active_account_key"])
	}
}

func TestRunCodexLoginActivateUsesExactSavedCandidate(t *testing.T) {
	fs, home, stateDir := codexLoginFixture(t)
	otherJWT := appCodexJWT("same@test.com", "acct-other", "user-other")
	other := []byte(`{"auth_mode":"chatgpt","tokens":{"access_token":"wrong","id_token":"` + otherJWT + `","account_id":"acct-other"}}`)
	_ = fs.WriteFile(filepath.Join(home, ".codex", "accounts", "user-other::acct-other.auth.json"), other, 0o600)
	claims := auth.CodexClaims{Email: "same@test.com", AccountID: "acct-new", UserID: "user-new", PlanType: "plus"}
	tokens := auth.CodexTokenResponse{IDToken: appCodexJWT(claims.Email, claims.AccountID, claims.UserID), AccessToken: "exact", RefreshToken: "new-refresh"}

	var output bytes.Buffer
	err := runCodexLogin(context.Background(), nil, true, fs, stateDir, fakeAppCodexLogin(tokens, claims), func() time.Time { return time.Unix(100, 0) }, &output)
	if err != nil {
		t.Fatalf("runCodexLogin: %v", err)
	}
	data, _ := fs.ReadFile(filepath.Join(home, ".codex", "auth.json"))
	var system map[string]any
	_ = json.Unmarshal(data, &system)
	if got := system["tokens"].(map[string]any)["access_token"]; got != "exact" {
		t.Fatalf("active access token = %#v, want exact saved candidate", got)
	}
}

func TestAccountListManagerUsesSharedCodexInventory(t *testing.T) {
	inventory := appStaticCodexInventory{inventory: codexprov.Inventory{Accounts: []codexprov.LogicalAccount{{
		Key:      "account-a",
		Identity: codexprov.AccountIdentity{AccountID: "acct-a", UserID: "user-a", Email: "a@example.com", PlanType: "pro"},
		Active:   true,
		Routable: true,
		Candidates: []codexprov.CredentialCandidate{{
			Ref:      codexprov.CandidateRef{AccountKey: "account-a", CandidateID: "candidate-a"},
			Revision: "revision-a", Source: codexprov.SourceSystem, Routable: true,
		}},
	}}}}
	mgr := accountListManager(provider.Codex, nil, inventory)
	accounts, err := mgr.Discover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(accounts) != 1 || accounts[0].Email != "a@example.com" || !accounts[0].Active {
		t.Fatalf("accounts = %+v", accounts)
	}
}

func TestCodexRemovalMessageNamesRemainingCodexBarOwner(t *testing.T) {
	got := codexRemovalMessage("target@test.com", []string{"codexbar"})
	want := "Removed local Codex credentials for target@test.com; CodexBar still provides this account — remove it from CodexBar to remove it from CQ."
	if got != want {
		t.Fatalf("message = %q, want %q", got, want)
	}
}

func TestCodexRemovalMessageKeepsTerseSuccessWhenFullyRemoved(t *testing.T) {
	if got := codexRemovalMessage("target@test.com", nil); got != "Removed target@test.com" {
		t.Fatalf("message = %q", got)
	}
}

func TestCodexRemovalUnverifiedMessageProvidesRecovery(t *testing.T) {
	got := codexRemovalUnverifiedMessage("target@test.com")
	want := "Removed local Codex credentials for target@test.com; external credential status could not be verified — repair the source reported by cq check codex, then confirm removal."
	if got != want {
		t.Fatalf("message = %q, want %q", got, want)
	}
}
