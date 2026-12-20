package main

import (
	"errors"
	"net/rpc"
	"strings"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/auth"
	"github.com/jacobcxdev/cq/internal/installstate"
	codexprov "github.com/jacobcxdev/cq/internal/provider/codex"
)

func TestRefreshExitCodeSeparatesAccountRejectionsFromServiceFailures(t *testing.T) {
	now := time.Now()
	var inventory codexprov.Inventory
	for _, id := range []codexprov.CandidateID{"a", "b"} {
		inventory.Accounts = append(inventory.Accounts, codexprov.LogicalAccount{
			Candidates: []codexprov.CredentialCandidate{{
				Ref: codexprov.CandidateRef{CandidateID: id}, Source: codexprov.SourceManaged,
				CQAuthored: true, RefreshEligible: true, AccessExpiresAt: now.Add(-time.Minute),
			}},
		})
	}
	rejected := &auth.CodexTokenHTTPError{StatusCode: 401}
	private := errors.New("private failure detail")
	for _, tc := range []struct {
		name                     string
		first, second, reconcile error
		exit                     int
	}{
		{"success", nil, nil, nil, 0},
		{"one rejected", rejected, nil, nil, 42},
		{"broker rejection", rpc.ServerError(rejected.Error()), nil, nil, 42},
		{"both rejected", rejected, &auth.CodexTokenHTTPError{StatusCode: 400}, nil, 42},
		{"unrecognised response", rpc.ServerError("other " + rejected.Error()), nil, nil, 1},
		{"text alone", errors.New(rejected.Error()), nil, nil, 1},
		{"limited", &auth.CodexTokenHTTPError{StatusCode: 429}, nil, nil, 1},
		{"transient", &auth.CodexTokenHTTPError{StatusCode: 503}, nil, nil, 1},
		{"storage", rejected, &codexprov.RefreshPersistenceError{Err: private}, nil, 1},
		{"authority", codexprov.ErrCredentialAuthorityUnavailable, rejected, nil, 1},
		{"mixed", errors.Join(rejected, private), nil, nil, 1},
		{"runtime", rejected, nil, errors.New("upgrade failed"), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			authority := &testCodexRefreshAuthority{inventory: inventory, refresh: func(call int) error {
				return []error{tc.first, tc.second}[call-1]
			}}
			_, err := refreshManagedCodexAuthority(t.Context(), authority, now)
			if err != nil && (!errors.Is(err, codexprov.ErrRefreshUnavailable) || strings.Contains(err.Error(), private.Error())) {
				t.Fatalf("expected sanitised broker failure, got %v", err)
			}
			if got := refreshExitCode(errors.Join(errors.Join(err), tc.reconcile)); got != tc.exit {
				t.Fatalf("refresh exit = %d, want %d", got, tc.exit)
			}
		})
	}
}

func TestHomebrewUpgradeAfterRefreshExit(t *testing.T) {
	for _, tc := range []struct {
		name    string
		failure error
		commit  bool
	}{
		{"account rejection", errCodexAccountRejected, true},
		{"credential service failed too", errors.Join(errCodexAccountRejected, codexprov.ErrCredentialAuthorityUnavailable), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lifecycle, platform, store, previous, candidate := homebrewUpgradeServiceFixture(t)
			lifecycle.Platform = foregroundUpgradeRefreshPlatform{retainedServicePlatform: platform, refreshEntry: func() error {
				var refresh componentStatus
				refresh.recordRefreshExit(refreshExitCode(tc.failure))
				platform.refreshHealthy = refresh.Healthy
				if tc.commit {
					var output strings.Builder
					if err := writeServiceStatus(&output, serviceStatus{Refresh: refresh}); err != nil || !strings.Contains(output.String(), "Refresh warning:") {
						t.Fatalf("missing account warning: %q, %v", output.String(), err)
					}
				}
				return nil
			}}
			_, err := lifecycle.Upgrade(t.Context(), installstate.OwnerHomebrew, candidate.Path)
			want := candidate
			if !tc.commit {
				want = previous
				if !errors.Is(err, ErrServiceUnhealthy) {
					t.Fatalf("missing rollback error: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			record, err := store.Load()
			if err != nil || record.BinaryDigest != want.SHA256 || platform.live != want.Path || platform.refresh != want.Path {
				t.Fatalf("unexpected upgrade state: record=%+v live=%q refresh=%q err=%v", record, platform.live, platform.refresh, err)
			}
		})
	}
}
