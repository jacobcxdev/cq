package codex

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/auth"
	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/quota"
	"github.com/jacobcxdev/cq/internal/testutil"
	"github.com/jacobcxdev/cq/internal/userdirs"
)

// fakeJWT builds a JWT with the given payload (no signature verification needed).
func fakeJWT(payload any) string {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256"}`))
	body, _ := json.Marshal(payload)
	encoded := base64.RawURLEncoding.EncodeToString(body)
	return header + "." + encoded + ".fakesig"
}

// fakeFS is a test FileSystem implementation backed by an in-memory map.
type fakeFS struct {
	files      map[string][]byte
	dirEntries map[string][]fakeDirEntry
	readDirErr map[string]error
	homeDir    string
	homeDirErr error
	writeErr   error
	renameErr  error
}

// fakeDirEntry implements os.DirEntry for tests.
type fakeDirEntry struct {
	name  string
	isDir bool
}

func (e fakeDirEntry) Name() string               { return e.name }
func (e fakeDirEntry) IsDir() bool                { return e.isDir }
func (e fakeDirEntry) Type() os.FileMode          { return 0 }
func (e fakeDirEntry) Info() (os.FileInfo, error) { return nil, nil }

func newFakeFS() *fakeFS {
	return &fakeFS{files: make(map[string][]byte)}
}

func (f *fakeFS) UserHomeDir() (string, error) {
	if f.homeDirErr != nil {
		return "", f.homeDirErr
	}
	if f.homeDir != "" {
		return f.homeDir, nil
	}
	return testutil.Abs("/fake/home"), nil
}

func (f *fakeFS) ReadFile(name string) ([]byte, error) {
	data, ok := f.files[name]
	if !ok {
		return nil, os.ErrNotExist
	}
	return data, nil
}

func (f *fakeFS) WriteFile(name string, data []byte, _ os.FileMode) error {
	if f.writeErr != nil {
		return f.writeErr
	}
	f.files[name] = data
	return nil
}

func (f *fakeFS) Rename(oldpath, newpath string) error {
	if f.renameErr != nil {
		return f.renameErr
	}
	data, ok := f.files[oldpath]
	if !ok {
		return os.ErrNotExist
	}
	f.files[newpath] = data
	delete(f.files, oldpath)
	return nil
}

type fakeFileInfo struct {
	name string
}

func (fi fakeFileInfo) Name() string       { return fi.name }
func (fi fakeFileInfo) Size() int64        { return 0 }
func (fi fakeFileInfo) Mode() os.FileMode  { return 0o644 }
func (fi fakeFileInfo) ModTime() time.Time { return time.Now() }
func (fi fakeFileInfo) IsDir() bool        { return false }
func (fi fakeFileInfo) Sys() any           { return nil }

func (f *fakeFS) Stat(name string) (os.FileInfo, error) {
	_, ok := f.files[name]
	if !ok {
		return nil, os.ErrNotExist
	}
	return fakeFileInfo{name: name}, nil
}

func (f *fakeFS) Remove(name string) error {
	if _, ok := f.files[name]; !ok {
		return os.ErrNotExist
	}
	delete(f.files, name)
	return nil
}

func (f *fakeFS) MkdirAll(_ string, _ os.FileMode) error { return nil }

func (f *fakeFS) ReadDir(name string) ([]os.DirEntry, error) {
	if err := f.readDirErr[name]; err != nil {
		return nil, err
	}
	if f.dirEntries == nil {
		return nil, nil
	}
	entries, ok := f.dirEntries[name]
	if !ok {
		return nil, os.ErrNotExist
	}
	out := make([]os.DirEntry, len(entries))
	for i, e := range entries {
		out[i] = e
	}
	return out, nil
}

// urlRewriter rewrites request URLs to a local httptest.Server.
type urlRewriter struct {
	client  *http.Client
	baseURL string
}

type staticCredentialInventory struct{ inventory Inventory }

func (s staticCredentialInventory) List(context.Context) (Inventory, error) { return s.inventory, nil }

func TestRoutingAccountsPreserveOpaqueKeyAndIdentity(t *testing.T) {
	provider := &Provider{inventory: staticCredentialInventory{inventory: Inventory{Accounts: []LogicalAccount{
		{Key: "route-a", Identity: AccountIdentity{AccountID: "account-a", Email: "a@example.com"}, Active: true},
		{Key: "route-b", Identity: AccountIdentity{AccountID: "account-b", Email: "b@example.com"}},
	}}}}

	accounts, err := provider.RoutingAccounts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(accounts) != 2 {
		t.Fatalf("routing accounts = %d, want 2", len(accounts))
	}
	if accounts[0].Key != "route-a" || accounts[0].AccountID != "account-a" || accounts[0].Email != "a@example.com" || !accounts[0].Active {
		t.Fatalf("first routing account = %#v", accounts[0])
	}
}

type staticSecretResolver struct{ material CredentialMaterial }

func (s staticSecretResolver) Resolve(context.Context, CandidateRef) (CredentialMaterial, error) {
	return s.material, nil
}

func (s staticSecretResolver) ResolveExact(context.Context, PlannedCandidate) (CredentialMaterial, error) {
	return s.material, nil
}

type fixedHomeDurableFS struct {
	fsutil.OSFileSystem
	home string
}

func (f fixedHomeDurableFS) UserHomeDir() (string, error) { return f.home, nil }

func (u *urlRewriter) Do(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.URL.Scheme = "http"
	req.URL.Host = u.baseURL[len("http://"):]
	return u.client.Do(req)
}

// validAuthJSON returns a well-formed auth.json payload.
func validAuthJSON(accessToken, refreshToken, idToken, accountID string) []byte {
	m := map[string]any{
		"tokens": map[string]any{
			"access_token":  accessToken,
			"refresh_token": refreshToken,
			"id_token":      idToken,
			"account_id":    accountID,
		},
	}
	b, _ := json.Marshal(m)
	return b
}

// happyUsageBody is a minimal valid usage API response.
const happyUsageBody = `{"plan_type":"plus","rate_limit":{"primary_window":{"used_percent":20.0,"limit_window_seconds":18000,"reset_at":1774051200}}}`

func TestFetchMissingAuthFile(t *testing.T) {
	fs := newFakeFS()
	// No auth.json written — ReadFile will return os.ErrNotExist.
	p := &Provider{client: http.DefaultClient, fs: fs}

	results, err := p.Fetch(context.Background(), time.Now())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("len(results) = %d, want 1", len(results))
	}
	if results[0].Status != quota.StatusError {
		t.Errorf("status = %q, want %q", results[0].Status, quota.StatusError)
	}
	if results[0].Error == nil {
		t.Fatal("expected non-nil Error info")
	}
	if results[0].Error.Code != "not_configured" {
		t.Errorf("error code = %q, want not_configured", results[0].Error.Code)
	}
}

func TestFetchStaleDefaultCredentialCoordinatorReturnsFetchErrorWithoutDispatch(t *testing.T) {
	home := t.TempDir()
	configBase := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configBase)
	// Windows derives its pipe name from the real user state directory,
	// regardless of HOME or XDG. Never connect this fixture to a live owner.
	state := filepath.Join(configBase, "cq", "state")
	previous := credentialControlRoots
	t.Cleanup(func() { credentialControlRoots = previous })
	credentialControlRoots = func() (userdirs.Roots, error) { return userdirs.Roots{State: state}, nil }
	fs := fixedHomeDurableFS{home: home}
	authDir := filepath.Join(home, ".codex")
	if err := os.MkdirAll(authDir, 0o700); err != nil {
		t.Fatal(err)
	}
	authPath := filepath.Join(authDir, "auth.json")
	original := validAuthJSON("stale-access", "", "", "stale-account")
	if err := os.WriteFile(authPath, original, 0o600); err != nil {
		t.Fatal(err)
	}
	controlPath := DefaultCredentialControlPath(state)
	if err := os.MkdirAll(filepath.Dir(controlPath), 0o700); err != nil {
		t.Fatal(err)
	}
	staleEndpoint := []byte("stale endpoint")
	if err := os.WriteFile(controlPath, staleEndpoint, 0o600); err != nil {
		t.Fatal(err)
	}

	var usageCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		usageCalls.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	p := &Provider{
		client: &urlRewriter{client: srv.Client(), baseURL: srv.URL},
		fs:     fs,
	}

	results, err := p.Fetch(context.Background(), time.Now())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(results) != 1 || results[0].Error == nil || results[0].Error.Code != "fetch_error" {
		t.Fatalf("results = %+v, want one fetch_error result", results)
	}
	if got := results[0].Error.Message; !strings.Contains(got, "credential coordinator") || strings.Contains(got, home) {
		t.Fatalf("message = %q, want privacy-safe coordinator failure", got)
	}
	if got := usageCalls.Load(); got != 0 {
		t.Fatalf("usage calls = %d, want no stale credential dispatch", got)
	}
	if got, err := os.ReadFile(authPath); err != nil || !bytes.Equal(got, original) {
		t.Fatalf("system auth changed: data equal = %v, error = %v", bytes.Equal(got, original), err)
	}
	if got, err := os.ReadFile(controlPath); err != nil || !bytes.Equal(got, staleEndpoint) {
		t.Fatalf("stale endpoint changed: data equal = %v, error = %v", bytes.Equal(got, staleEndpoint), err)
	}
}

func TestFetchParseError(t *testing.T) {
	// DiscoverAccounts silently skips unparseable files, so invalid JSON
	// in auth.json results in not_configured (no accounts found).
	fs := newFakeFS()
	fs.files[testutil.Abs("/fake/home/.codex/auth.json")] = []byte(`not valid json`)
	p := &Provider{client: http.DefaultClient, fs: fs}

	results, err := p.Fetch(context.Background(), time.Now())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("len(results) = %d, want 1", len(results))
	}
	if results[0].Status != quota.StatusError {
		t.Errorf("status = %q, want %q", results[0].Status, quota.StatusError)
	}
	if results[0].Error == nil {
		t.Fatal("expected non-nil Error info")
	}
	if results[0].Error.Code != "not_configured" {
		t.Errorf("error code = %q, want not_configured", results[0].Error.Code)
	}
}

func TestFetchHappyPath(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(happyUsageBody))
	}))
	defer srv.Close()

	fs := newFakeFS()
	fs.homeDir = filepath.Join(t.TempDir(), "home")
	fs.files[filepath.Join(fs.homeDir, ".codex", "auth.json")] = validAuthJSON(
		"tok-abc",
		"ref-abc",
		fakeCodexJWT("user@example.test", "acct-1", "user-1", "plus"),
		"acct-1",
	)

	p := &Provider{
		client: &urlRewriter{client: srv.Client(), baseURL: srv.URL},
		fs:     fs,
	}

	results, err := p.Fetch(context.Background(), time.Unix(1_700_000_000, 0))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("len(results) = %d, want 1", len(results))
	}
	if results[0].Status != quota.StatusOK {
		t.Errorf("status = %q, want %q", results[0].Status, quota.StatusOK)
	}
	if results[0].Plan != "plus" {
		t.Errorf("plan = %q, want plus", results[0].Plan)
	}
	if !results[0].Active {
		t.Error("expected Active=true for auth.json account")
	}
}

func TestFetchResolvesMetadataOnlyExternalCandidate(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer external-secret" || r.Header.Get("ChatGPT-Account-ID") != "acct-1" {
			t.Fatalf("credential headers = %q/%q", r.Header.Get("Authorization"), r.Header.Get("ChatGPT-Account-ID"))
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(happyUsageBody))
	}))
	defer srv.Close()

	p := &Provider{
		client: &urlRewriter{client: srv.Client(), baseURL: srv.URL},
		fs:     newFakeFS(),
		inventory: staticCredentialInventory{inventory: Inventory{Accounts: []LogicalAccount{{
			Key: "account-1", Identity: AccountIdentity{AccountID: "acct-1", UserID: "user-1", Email: "user@example.test"}, Routable: true,
			Candidates: []CredentialCandidate{{
				Ref: CandidateRef{AccountKey: "account-1", CandidateID: "external-1"}, Revision: "revision-1",
				Source: SourceExternal, AccessExpiresAt: time.Now().Add(time.Hour), Routable: true,
			}},
		}}}},
		secrets: staticSecretResolver{material: testCredentialMaterial(
			AccountIdentity{AccountID: "acct-1", UserID: "user-1", Email: "user@example.test"},
			"external-secret",
		)},
	}

	results, err := p.Fetch(context.Background(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || !results[0].IsUsable() || results[0].AccountID != "acct-1" {
		t.Fatalf("results = %+v", results)
	}
}

func TestNewCredentialCoordinatorIncludesDefaultCodexBarSource(t *testing.T) {
	coordinator, err := NewCredentialCoordinator(testManagedStore(t, newDurableFakeFS()), testCQStateDir())
	if err != nil {
		t.Fatal(err)
	}
	if len(coordinator.ExternalSources) != 1 || coordinator.ExternalSources[0].Name() != codexBarSourceName {
		t.Fatalf("external sources = %+v", coordinator.ExternalSources)
	}
}

func TestDiscoverAccountsUsesCoordinatorInventoryForExternalSourceStates(t *testing.T) {
	tests := []struct {
		name      string
		inventory Inventory
		wantID    string
	}{
		{
			name: "present",
			inventory: Inventory{
				Accounts: []LogicalAccount{{
					Identity: AccountIdentity{AccountID: "external-account", Email: "external@example.test", PlanType: "plus"},
				}},
				ExternalSources: []ExternalSourceStatus{{Name: "codexbar", CandidateCount: 1}},
			},
			wantID: "external-account",
		},
		{
			name: "absent",
			inventory: Inventory{
				Accounts: []LogicalAccount{{
					Identity: AccountIdentity{AccountID: "system-account"},
				}},
				ExternalSources: []ExternalSourceStatus{{Name: "codexbar", ErrorCode: "unavailable"}},
			},
			wantID: "system-account",
		},
		{
			name: "invalid",
			inventory: Inventory{
				Accounts: []LogicalAccount{{
					Identity: AccountIdentity{AccountID: "managed-account"},
				}},
				ExternalSources: []ExternalSourceStatus{{Name: "codexbar", ErrorCode: "invalid"}},
			},
			wantID: "managed-account",
		},
		{
			name: "zero sources",
			inventory: Inventory{Accounts: []LogicalAccount{{
				Identity: AccountIdentity{AccountID: "local-account"},
			}}},
			wantID: "local-account",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &Provider{
				fs:        newFakeFS(),
				inventory: staticCredentialInventory{inventory: tt.inventory},
			}

			accounts, err := p.DiscoverAccounts(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if len(accounts) != 1 || accounts[0].AccountID != tt.wantID {
				t.Fatalf("accounts = %+v, want coordinator account %q", accounts, tt.wantID)
			}
		})
	}
}

func TestFetchMultiAccountActive(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(happyUsageBody))
	}))
	defer srv.Close()

	idToken1 := fakeJWT(map[string]any{
		"email": "active@example.com",
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_user_id":    "user-1",
			"chatgpt_account_id": "acct-1",
		},
	})
	idToken2 := fakeJWT(map[string]any{
		"email": "other@example.com",
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_user_id":    "user-2",
			"chatgpt_account_id": "acct-2",
		},
	})

	fs := newFakeFS()
	fs.files[testutil.Abs("/fake/home/.codex/auth.json")] = validAuthJSON("tok-active", "ref-active", idToken1, "acct-1")
	fs.files[testutil.Abs("/fake/home/.codex/accounts/other.auth.json")] = validAuthJSON("tok-other", "ref-other", idToken2, "acct-2")
	fs.dirEntries = map[string][]fakeDirEntry{
		testutil.Abs("/fake/home/.codex/accounts"): {{name: "other.auth.json"}},
	}

	p := &Provider{
		client: &urlRewriter{client: srv.Client(), baseURL: srv.URL},
		fs:     fs,
	}

	results, err := p.Fetch(context.Background(), time.Now())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("len(results) = %d, want 2", len(results))
	}

	activeCount := 0
	for _, r := range results {
		if r.Active {
			activeCount++
		}
	}
	if activeCount != 1 {
		t.Errorf("active count = %d, want 1", activeCount)
	}
	// The first result corresponds to auth.json (the active account).
	if !results[0].Active {
		t.Error("expected first result (auth.json) to be active")
	}
	if results[1].Active {
		t.Error("expected second result (accounts/ file) to not be active")
	}
}

func TestFetch401ReportsProviderRejectionWithoutClaimingExpiry(t *testing.T) {
	var callCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callCount.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	fs := newFakeFS()
	// Empty refresh token — no refresh should be attempted.
	fs.files[testutil.Abs("/fake/home/.codex/auth.json")] = validAuthJSON(
		"old-tok",
		"",
		fakeCodexJWT("user@example.test", "acct-1", "user-1", "plus"),
		"acct-1",
	)

	p := &Provider{
		client: &urlRewriter{client: srv.Client(), baseURL: srv.URL},
		fs:     fs,
	}

	results, err := p.Fetch(context.Background(), time.Unix(1_700_000_000, 0))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("len(results) = %d, want 1", len(results))
	}
	if results[0].Status != quota.StatusError {
		t.Errorf("status = %q, want error", results[0].Status)
	}
	if results[0].Error == nil || results[0].Error.Code != "auth_expired" {
		t.Errorf("error code = %v, want auth_expired", results[0].Error)
	}
	if results[0].Error == nil || results[0].Error.Message != credentialRejectedMessage {
		t.Errorf("error message = %v, want provider rejection without unproven expiry", results[0].Error)
	}
	// Only one HTTP call — no refresh attempted (no refresh token).
	if c := callCount.Load(); c != 1 {
		t.Errorf("callCount = %d, want 1 (no refresh attempted)", c)
	}
}

func TestFetch403RequiresExplicitAuthenticationError(t *testing.T) {
	tests := []struct {
		name        string
		body        string
		wantCode    string
		wantMessage string
	}{
		{
			name:        "authentication error",
			body:        `{"error":{"type":"authentication_error","message":"private upstream detail"}}`,
			wantCode:    "auth_expired",
			wantMessage: credentialRejectedMessage,
		},
		{
			name:        "policy denial",
			body:        `{"error":{"type":"invalid_request_error","code":"content_policy_violation","message":"private policy detail"}}`,
			wantCode:    "api_error",
			wantMessage: "api error",
		},
		{
			name:        "opaque forbidden",
			body:        "Forbidden",
			wantCode:    "api_error",
			wantMessage: "api error",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(test.body))
			}))
			defer srv.Close()

			fs := newFakeFS()
			fs.files[testutil.Abs("/fake/home/.codex/auth.json")] = validAuthJSON(
				"access-token",
				"",
				fakeCodexJWT("user@example.test", "acct-1", "user-1", "plus"),
				"acct-1",
			)
			p := &Provider{client: &urlRewriter{client: srv.Client(), baseURL: srv.URL}, fs: fs}

			results, err := p.Fetch(context.Background(), time.Unix(1_700_000_000, 0))
			if err != nil || len(results) != 1 || results[0].Error == nil {
				t.Fatalf("Fetch results/error = %+v/%v, want one provider error", results, err)
			}
			if got := results[0].Error.Code; got != test.wantCode {
				t.Fatalf("error code = %q, want %q", got, test.wantCode)
			}
			if got := results[0].Error.Message; got != test.wantMessage {
				t.Fatalf("error message = %q, want %q", got, test.wantMessage)
			}
			if got := results[0].Error.HTTPStatus; got != http.StatusForbidden {
				t.Fatalf("HTTP status = %d, want 403", got)
			}
			if strings.Contains(results[0].Error.Message, "private") {
				t.Fatalf("private provider detail leaked: %q", results[0].Error.Message)
			}
		})
	}
}

func TestFetchTriesSecondCandidateWithinLogicalAccountAfter401(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") == "Bearer system-stale" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(happyUsageBody))
	}))
	defer srv.Close()

	idToken := fakeJWT(map[string]any{
		"email": "user@example.com",
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_user_id": "user-1", "chatgpt_account_id": "acct-1",
		},
	})
	fs := newFakeFS()
	fs.files[testutil.Abs("/fake/home/.codex/auth.json")] = validAuthJSON("system-stale", "", idToken, "acct-1")
	fs.files[testutil.Abs("/fake/home/.codex/accounts/user-1::acct-1.auth.json")] = validAuthJSON("managed-fresh", "", idToken, "acct-1")
	fs.dirEntries = map[string][]fakeDirEntry{
		testutil.Abs("/fake/home/.codex/accounts"): {{name: "user-1::acct-1.auth.json"}},
	}
	p := &Provider{client: &urlRewriter{client: srv.Client(), baseURL: srv.URL}, fs: fs}

	results, err := p.Fetch(context.Background(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].Status != quota.StatusOK {
		t.Fatalf("results = %+v, want one usable logical row", results)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("calls = %d, want two same-identity candidates", got)
	}
}

func TestFetch401WithRefreshTokenNeverCallsOAuthOrWritesCredentials(t *testing.T) {
	var usageCalls atomic.Int32
	var refreshCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/backend-api/wham/usage":
			usageCalls.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
		case "/oauth/token":
			refreshCalls.Add(1)
			w.WriteHeader(http.StatusOK)
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	fs := newFakeFS()
	idToken := fakeJWT(map[string]any{
		"email": "synthetic@example.invalid",
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_user_id":    "synthetic-user",
			"chatgpt_account_id": "synthetic-account",
		},
	})
	original := validAuthJSON("synthetic-access", "synthetic-refresh", idToken, "synthetic-account")
	fs.files[testutil.Abs("/fake/home/.codex/auth.json")] = append([]byte(nil), original...)

	p := &Provider{client: &urlRewriter{client: srv.Client(), baseURL: srv.URL}, fs: fs}
	results, err := p.Fetch(context.Background(), time.Now())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(results) != 1 || results[0].Error == nil || results[0].Error.Code != "auth_expired" {
		t.Fatalf("results = %+v, want one auth_expired result", results)
	}
	if got := usageCalls.Load(); got != 1 {
		t.Fatalf("usage calls = %d, want 1", got)
	}
	if got := refreshCalls.Load(); got != 0 {
		t.Fatalf("refresh calls = %d, want 0", got)
	}
	if got := fs.files[testutil.Abs("/fake/home/.codex/auth.json")]; !bytes.Equal(got, original) {
		t.Fatal("system auth changed during quota fetch")
	}
}

func TestFetch401RequestsManagedRefreshBrokerThenRetriesUsage(t *testing.T) {
	withoutExpiry := fakeJWT(map[string]any{
		"email": "refresh@test.invalid",
		"https://api.openai.com/auth": map[string]string{
			"chatgpt_account_id": "acct-refresh", "chatgpt_user_id": "user-refresh", "chatgpt_plan_type": "plus",
		},
	})
	for _, tc := range []struct {
		name            string
		idToken         string
		retryStatus     int
		homeUnavailable bool
	}{
		{"without ID token", "", http.StatusOK, false},
		{"ID token without expiry", withoutExpiry, http.StatusOK, false},
		{"home lookup unavailable", "", http.StatusOK, true},
		{"retry rate limited", "", http.StatusTooManyRequests, false},
		{"with ID token", fakeCodexJWT("refresh@test.invalid", "acct-refresh", "user-refresh", "plus"), http.StatusOK, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			coordinator, fs, ref, previous := testRefreshRecord(t)
			var exchanges, usageCalls atomic.Int32
			coordinator.RefreshExchange = func(ctx context.Context, token string) (*auth.CodexTokenResponse, error) {
				exchanges.Add(1)
				if token != "managed-refresh" {
					t.Error("unexpected refresh token")
				}
				tokens, err := successfulRefresh(ctx, token)
				tokens.IDToken = tc.idToken
				return tokens, err
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if usageCalls.Add(1) == 1 {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				if r.Header.Get("Authorization") != "Bearer refreshed-access" {
					t.Error("retry did not use renewed access")
				}
				w.WriteHeader(tc.retryStatus)
				if tc.retryStatus == http.StatusOK {
					_, _ = w.Write([]byte(happyUsageBody))
				}
			}))
			defer srv.Close()
			p := &Provider{client: &urlRewriter{client: srv.Client(), baseURL: srv.URL}, fs: fs, inventory: coordinator, secrets: coordinator, refreshBroker: coordinator}
			if tc.homeUnavailable {
				p.fs = &fakeFS{homeDirErr: os.ErrPermission}
			}
			results, err := p.Fetch(t.Context(), time.Unix(1_700_000_000, 0))
			if err != nil || len(results) != 1 {
				t.Fatalf("Fetch returned %d results, %v", len(results), err)
			}
			result := results[0]
			if result.Email != "refresh@test.invalid" || result.AccountID != "acct-refresh" {
				t.Error("retry lost the managed account identity")
			}
			if tc.retryStatus == http.StatusOK {
				if result.Status != quota.StatusOK {
					t.Errorf("retry status = %q, want OK", result.Status)
				}
			} else if result.Error == nil || result.Error.Code != "api_error" || result.Error.HTTPStatus != tc.retryStatus {
				t.Errorf("retry error = %+v, want API error %d", result.Error, tc.retryStatus)
			}
			if usageCalls.Load() != 2 || exchanges.Load() != 1 {
				t.Fatalf("usage calls = %d, exchanges = %d", usageCalls.Load(), exchanges.Load())
			}
			record, err := coordinator.loadRef(ref)
			if err != nil {
				t.Fatal(err)
			}
			if record.Metadata.Revision == previous || record.Credential.AccessToken != "refreshed-access" || record.Credential.RefreshToken != "refreshed-refresh" {
				t.Error("renewed credential was not committed")
			}
			if tc.idToken != "" && record.Credential.IDToken != tc.idToken {
				t.Error("new ID token was not retained")
			}
			inventory, err := coordinator.List(t.Context())
			if err != nil || len(inventory.Accounts) != 1 || len(inventory.Accounts[0].Candidates) != 1 {
				t.Fatalf("could not rediscover unique managed account: %v", err)
			}
			candidate := inventory.Accounts[0].Candidates[0]
			if got, want := candidate.AccessExpiresAt, coordinator.Now().Add(time.Hour); !got.Equal(want) {
				t.Errorf("rediscovered expiry = %v, want %v", got, want)
			}
		})
	}
}

func TestFetch401ReturnsAuthExpiredWithIdentity(t *testing.T) {
	idToken := fakeJWT(map[string]any{
		"email": "expired@example.com",
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_user_id":    "user-1",
			"chatgpt_account_id": "acct-1",
		},
	})

	var usageCalls atomic.Int32
	var refreshCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/backend-api/wham/usage":
			usageCalls.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
		case "/oauth/token":
			refreshCalls.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	fs := newFakeFS()
	fs.files[testutil.Abs("/fake/home/.codex/auth.json")] = validAuthJSON("old-tok", "old-ref", idToken, "acct-1")

	p := &Provider{
		client: &urlRewriter{client: srv.Client(), baseURL: srv.URL},
		fs:     fs,
	}

	results, err := p.Fetch(context.Background(), time.Now())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("len(results) = %d, want 1", len(results))
	}
	if results[0].Error == nil || results[0].Error.Code != "auth_expired" {
		t.Fatalf("error = %+v, want auth_expired", results[0].Error)
	}
	if results[0].Email != "expired@example.com" {
		t.Fatalf("email = %q, want expired@example.com", results[0].Email)
	}
	if results[0].AccountID != "acct-1" {
		t.Fatalf("accountID = %q, want acct-1", results[0].AccountID)
	}
	if usageCalls.Load() != 1 {
		t.Fatalf("usageCalls = %d, want 1", usageCalls.Load())
	}
	if refreshCalls.Load() != 0 {
		t.Fatalf("refreshCalls = %d, want 0", refreshCalls.Load())
	}
}
