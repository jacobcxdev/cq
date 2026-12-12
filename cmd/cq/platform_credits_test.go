package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alecthomas/kong"
	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/platformcredits"
	gokeyring "github.com/zalando/go-keyring"
)

func TestPlatformCreditCLIPaths(t *testing.T) {
	for _, item := range []struct {
		args []string
		want string
	}{
		{[]string{"codex", "api-credits", "connect"}, "codex api-credits connect"},
		{[]string{"codex", "api-credits", "connect", "personal"}, "codex api-credits connect <profile>"},
		{[]string{"codex", "api-credits", "connect", "org-personal"}, "codex api-credits connect <profile>"},
		{[]string{"codex", "api-credits", "connect", "personal", "org-personal"}, "codex api-credits connect <profile> <organisation>"},
		{[]string{"codex", "api-credits", "connect", "personal", "org-personal", "--clearance"}, "codex api-credits connect <profile> <organisation>"},
		{[]string{"codex", "api-credits", "connect", "personal", "org-personal", "--clearance-value", "fixture-clearance"}, "codex api-credits connect <profile> <organisation>"},
		{[]string{"codex", "api-credits", "disconnect"}, "codex api-credits disconnect"},
		{[]string{"codex", "api-credits", "disconnect", "personal"}, "codex api-credits disconnect <profile>"},
		{[]string{"codex", "api-credits", "disconnect", "--all"}, "codex api-credits disconnect"},
		{[]string{"codex", "api-credits", "read", "--json"}, "codex api-credits read"},
		{[]string{"codex", "api-credits", "read", "personal"}, "codex api-credits read <profile>"},
	} {
		var cli CLI
		parser, err := kong.New(&cli, cliKongOptions()...)
		if err != nil {
			t.Fatal(err)
		}
		parsed, err := parser.Parse(item.args)
		if err != nil {
			t.Fatal(err)
		}
		if got := parsed.Command(); got != item.want {
			t.Errorf("command for %v = %q, want %q", item.args, got, item.want)
		}
	}
}

func TestPlatformCreditClearanceArgumentRejectsInvalidInput(t *testing.T) {
	value := "fixture-clearance; other=value"
	for _, test := range []struct {
		prompt bool
		want   string
	}{
		{false, "invalid Cloudflare clearance cookie"},
		{true, "choose either --clearance or --clearance-value"},
	} {
		opts := CodexAPICreditsCmd{Connect: platformCreditConnectCmd{
			Clearance: test.prompt, ClearanceValue: &value,
		}}
		var output bytes.Buffer
		err := runPlatformCredits(t.Context(), opts, true, false, &output, &output)
		if err == nil || err.Error() != test.want || output.Len() != 0 {
			t.Fatalf("error = %v, output = %q, want %q and no output", err, output.String(), test.want)
		}
	}
}

func TestPlatformCreditClearanceInput(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input string
		want  string
		ok    bool
	}{
		{name: "raw value", input: "fixture-clearance_123-abc", want: "fixture-clearance_123-abc", ok: true},
		{name: "cookie pair", input: "  cf_clearance=fixture-clearance_123-abc\n", want: "fixture-clearance_123-abc", ok: true},
		{name: "empty", input: "\n"},
		{name: "cookie header", input: "cf_clearance=fixture; other=value"},
		{name: "control byte", input: "fixture\x00clearance"},
		{name: "too long", input: strings.Repeat("x", 4097)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parsePlatformCreditClearance([]byte(tc.input))
			if tc.ok {
				if err != nil || got != tc.want {
					t.Fatalf("clearance = %q, error = %v", got, err)
				}
				return
			}
			if err == nil || got != "" {
				t.Fatalf("accepted invalid clearance %q", got)
			}
		})
	}
}

func TestPlatformCreditClearanceReadDoesNotEchoSecret(t *testing.T) {
	var diagnostics bytes.Buffer
	got, err := readPlatformCreditClearance(strings.NewReader("cf_clearance=fixture-clearance-value\n"), &diagnostics)
	if err != nil || got != "fixture-clearance-value" {
		t.Fatalf("clearance = %q, error = %v", got, err)
	}
	if strings.Contains(diagnostics.String(), "fixture-clearance-value") {
		t.Fatal("clearance was echoed to diagnostic output")
	}
}

func TestPlatformCreditClearanceIsEnrollmentOnly(t *testing.T) {
	root := filepath.Join(t.TempDir(), "platform-credits")
	runner := testHeadlessPlatformProfiles(t, root)
	runner.connectSession = func(_ context.Context, _, _, _, clearance string) (platformCreditSession, error) {
		if clearance != "fixture-clearance-value" {
			t.Fatalf("clearance = %q", clearance)
		}
		return platformCreditSession{Version: 1, Billing: "fixture-session"}, nil
	}
	runner.readSession = func(_ context.Context, org, _ string) (platformcredits.Reading, error) {
		return platformcredits.Reading{Organization: org, AvailableMicros: 1_000_000, ObservedAt: time.Now()}, nil
	}
	if _, err := runner.connect(context.Background(), "personal", "org-personal", filepath.Join(root, "trusted-browser"), "fixture-clearance-value", "", io.Discard); err != nil {
		t.Fatal(err)
	}
	account, err := runner.fs.ReadFile(filepath.Join(root, "profile-personal", "account.json"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(account, []byte("fixture-clearance-value")) {
		t.Fatal("clearance was persisted in Platform profile settings")
	}
}

func TestPlatformCreditProfilesReadSeparateBalances(t *testing.T) {
	root := filepath.Join(t.TempDir(), "platform-credits")
	browser := filepath.Join(root, "trusted-browser")
	profiles := map[string]string{}
	runner := testHeadlessPlatformProfiles(t, root)
	runner.connectSession = func(_ context.Context, executable, path, org, clearance string) (platformCreditSession, error) {
		if executable != browser {
			t.Fatalf("browser = %q", executable)
		}
		if clearance != "" {
			t.Fatal("unexpected browser clearance")
		}
		profiles[org] = path
		return platformCreditSession{Version: 1, Billing: "fixture-" + org}, nil
	}
	runner.readSession = func(_ context.Context, org, session string) (platformcredits.Reading, error) {
		if session != "fixture-"+org {
			t.Fatal("headless read received a different organisation's session")
		}
		amount := int64(2_000_000)
		if org == "org-other" {
			amount = 7_000_000
		}
		return platformcredits.Reading{Organization: org, AvailableMicros: amount, ObservedAt: time.Now()}, nil
	}
	ctx := context.Background()
	for _, item := range []struct{ profile, organization string }{{"personal", "org-personal"}, {"work", "org-other"}} {
		if _, err := runner.connect(ctx, item.profile, item.organization, browser, "", "", io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	if len(profiles) != 2 || profiles["org-personal"] == profiles["org-other"] {
		t.Fatal("Platform organisations shared a browser profile")
	}
	runner.connectSession = func(context.Context, string, string, string, string) (platformCreditSession, error) {
		t.Fatal("headless balance reads launched the browser")
		return platformCreditSession{}, nil
	}
	got, err := runner.read(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Profile != "personal" || got[0].Reading == nil || got[0].Reading.AvailableMicros != 2_000_000 ||
		got[1].Profile != "work" || got[1].Reading == nil || got[1].Reading.AvailableMicros != 7_000_000 {
		t.Fatalf("unexpected readings: %+v", got)
	}
}

func TestPlatformCreditProfilesReadAllConcurrentlyInStableOrder(t *testing.T) {
	root := filepath.Join(t.TempDir(), "platform-credits")
	runner := testHeadlessPlatformProfiles(t, root)
	runner.readSession = func(_ context.Context, org, _ string) (platformcredits.Reading, error) {
		return platformcredits.Reading{Organization: org, ObservedAt: time.Now()}, nil
	}
	ctx := context.Background()
	for _, profile := range []string{"zeta", "alpha", "panic"} {
		if _, err := runner.connect(ctx, profile, "org-"+profile, filepath.Join(root, "trusted-browser"), "", "", io.Discard); err != nil {
			t.Fatal(err)
		}
	}

	entered := make(chan string, 3)
	release := make(chan struct{})
	runner.readSession = func(ctx context.Context, org, _ string) (platformcredits.Reading, error) {
		entered <- org
		select {
		case <-release:
		case <-ctx.Done():
			return platformcredits.Reading{}, ctx.Err()
		}
		switch org {
		case "org-panic":
			panic("fixture panic")
		case "org-zeta":
			return platformcredits.Reading{}, errors.New("fixture failure")
		default:
			return platformcredits.Reading{Organization: org, AvailableMicros: 1_000_000, ObservedAt: time.Now()}, nil
		}
	}
	type readResult struct {
		results []platformCreditResult
		err     error
	}
	done := make(chan readResult, 1)
	go func() {
		results, err := runner.read(ctx, "")
		done <- readResult{results: results, err: err}
	}()

	seen := make(map[string]bool)
	for len(seen) < 3 {
		select {
		case org := <-entered:
			seen[org] = true
		case <-time.After(time.Second):
			close(release)
			<-done
			t.Fatalf("profile reads were serial; entered %v", seen)
		}
	}
	close(release)
	read := <-done
	if read.err != nil {
		t.Fatal(read.err)
	}
	if len(read.results) != 3 || read.results[0].Profile != "alpha" || read.results[0].Status != "available" ||
		read.results[1].Profile != "panic" || read.results[1].Status != "unavailable" ||
		read.results[2].Profile != "zeta" || read.results[2].Status != "unavailable" {
		t.Fatalf("unexpected readings: %+v", read.results)
	}
}

func TestPlatformCreditProfilesWithholdUnverifiedBalance(t *testing.T) {
	root := filepath.Join(t.TempDir(), "platform-credits")
	var mode string
	runner := testHeadlessPlatformProfiles(t, root)
	runner.readSession = func(_ context.Context, org, _ string) (platformcredits.Reading, error) {
		reading := platformcredits.Reading{Organization: org, AvailableMicros: 15_000_000, ObservedAt: time.Now()}
		switch mode {
		case "wrong":
			reading.Organization = "org-unrelated"
		case "stale":
			reading.ObservedAt = time.Now().Add(-10 * time.Minute)
		case "expired":
			reading.ExpiresAt = time.Now().Add(-time.Minute)
		case "failed":
			return reading, errors.New("sensitive provider detail")
		case "browser verification":
			return reading, platformcredits.ErrBrowserVerificationRequired
		case "session expired":
			return reading, platformcredits.ErrLoginRequired
		}
		return reading, nil
	}
	ctx := context.Background()
	if _, err := runner.connect(ctx, "personal", "org-personal", filepath.Join(root, "trusted-browser"), "", "", io.Discard); err != nil {
		t.Fatal(err)
	}
	for _, candidate := range []string{"wrong", "stale", "expired", "failed", "browser verification", "session expired"} {
		mode = candidate
		got, err := runner.read(ctx, "personal")
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[0].Reading != nil || got[0].Status == "available" || got[0].Status == "sensitive provider detail" {
			t.Fatalf("mode %q published an unverified balance: %+v", mode, got)
		}
		if candidate == "browser verification" && got[0].Status != "browser_verification_required" {
			t.Fatalf("challenge status = %q", got[0].Status)
		}
		if candidate == "session expired" && got[0].Status != "sign_in_required" {
			t.Fatalf("expired session status = %q", got[0].Status)
		}
	}
}

func TestPlatformCreditProfilesRejectTraversalAndFailedEnrollment(t *testing.T) {
	root := filepath.Join(t.TempDir(), "platform-credits")
	runner := testHeadlessPlatformProfiles(t, root)
	runner.connectSession = func(context.Context, string, string, string, string) (platformCreditSession, error) {
		return platformCreditSession{}, errors.New("sign in failed")
	}
	ctx := context.Background()
	for _, name := range []string{"../sibling", "personal"} {
		if _, err := runner.connect(ctx, name, "org-personal", filepath.Join(root, "trusted-browser"), "", "", io.Discard); err == nil {
			t.Fatalf("enrolled %q without a valid reading", name)
		}
	}
	if _, err := runner.fs.Stat(filepath.Join(root, "profile-personal", "account.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed sign-in persisted an enrolled account: %v", err)
	}
	got, err := runner.read(ctx, "")
	if err != nil || len(got) != 0 {
		t.Fatalf("unverified profile became discoverable: %v, %v", got, err)
	}
}

func TestPlatformCreditProfileReadsStoredBillingSessionFromRenewableProfile(t *testing.T) {
	root := filepath.Join(t.TempDir(), "platform-credits")
	runner := testHeadlessPlatformProfiles(t, root)
	runner.readSession = func(_ context.Context, org, _ string) (platformcredits.Reading, error) {
		return platformcredits.Reading{Organization: org, AvailableMicros: 5_000_000, ObservedAt: time.Now()}, nil
	}
	ctx := context.Background()
	if _, err := runner.connect(ctx, "personal", "org-personal", filepath.Join(root, "trusted-browser"), "", "", io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := runner.storeSession("personal/org-personal", `{"version":1,"billing":"fixture-owned-session"}`); err != nil {
		t.Fatal(err)
	}
	runner.readSession = func(_ context.Context, org, session string) (platformcredits.Reading, error) {
		if session != "fixture-owned-session" {
			return platformcredits.Reading{}, platformcredits.ErrLoginRequired
		}
		return platformcredits.Reading{Organization: org, AvailableMicros: 5_000_000, ObservedAt: time.Now()}, nil
	}
	got, err := runner.readProfile(ctx, "personal")
	if err != nil || got.Status != "available" || got.Reading == nil || got.Reading.AvailableMicros != 5_000_000 {
		t.Fatalf("expected the billing credential in the record to be used, got %+v, %v", got, err)
	}
}

func TestPlatformCreditProfilesRenewIndependentlyAfterBillingExpiry(t *testing.T) {
	root := filepath.Join(t.TempDir(), "platform-credits")
	browser := filepath.Join(root, "trusted-browser")
	runner := testHeadlessPlatformProfiles(t, root)
	ctx := context.Background()
	for _, profile := range []string{"personal", "work"} {
		org := "org-" + profile
		runner.connectSession = func(context.Context, string, string, string, string) (platformCreditSession, error) {
			grant := platformcredits.RefreshGrant{Mode: "sdk", Token: "fixture-usable-old-refresh-" + org, Subject: "auth0|" + profile}
			return platformCreditSession{Version: 1, Billing: "old-" + org, Grant: &grant}, nil
		}
		runner.readSession = func(_ context.Context, org, _ string) (platformcredits.Reading, error) {
			return platformcredits.Reading{Organization: org, ObservedAt: time.Now()}, nil
		}
		if _, err := runner.connect(ctx, profile, org, browser, "", "", io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	runner.connectSession = func(context.Context, string, string, string, string) (platformCreditSession, error) {
		t.Fatal("renewal tried to launch the browser")
		return platformCreditSession{}, nil
	}
	var rotated atomic.Int32
	runner.rotateGrant = func(_ context.Context, grant platformcredits.RefreshGrant) (platformcredits.RefreshGrant, string, error) {
		profile, ok := strings.CutPrefix(grant.Subject, "auth0|")
		if !ok || grant.Token != "fixture-usable-old-refresh-org-"+profile {
			t.Fatal("rotation received a different account's refresh credential")
		}
		value, err := runner.loadSession(profile + "/org-" + profile)
		state, decodeErr := decodePlatformCreditSession(value)
		if err != nil || decodeErr != nil || !state.RefreshPending {
			t.Fatal("OAuth was called before the pending rotation was stored")
		}
		rotated.Add(1)
		grant.Token = "fixture-usable-new-refresh-org-" + profile
		return grant, "access-org-" + profile, nil
	}
	runner.openSession = func(_ context.Context, org, access string) (string, error) {
		profile, _ := strings.CutPrefix(org, "org-")
		value, err := runner.loadSession(profile + "/" + org)
		state, decodeErr := decodePlatformCreditSession(value)
		if access != "access-"+org || err != nil || decodeErr != nil || state.RefreshPending || state.Grant == nil ||
			state.Grant.Token != "fixture-usable-new-refresh-"+org {
			t.Fatal("billing exchange did not use the scoped access token after persisting its replacement grant")
		}
		return "new-" + org, nil
	}
	runner.readSession = func(_ context.Context, org, session string) (platformcredits.Reading, error) {
		if session == "old-"+org {
			return platformcredits.Reading{}, platformcredits.ErrLoginRequired
		}
		if session != "new-"+org {
			t.Fatal("Credit Grants received a different organisation's billing credential")
		}
		return platformcredits.Reading{Organization: org, AvailableMicros: 1_000_000, ObservedAt: time.Now()}, nil
	}
	for attempt := 0; attempt < 2; attempt++ {
		readings, err := runner.read(ctx, "")
		if err != nil || len(readings) != 2 || readings[0].Reading == nil || readings[1].Reading == nil || rotated.Load() != 2 {
			t.Fatalf("unexpected readings %v, rotations %d, error %v", readings, rotated.Load(), err)
		}
		if readings[0].Subject != "auth0|personal" || readings[1].Subject != "auth0|work" {
			t.Fatal("headless billing reads lost their verified Platform identity")
		}
	}
}

func TestPlatformCreditProfileDoesNotReplayUncertainRefresh(t *testing.T) {
	root := filepath.Join(t.TempDir(), "platform-credits")
	runner := testHeadlessPlatformProfiles(t, root)
	ctx := context.Background()
	runner.connectSession = func(context.Context, string, string, string, string) (platformCreditSession, error) {
		grant := platformcredits.RefreshGrant{Mode: "sdk", Token: "fixture-usable-old-refresh-personal", Subject: "auth0|personal"}
		return platformCreditSession{Version: 1, Billing: "billing", Grant: &grant}, nil
	}
	runner.readSession = func(_ context.Context, org, _ string) (platformcredits.Reading, error) {
		return platformcredits.Reading{Organization: org, ObservedAt: time.Now()}, nil
	}
	if _, err := runner.connect(ctx, "personal", "org-personal", filepath.Join(root, "trusted-browser"), "", "", io.Discard); err != nil {
		t.Fatal(err)
	}
	runner.readSession = func(context.Context, string, string) (platformcredits.Reading, error) {
		return platformcredits.Reading{}, platformcredits.ErrLoginRequired
	}
	rotated := 0
	runner.rotateGrant = func(context.Context, platformcredits.RefreshGrant) (platformcredits.RefreshGrant, string, error) {
		rotated++
		return platformcredits.RefreshGrant{}, "", context.DeadlineExceeded
	}
	for attempt := 0; attempt < 2; attempt++ {
		result, err := runner.readProfile(ctx, "personal")
		if err != nil || result.Reading != nil || rotated != 1 {
			t.Fatalf("uncertain renewal published a balance or replayed OAuth: %+v, rotations %d, error %v", result, rotated, err)
		}
	}
}

func testHeadlessPlatformProfiles(t *testing.T, root string) platformCreditProfiles {
	t.Helper()
	sessions := map[string]string{}
	var sessionsMu sync.RWMutex
	return platformCreditProfiles{
		fs:   testPlatformCreditFS(t, root),
		root: root,
		connectSession: func(context.Context, string, string, string, string) (platformCreditSession, error) {
			return platformCreditSession{Version: 1, Billing: "fixture-session"}, nil
		},
		loadSession: func(key string) (string, error) {
			sessionsMu.RLock()
			defer sessionsMu.RUnlock()
			session, found := sessions[key]
			if !found {
				return "", gokeyring.ErrNotFound
			}
			return session, nil
		},
		storeSession: func(key, session string) error {
			sessionsMu.Lock()
			defer sessionsMu.Unlock()
			sessions[key] = session
			return nil
		},
	}
}

func testPlatformCreditFS(t *testing.T, root string) *fsutil.MemFS {
	t.Helper()
	fs := fsutil.NewMemFS()
	if err := fs.MkdirAll(filepath.Dir(root), 0o700); err != nil {
		t.Fatal(err)
	}
	return fs
}

func TestPlatformCreditConnectDefaultsToExistingBrowser(t *testing.T) {
	root := filepath.Join(t.TempDir(), "platform")
	profiles := testHeadlessPlatformProfiles(t, root)
	compatibilityBrowser := filepath.Join(root, "existing-browser")
	profiles.findBrowser = func() (string, error) { return compatibilityBrowser, nil }

	profiles.connectSession = func(context.Context, string, string, string, string) (platformCreditSession, error) {
		t.Fatal("default enrolment launched an isolated browser")
		return platformCreditSession{}, nil
	}
	profiles.connectBrowser = func(_ context.Context, directory, org string, _ io.Writer) (platformCreditSession, error) {
		if directory != "" || org != "org-personal" {
			t.Fatalf("unexpected enrolment arguments: %q, %q", directory, org)
		}
		return platformCreditSession{Version: 1, Billing: "fixture-session"}, nil
	}
	profiles.readSession = func(_ context.Context, org, _ string) (platformcredits.Reading, error) {
		return platformcredits.Reading{Organization: org, ObservedAt: time.Now()}, nil
	}
	result, err := profiles.connect(t.Context(), "personal", "org-personal", "", "", "", io.Discard)
	if err != nil || result.Reading == nil {
		t.Fatalf("default enrolment did not verify the balance: %v", err)
	}
	if _, err := profiles.fs.Stat(filepath.Join(root, "profile-personal", "browser")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("default enrolment created a managed browser directory: %v", err)
	}
	account, err := loadPlatformCreditAccount(profiles.fs, filepath.Join(root, "profile-personal", "account.json"))
	if err != nil || account.Browser != compatibilityBrowser || !filepath.IsAbs(account.Browser) {
		t.Fatal("saved profile is unreadable by CQ versions that require an absolute browser path")
	}

}

func TestPlatformCreditConnectAutoDiscoversOrgProfileAndProvisionsKey(t *testing.T) {
	root := filepath.Join(t.TempDir(), "platform")
	profiles := testHeadlessPlatformProfiles(t, root)
	storedKeys := map[string]string{}
	profiles.loadAPIKey = func(scope string) (string, error) {
		if k, ok := storedKeys[scope]; ok {
			return k, nil
		}
		return "", gokeyring.ErrNotFound
	}
	profiles.storeAPIKey = func(scope, key string) error {
		storedKeys[scope] = key
		return nil
	}
	profiles.codexEmailForSubject = func(_ context.Context, subject string) string {
		if subject == "auth0|codex-owner" {
			return "me@jacobcx.dev"
		}
		return ""
	}
	profiles.connectBrowser = func(_ context.Context, _, org string, _ io.Writer) (platformCreditSession, error) {
		if org != "" {
			t.Fatalf("expected empty org for auto-discovery, got %q", org)
		}
		grant := platformcredits.RefreshGrant{Mode: "sdk", Token: "fixture-refresh-token-12345678", Subject: "auth0|codex-owner"}
		return platformCreditSession{
			Version:            1,
			Billing:            "sess-1234567890123456789012345",
			Grant:              &grant,
			discoveredOrg:      "org-auto123",
			discoveredProjects: []platformcredits.PlatformProject{{ID: "proj_auto123", IsDefault: true}},
		}, nil
	}
	profiles.readSession = func(_ context.Context, org, _ string) (platformcredits.Reading, error) {
		return platformcredits.Reading{Organization: org, AvailableMicros: 42_000_000, ObservedAt: time.Now()}, nil
	}
	created := 0
	profiles.provisionKey = func(_ context.Context, org, project string, _ io.Reader, _ io.Writer) (string, error) {
		created++
		if org != "org-auto123" || project != "proj_auto123" {
			t.Fatal("wrong project scope")
		}
		return "sk-proj-autoKeyFixture", nil
	}
	opts := platformCreditConnectOptions{ServiceAccount: true}
	profiles.promptAPIKey = promptPlatformAPIKey
	result, err := profiles.connectWithOptions(t.Context(), platformCreditConnectOptions{}, strings.NewReader("create\n"), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if result.Profile != "me-jacobcx-dev" || result.ProjectID != "proj_auto123" || !result.FallbackEnabled {
		t.Fatalf("unexpected connect result: %+v", result)
	}
	if storedKeys["me-jacobcx-dev/org-auto123"] != "sk-proj-autoKeyFixture" {
		t.Fatalf("API key was not stored under expected scope: %v", storedKeys)
	}

	again, err := profiles.connectWithOptions(t.Context(), opts, nil, io.Discard)
	if err != nil || !again.FallbackEnabled || created != 1 {
		t.Fatalf("reconnect: created=%d err=%v", created, err)
	}
	disabled, err := profiles.connectWithOptions(t.Context(), platformCreditConnectOptions{NoFallback: true}, nil, io.Discard)
	if err != nil || disabled.FallbackEnabled || !disabled.FallbackDisabled || len(discoverConnectedPlatformFallbackAccounts(profiles)) != 0 {
		t.Fatalf("billing only: %+v err=%v", disabled, err)
	}
	again, err = profiles.connectWithOptions(t.Context(), opts, nil, io.Discard)
	if err != nil || !again.FallbackEnabled || created != 1 {
		t.Fatal("reconnect lost the existing key")
	}
	old := profiles.connectBrowser
	profiles.connectBrowser = func(ctx context.Context, data, org string, out io.Writer) (platformCreditSession, error) {
		state, err := old(ctx, data, org, out)
		state.Grant.Subject = "auth0|different"
		return state, err
	}
	if _, err := profiles.connectWithOptions(t.Context(), opts, nil, io.Discard); err == nil || created != 1 {
		t.Fatal("reused another login's key")
	}
}

func TestPlatformCreditConnectPromptsForMissingProjectKey(t *testing.T) {
	root := filepath.Join(t.TempDir(), "platform")
	profiles := testHeadlessPlatformProfiles(t, root)
	storedKeys := map[string]string{}
	profiles.loadAPIKey = func(scope string) (string, error) {
		if k, ok := storedKeys[scope]; ok {
			return k, nil
		}
		return "", gokeyring.ErrNotFound
	}
	profiles.storeAPIKey = func(scope, key string) error {
		storedKeys[scope] = key
		return nil
	}
	profiles.connectBrowser = func(_ context.Context, _, _ string, _ io.Writer) (platformCreditSession, error) {
		grant := platformcredits.RefreshGrant{Mode: "sdk", Token: "fixture-refresh-token-12345678", Subject: "auth0|user"}
		return platformCreditSession{
			Version:            1,
			Billing:            "sess-1234567890123456789012345",
			Grant:              &grant,
			discoveredOrg:      "org-fallback",
			discoveredProjects: []platformcredits.PlatformProject{{ID: "proj_fallback", IsDefault: true}},
		}, nil
	}
	profiles.readSession = func(_ context.Context, org, _ string) (platformcredits.Reading, error) {
		return platformcredits.Reading{Organization: org, AvailableMicros: 10_000_000, ObservedAt: time.Now()}, nil
	}
	profiles.provisionKey = func(context.Context, string, string, io.Reader, io.Writer) (string, error) {
		t.Fatal("unexpected service account creation")
		return "", nil
	}
	if _, err := profiles.connectWithOptions(t.Context(), platformCreditConnectOptions{ServiceAccount: true, ProjectID: "proj_other"}, nil, io.Discard); err == nil {
		t.Fatal("accepted unrelated project")
	}
	profiles.promptAPIKey = promptPlatformAPIKey

	var diag bytes.Buffer
	result, err := profiles.connectWithOptions(t.Context(), platformCreditConnectOptions{}, strings.NewReader("sk-proj-manualPromptKey\n"), &diag)
	if err != nil {
		t.Fatal(err)
	}
	if !result.FallbackEnabled || result.ProjectID != "proj_fallback" {
		t.Fatalf("expected fallback enabled from prompt, got %+v", result)
	}
	if strings.Contains(diag.String(), "sk-proj-manualPromptKey") {
		t.Fatal("API key leaked into diagnostic output")
	}
	if storedKeys[result.Profile+"/org-fallback"] != "sk-proj-manualPromptKey" {
		t.Fatalf("prompted API key not stored: %v", storedKeys)
	}
}

func TestPlatformCreditDisconnectRemovesSessionsKeysAndDirs(t *testing.T) {
	root := filepath.Join(t.TempDir(), "platform")
	profiles := testHeadlessPlatformProfiles(t, root)
	var deletedSessions, deletedKeys []string
	profiles.deleteSession = func(scope string) error {
		deletedSessions = append(deletedSessions, scope)
		return nil
	}
	profiles.deleteAPIKey = func(scope string) error {
		deletedKeys = append(deletedKeys, scope)
		return nil
	}
	profiles.readSession = func(_ context.Context, org, _ string) (platformcredits.Reading, error) {
		return platformcredits.Reading{Organization: org, AvailableMicros: 5_000_000, ObservedAt: time.Now()}, nil
	}
	profiles.connectBrowser = func(_ context.Context, _, org string, _ io.Writer) (platformCreditSession, error) {
		return platformCreditSession{Version: 1, Billing: "sess-1234567890123456789012345", discoveredEmail: org + "@example.com"}, nil
	}
	for _, p := range []struct{ name, org string }{{"personal", "org-personal"}, {"work", "org-work"}} {
		if _, err := profiles.connect(t.Context(), p.name, p.org, "", "", "", io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	// Ambiguous without profile when >1 connected.
	if _, err := profiles.disconnect(t.Context(), "", false); err == nil {
		t.Fatal("expected error when multiple profiles connected and no target given")
	}
	// Disconnect by org ID.
	removed, err := profiles.disconnect(t.Context(), "org-personal", false)
	if err != nil || len(removed) != 1 || removed[0] != "personal" {
		t.Fatalf("disconnect by org = %v, err=%v", removed, err)
	}
	// Now only one profile left — zero-arg disconnect removes it.
	removed, err = profiles.disconnect(t.Context(), "", false)
	if err != nil || len(removed) != 1 || removed[0] != "work" {
		t.Fatalf("zero-arg disconnect = %v, err=%v", removed, err)
	}
	if len(deletedSessions) != 2 || len(deletedKeys) != 2 {
		t.Fatalf("deleted sessions=%v keys=%v", deletedSessions, deletedKeys)
	}
	remaining, err := profiles.listProfiles()
	if err != nil || len(remaining) != 0 {
		t.Fatalf("remaining profiles = %v, err=%v", remaining, err)
	}
}

func TestPlatformCreditBalanceOnlyReportsMissingKey(t *testing.T) {
	var out bytes.Buffer
	if err := writePlatformCredits(&out, []platformCreditResult{{Profile: "work", Status: "available", Reading: &platformcredits.Reading{Organization: "org-work", AvailableMicros: 1_000_000}}}, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "cq codex api-credits connect work --api-key") {
		t.Fatalf("missing recovery command: %s", out.String())
	}
}
