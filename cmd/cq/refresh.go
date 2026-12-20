package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/jacobcxdev/cq/internal/app"
	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/httputil"
	"github.com/jacobcxdev/cq/internal/keyring"
	"github.com/jacobcxdev/cq/internal/provider"
	claudeprov "github.com/jacobcxdev/cq/internal/provider/claude"
	codexprov "github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/proxy"
	"github.com/jacobcxdev/cq/internal/userdirs"
)

// refreshMarginMs is how far ahead of expiry we proactively refresh (30 min).
const refreshMarginMs = 30 * 60 * 1000

var (
	discoverClaudeAccountsFn  = keyring.DiscoverClaudeAccounts
	newHTTPClientFn           = func(timeout time.Duration, version string) httputil.Doer { return httputil.NewClient(timeout, version) }
	refreshCodexAccountsFn    = refreshCodexAccounts
	refreshGrokAccountsFn     = refreshGrokAccounts
	invalidateProviderCacheFn = invalidateProviderCache
	refreshFSFactory          = func() fsutil.DurableFileSystem { return fsutil.OSFileSystem{} }
	persistRefreshedTokenFn   = keyring.PersistRefreshedToken
	storeCQAccountFn          = keyring.StoreCQAccount
	activeClaudeEmailFn       = keyring.ActiveClaudeEmail
	isStdinTerminalFn         = isStdinTerminal
	resolveRefreshRootsFn     = userdirs.Default
	reconcileRefreshRuntimeFn = func(context.Context, func() error) error { return nil }
)

func runRefreshCommand(args []string) error {
	if helpRequested(args) {
		return writeManualHelp(os.Stdout, []string{"refresh"})
	}
	if len(args) > 0 {
		return fmt.Errorf("refresh: unexpected arguments")
	}
	return runRefresh()
}

func runRefresh() error {
	if _, err := resolveRefreshRootsFn(); err != nil {
		return fmt.Errorf("resolve CQ directories: %w", err)
	}
	refreshErr := refreshAccounts()
	return errors.Join(refreshErr, reconcileRefreshRuntimeFn(context.Background(), refreshAccounts))
}

func refreshAccounts() (returnErr error) {
	accounts := discoverClaudeAccountsFn()
	httpClient := newHTTPClientFn(10*time.Second, version)
	ctx := context.Background()
	now := time.Now().UnixMilli()

	var claudeChanged bool
	var needsReauth []keyring.ClaudeOAuth
	if len(accounts) > 0 {
		// Sync fresh anonymous keychain tokens into stale identified entries.
		// After Claude Code rotates tokens, mergeAnonymousFresh can't match
		// them (token affinity fails). We resolve the anonymous entry's email
		// via the profile API and sync its tokens into the matching account.
		accounts, claudeChanged = syncAnonymousToIdentifiedWithChange(ctx, httpClient, accounts, now)

		threshold := now + refreshMarginMs
		for _, acct := range accounts {
			if acct.RefreshToken == "" && acct.ExpiresAt > 0 && acct.ExpiresAt < now {
				if acct.Email == "" && acct.AccountUUID == "" {
					continue
				}
				needsReauth = append(needsReauth, acct)
				continue
			}
			if acct.RefreshToken == "" {
				continue
			}
			if acct.ExpiresAt == 0 || acct.ExpiresAt > threshold {
				continue // unknown expiry or token still fresh
			}

			label := acctLabel(acct)

			rr, err := claudeprov.RefreshToken(ctx, httpClient, acct.RefreshToken, acct.Scopes)
			if err != nil {
				fmt.Fprintf(os.Stderr, "cq: refresh %s: %v\n", label, err)
				needsReauth = append(needsReauth, acct)
				continue
			}

			acct.AccessToken = rr.AccessToken
			acct.ExpiresAt = now + rr.ExpiresIn*1000
			if rr.RefreshToken != "" {
				acct.RefreshToken = rr.RefreshToken
			}

			persistRefreshedTokenFn(&acct)
			if acct.AccountUUID != "" {
				if err := storeCQAccountFn(&acct); err != nil {
					fmt.Fprintf(os.Stderr, "cq: store %s: %v\n", label, err)
				}
			}

			claudeChanged = true
			fmt.Fprintf(os.Stderr, "cq: refreshed %s\n", label)
		}
	}

	if claudeChanged {
		invalidateProviderCacheFn(provider.Claude)
	}

	// Renew OpenCode independently of other credential authorities and
	// before any interactive reauthentication.
	if err := refreshOpenCodeOAuth(ctx, httpClient); err != nil {
		defer func() { returnErr = errors.Join(returnErr, err) }()
	}

	codexChanged, codexErr := refreshCodexAccountsFn(ctx, httpClient, now)
	if codexErr != nil {
		// Failed renewals must not hide successes or prevent other providers
		// from renewing their own credentials.
		defer func() { returnErr = errors.Join(returnErr, codexErr) }()
	}
	if codexChanged {
		invalidateProviderCacheFn(provider.Codex)
	}

	grokChanged, grokErr := refreshGrokAccountsFn(ctx)
	if grokErr != nil {
		return grokErr
	}
	if grokChanged {
		invalidateProviderCacheFn(provider.Grok)
	}
	if len(accounts) == 0 {
		return nil
	}

	if len(needsReauth) == 0 {
		return nil
	}

	if !isStdinTerminalFn() {
		return fmt.Errorf("%d account(s) need interactive reauth (run `cq refresh` in a terminal)", len(needsReauth))
	}

	fmt.Fprintf(os.Stderr, "\n%d account(s) need to sign in again:\n", len(needsReauth))
	scanner := bufio.NewScanner(os.Stdin)
	var failed int
	for _, acct := range needsReauth {
		label := acctLabel(acct)
		fmt.Fprintf(os.Stderr, "\n  Sign in as: %s\n", label)
		fmt.Fprintf(os.Stderr, "  Press Enter to open browser (or 's' to skip): ")

		if !scanner.Scan() {
			break
		}
		if strings.TrimSpace(scanner.Text()) == "s" {
			fmt.Fprintf(os.Stderr, "  skipped\n")
			failed++
			continue
		}

		if err := app.RunLogin(ctx, httpClient, false); err != nil {
			fmt.Fprintf(os.Stderr, "  login failed: %v\n", err)
			failed++
			continue
		}
	}

	if failed > 0 {
		return fmt.Errorf("%d account(s) still need reauth", failed)
	}
	return nil
}

func refreshCodexAccounts(ctx context.Context, client httputil.Doer, nowMs int64) (bool, error) {
	fs := refreshFSFactory()
	control, err := codexprov.OpenDefaultCredentialRefreshControl(ctx, fs, client, proxy.OpenCodexRefreshAuthority)
	if err != nil {
		return false, codexRefreshAuthorityError(err)
	}
	defer control.Close()
	return refreshManagedCodexAuthority(ctx, control, time.UnixMilli(nowMs))
}

type codexRefreshAuthority interface {
	codexprov.CredentialInventory
	codexprov.CredentialRefreshBroker
}

func refreshManagedCodexAuthority(ctx context.Context, authority codexRefreshAuthority, now time.Time) (bool, error) {
	if authority == nil {
		return false, codexprov.ErrCredentialAuthorityUnavailable
	}
	inventory, err := authority.List(ctx)
	if err != nil {
		return false, codexRefreshAuthorityError(err)
	}
	for _, source := range inventory.ExternalSources {
		if source.ErrorCode != "" && !source.OptionalAbsent {
			return false, codexprov.ErrCredentialInventoryDegraded
		}
	}

	threshold := now.Add(time.Duration(refreshMarginMs) * time.Millisecond)
	changed := false
	failed, rejected := 0, 0
	for _, logical := range inventory.Accounts {
		freshExternal := hasFreshExternalCodexLogin(logical, threshold)
		for _, candidate := range codexprov.ResolveCandidate(logical, "", now) {
			if candidate.Source != codexprov.SourceManaged || !candidate.CQAuthored || !candidate.RefreshEligible {
				continue
			}
			if candidate.AccessExpiresAt.IsZero() || candidate.AccessExpiresAt.After(threshold) {
				continue
			}
			// Keep renewing live CQ logins. An already expired duplicate can
			// wait while the same account has a usable external sign-in.
			if freshExternal && candidate.Ref.AccountKey == logical.Key && !candidate.AccessExpiresAt.After(now) {
				continue
			}
			if err := ctx.Err(); err != nil {
				return changed, err
			}
			if _, err := authority.Refresh(ctx, candidate.Ref, candidate.Revision); err != nil {
				// Another operation may have renewed or transferred this login
				// since the inventory snapshot. Never retry the old revision.
				if errors.Is(err, codexprov.ErrStaleRevision) || errors.Is(err, codexprov.ErrRefreshIneligible) {
					continue
				}
				failed++
				if isCodexAccountRejection(err) {
					rejected++
				}
				continue
			}
			changed = true
		}
	}
	if err := ctx.Err(); err != nil {
		return changed, err
	}
	if failed > 0 {
		// Broker errors can contain sensitive account details.
		cause := codexprov.ErrRefreshUnavailable
		if failed == rejected {
			cause = errCodexAccountRejected
		}
		return changed, fmt.Errorf("%w (%d failed)", cause, failed)
	}
	return changed, nil
}

func hasFreshExternalCodexLogin(logical codexprov.LogicalAccount, threshold time.Time) bool {
	if !logical.Routable || logical.Unstable || logical.Key == "" || logical.Identity.AccountID == "" || logical.Identity.UserID == "" {
		return false
	}
	for _, candidate := range logical.Candidates {
		if candidate.Source == codexprov.SourceExternal && candidate.Ref.AccountKey == logical.Key &&
			candidate.Ref.CandidateID != "" && candidate.Revision != "" && !candidate.AccessExpiresAt.IsZero() &&
			codexprov.CandidateAvailabilityAt(candidate, threshold) == codexprov.CandidateReady {
			return true
		}
	}
	return false
}

func codexRefreshAuthorityError(err error) error {
	switch {
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	case errors.Is(err, codexprov.ErrCredentialInventoryDegraded):
		return codexprov.ErrCredentialInventoryDegraded
	default:
		return codexprov.ErrCredentialAuthorityUnavailable
	}
}

// syncAnonymousToIdentified resolves anonymous keychain entries via the
// profile API and syncs their fresh tokens into matching identified entries.
// This handles the case where Claude Code has rotated both access and refresh
// tokens in the keychain but our stored identified entry is stale.
func syncAnonymousToIdentified(ctx context.Context, client httputil.Doer, accounts []keyring.ClaudeOAuth, nowMs int64) []keyring.ClaudeOAuth {
	updated, _ := syncAnonymousToIdentifiedWithChange(ctx, client, accounts, nowMs)
	return updated
}

// syncAnonymousToIdentifiedWithChange is the testable variant of
// syncAnonymousToIdentified that also reports whether any stored account was
// updated with fresher anonymous tokens.
func syncAnonymousToIdentifiedWithChange(ctx context.Context, client httputil.Doer, accounts []keyring.ClaudeOAuth, nowMs int64) ([]keyring.ClaudeOAuth, bool) {
	if len(accounts) == 0 {
		return accounts, false
	}

	updated := append([]keyring.ClaudeOAuth(nil), accounts...)
	identifiedByEmail := make(map[string]int)
	for i, acct := range updated {
		if acct.Email != "" {
			identifiedByEmail[strings.ToLower(acct.Email)] = i
		}
	}

	changed := false
	remove := make(map[int]struct{})
	for i, acct := range updated {
		if acct.Email != "" || acct.AccessToken == "" || acct.ExpiresAt <= nowMs {
			continue
		}
		email := resolveProfileEmail(ctx, client, acct.AccessToken)
		if email == "" {
			continue
		}
		idx, ok := identifiedByEmail[strings.ToLower(email)]
		if !ok {
			continue
		}
		if updated[idx].ExpiresAt > acct.ExpiresAt {
			continue
		}
		if updated[idx].AccessToken == acct.AccessToken && updated[idx].RefreshToken == acct.RefreshToken && updated[idx].ExpiresAt == acct.ExpiresAt {
			continue
		}

		repaired := updated[idx]
		repaired.AccessToken = acct.AccessToken
		repaired.RefreshToken = acct.RefreshToken
		repaired.ExpiresAt = acct.ExpiresAt
		if len(acct.Scopes) > 0 {
			repaired.Scopes = acct.Scopes
		}
		updated[idx] = repaired
		persistRefreshedTokenFn(&updated[idx])
		if updated[idx].AccountUUID != "" {
			if err := storeCQAccountFn(&updated[idx]); err != nil {
				fmt.Fprintf(os.Stderr, "cq: store %s: %v\n", acctLabel(updated[idx]), err)
			}
		}
		remove[i] = struct{}{}
		changed = true
	}
	if !changed {
		return updated, false
	}

	result := make([]keyring.ClaudeOAuth, 0, len(updated)-len(remove))
	for i, acct := range updated {
		if _, dropped := remove[i]; dropped {
			continue
		}
		result = append(result, acct)
	}
	return result, true
}

// resolveProfileEmail calls the Claude profile API to determine the email
// associated with an access token.
func resolveProfileEmail(ctx context.Context, client httputil.Doer, token string) string {
	req, err := http.NewRequestWithContext(ctx, "GET", "https://api.anthropic.com/api/oauth/profile", nil)
	if err != nil {
		return ""
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("anthropic-beta", "oauth-2025-04-20")

	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	body, err := httputil.ReadBody(resp.Body)
	if err != nil {
		return ""
	}
	var parsed struct {
		Account struct {
			Email string `json:"email"`
		} `json:"account"`
	}
	if json.Unmarshal(body, &parsed) != nil {
		return ""
	}
	return parsed.Account.Email
}

func acctLabel(acct keyring.ClaudeOAuth) string {
	if acct.Email != "" {
		return acct.Email
	}
	return "unknown"
}

func isStdinTerminal() bool {
	fi, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}

func refreshGrokAccounts(ctx context.Context) (bool, error) {
	roots, err := resolveRefreshRootsFn()
	if err != nil {
		return false, err
	}
	authority := newGrokAuthority(fsutil.OSFileSystem{}, roots.Config, grokHTTPClient(15*time.Second))
	accounts, err := authority.Accounts(ctx)
	if err != nil || len(accounts) == 0 {
		return false, err
	}
	if err := authority.Refresh(ctx); err != nil {
		return false, err
	}
	return true, nil
}
