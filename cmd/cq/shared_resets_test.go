package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alecthomas/kong"

	"github.com/jacobcxdev/cq/internal/fsutil"
	codex "github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/quota"
	"github.com/jacobcxdev/cq/internal/resetcoord"
	"github.com/jacobcxdev/cq/internal/testutil"
	"github.com/jacobcxdev/cq/internal/userdirs"
)

func sharedTestRoots(t *testing.T) userdirs.Roots {
	t.Helper()
	root := testutil.PrivateRoot(t)
	return userdirs.Roots{State: filepath.Join(root, "state"), Cache: filepath.Join(root, "cache")}
}

func sharedTestConfig() sharedResetConfig {
	return sharedResetConfig{Version: 1, InstanceID: strings.Repeat("a", 32), Endpoint: "https://coordinator.example.com", Device: "jacob-pc",
		Token: strings.Repeat("A", 43), IdentityKey: base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{17}, 32)), Mode: sharedResetShadow}
}

func TestSharedResetOptInCannotFallBackAfterConfigLoss(t *testing.T) {
	roots := sharedTestRoots(t)
	if got, err := loadSharedResetConfig(roots); got != nil || err != nil {
		t.Fatalf("new installation returned %v, %v", got != nil, err)
	}
	cfg := sharedTestConfig()
	if err := saveSharedResetConfig(roots, cfg); err != nil {
		t.Fatal(err)
	}
	got, err := loadSharedResetConfig(roots)
	if err != nil || got == nil || got.Mode != sharedResetShadow {
		t.Fatalf("shadow config unavailable: %v", err)
	}
	if err := activateSharedResetConfig(t.Context(), roots); err != nil {
		t.Fatal(err)
	}
	got, err = loadSharedResetConfig(roots)
	if err != nil || got == nil || got.Mode != sharedResetActive {
		t.Fatalf("shared config unavailable: %v", err)
	}
	if err := os.Remove(sharedResetConfigPath(roots)); err != nil {
		t.Fatal(err)
	}
	if got, err := loadSharedResetConfig(roots); got != nil || !errors.Is(err, errSharedResetAuthorityUnavailable) {
		t.Fatalf("loss could reopen local mode: present=%v err=%v", got != nil, err)
	}
}

func TestSharedResetCutoverRejectsEnabledScheduleAndOrphanAttempt(t *testing.T) {
	roots := sharedTestRoots(t)
	if err := saveSharedResetConfig(roots, sharedTestConfig()); err != nil {
		t.Fatal(err)
	}
	store := codex.NewResetAutomationStore(testutil.PrivateFS(t, roots.State), filepath.Join(roots.State, "codex-reset-schedule.json"))
	if _, err := store.Update(t.Context(), func(s *codex.ResetAutomationState) error { s.Enabled = true; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := activateSharedResetConfig(t.Context(), roots); !errors.Is(err, errSharedResetLocalActive) {
		t.Fatalf("enabled schedule: %v", err)
	}
	if _, err := store.Update(t.Context(), func(s *codex.ResetAutomationState) error { s.Enabled = false; return nil }); err != nil {
		t.Fatal(err)
	}
	attempts, err := codex.NewResetAttemptStore(fsutil.OSFileSystem{}, roots.Cache)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := attempts.Ensure("an-account-absent-from-policy", "a-grant", systemClock{}.Now()); err != nil {
		t.Fatal(err)
	}
	if err := activateSharedResetConfig(t.Context(), roots); !errors.Is(err, errSharedResetPending) {
		t.Fatalf("unresolved attempt: %v", err)
	}
}

func TestSharedResetPolicyEditPreservesUnrelatedGrants(t *testing.T) {
	pair := resetcoord.GrantRef{Account: strings.Repeat("a", 64), Grant: strings.Repeat("b", 64)}
	other := resetcoord.GrantRef{Account: strings.Repeat("a", 64), Grant: strings.Repeat("c", 64)}
	p := resetcoord.Policy{Revision: 6, Enabled: true, AllowedGrants: []resetcoord.GrantRef{pair, other}}
	if err := changeSharedResetPolicy(&p, "hold", pair, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if err := changeSharedResetPolicy(&p, "pin", other, time.Unix(2_000_000_000, 0)); err != nil {
		t.Fatal(err)
	}
	if p.Revision != 6 || !p.Enabled || len(p.AllowedGrants) != 2 || len(p.Holds) != 1 || p.Holds[0] != pair ||
		len(p.Pins) != 1 || p.Pins[0].GrantRef != other {
		t.Fatalf("unrelated policy changed: %+v", p)
	}
}

func TestSharedResetCLIRejectsSecretArguments(t *testing.T) {
	var cli CLI
	parser, err := kong.New(&cli)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parser.Parse([]string{"codex", "resets", "shared", "enrol", "https://example.test", "--token", "secret"}); err == nil {
		t.Fatal("enrol accepted a credential on argv")
	}
	ctx, err := parser.Parse([]string{"codex", "resets", "shared", "enrol", "https://example.test"})
	if err != nil {
		t.Fatal(err)
	}
	if got := ctx.Command(); got != "codex resets shared enrol <endpoint>" {
		t.Fatalf("wrong command grammar: %s", got)
	}
}

func TestSharedResetImportKeepsPinsAndCancelledGrants(t *testing.T) {
	now := time.Date(2026, 12, 5, 1, 0, 0, 0, time.UTC)
	at := now.Add(time.Hour)
	ids, err := resetcoord.NewIdentityMap(bytes.Repeat([]byte{7}, 32), []codex.LogicalAccount{{Key: "local", Identity: codex.AccountIdentity{AccountID: "provider-account", UserID: "provider-user"}}})
	if err != nil {
		t.Fatal(err)
	}
	state := codex.ResetAutomationState{Mode: codex.ResetAutomationAdaptive, AutoEnrol: true, Entries: []codex.ResetAutomationEntry{
		{AccountKey: "local", CreditID: "pinned", Pinned: true, At: &at, State: codex.ResetAutomationPending},
		{AccountKey: "local", CreditID: "cancelled", State: codex.ResetAutomationCancelled},
		{AccountKey: "local", CreditID: "completed", State: codex.ResetAutomationCompleted},
	}}
	p, err := mergeLocalSharedResetPolicy(resetcoord.Policy{Revision: 4}, state, ids, now)
	if err != nil {
		t.Fatal(err)
	}
	if p.Enabled || p.Revision != 4 || !p.AutoEnrol || len(p.AllowedGrants) != 1 || len(p.Pins) != 1 || len(p.Holds) != 1 {
		t.Fatalf("wrong import authority: %+v", p)
	}
	held, _ := ids.Grant("local", "cancelled")
	if p.Holds[0].Grant != held || p.Pins[0].At != at.Unix() {
		t.Fatalf("would lose local holds or pins: %+v", p)
	}
	p.Enabled = true
	if _, err := mergeLocalSharedResetPolicy(p, state, ids, now); err == nil {
		t.Fatal("overwrote enabled shared policy")
	}
}

func TestSharedResetInterruptedCutoverRequiresExplicitResume(t *testing.T) {
	roots := sharedTestRoots(t)
	if err := saveSharedResetConfig(roots, sharedTestConfig()); err != nil {
		t.Fatal(err)
	}
	fs, err := sharedResetFilesystem(roots)
	if err != nil {
		t.Fatal(err)
	}
	if err := fsutil.SecureAtomicWrite(fs, sharedResetAuthorityPath(roots), []byte(sharedTestConfig().authorityMarker())); err != nil {
		t.Fatal(err)
	}
	if cfg, err := loadSharedResetConfig(roots); cfg != nil || !errors.Is(err, errSharedResetAuthorityUnavailable) {
		t.Fatalf("runtime accepted interrupted cutover: %v %v", cfg != nil, err)
	}
	if err := activateSharedResetConfig(t.Context(), roots); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadSharedResetConfig(roots)
	if err != nil || cfg == nil || cfg.Mode != sharedResetActive {
		t.Fatalf("explicit activation did not resume: %v %v", cfg != nil, err)
	}
}

func TestSharedResetHumanStatusExplainsStaleAndPendingAuthority(t *testing.T) {
	var out bytes.Buffer
	now := time.Unix(2_000_000_000, 0)
	state := resetcoord.State{Now: now.Unix(), Policy: resetcoord.Policy{Revision: 4, Enabled: true},
		Plan:    &resetcoord.Plan{Revision: 9, Device: "mac", PublishRequest: resetcoord.PublishRequest{ExpiresAt: now.Unix() - 1, Decision: json.RawMessage(`{"as_of":"2033-05-18T03:32:20Z"}`)}},
		Devices: []resetcoord.Device{{ID: "mac", Active: true}, {ID: "jacob-pc"}},
		Claims:  []resetcoord.Claim{{State: resetcoord.ClaimIndeterminate, RequestID: "sensitive-provider-request-id"}},
	}
	renderSharedResetHumanStatus(&out, sharedResetActive, "jacob-pc", &state)
	for _, word := range []string{"revision 9", "stale", "mac", "jacob-pc · awaiting cutover", "1 unresolved"} {
		if !strings.Contains(out.String(), word) {
			t.Errorf("missing %q in %s", word, out.String())
		}
	}
	if strings.Contains(out.String(), "sensitive-provider-request-id") {
		t.Fatal("provider request ID leaked")
	}
}

func TestSharedResetCutoverBindsCoordinatorInstance(t *testing.T) {
	roots := sharedTestRoots(t)
	cfg := sharedTestConfig()
	if err := saveSharedResetConfig(roots, cfg); err != nil {
		t.Fatal(err)
	}
	if err := activateSharedResetConfig(t.Context(), roots); err != nil {
		t.Fatal(err)
	}
	cfg.Mode = sharedResetActive
	cfg.InstanceID = strings.Repeat("c", 32)
	if err := saveSharedResetConfig(roots, cfg); err != nil {
		t.Fatal(err)
	}
	for _, resume := range []bool{false, true} {
		current, err := readSharedResetConfig(roots, resume)
		if current != nil || !errors.Is(err, errSharedResetAuthorityUnavailable) {
			t.Errorf("accepted different coordinator, resume=%t current=%t error=%v", resume, current != nil, err)
		}
	}
}

func TestSharedResetLeaveRequiresRetiredInstanceAndPausedLocalSchedule(t *testing.T) {
	roots := sharedTestRoots(t)
	cfg := sharedTestConfig()
	if err := saveSharedResetConfig(roots, cfg); err != nil {
		t.Fatal(err)
	}
	if err := activateSharedResetConfig(t.Context(), roots); err != nil {
		t.Fatal(err)
	}
	cfg.Mode = sharedResetActive
	live := resetcoord.State{InstanceID: cfg.InstanceID}
	if err := leaveSharedResetConfig(t.Context(), roots, cfg, live); err == nil {
		t.Fatal("live coordinator allowed local rollback")
	}
	live.Retired = true
	live.Claims = []resetcoord.Claim{{State: resetcoord.Armed}}
	if err := leaveSharedResetConfig(t.Context(), roots, cfg, live); err == nil {
		t.Fatal("armed claim allowed local rollback")
	}
	live.Claims = nil
	foreign := live
	foreign.InstanceID = strings.Repeat("d", 32)
	if err := leaveSharedResetConfig(t.Context(), roots, cfg, foreign); err == nil {
		t.Fatal("foreign retirement allowed local rollback")
	}
	store := codex.NewResetAutomationStore(testutil.PrivateFS(t, roots.State), filepath.Join(roots.State, "codex-reset-schedule.json"))
	if _, err := store.Update(t.Context(), func(s *codex.ResetAutomationState) error { s.Enabled = true; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := leaveSharedResetConfig(t.Context(), roots, cfg, live); !errors.Is(err, errSharedResetLocalActive) {
		t.Fatalf("active local schedule: %v", err)
	}
	if _, err := store.Update(t.Context(), func(s *codex.ResetAutomationState) error { s.Enabled = false; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := leaveSharedResetConfig(t.Context(), roots, cfg, live); err != nil {
		t.Fatal(err)
	}
	current, err := loadSharedResetConfig(roots)
	if current != nil || err != nil {
		t.Fatalf("retired device could not return to local mode: %t %v", current != nil, err)
	}
	if _, err := os.Stat(sharedResetConfigPath(roots)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("retired credentials remain: %v", err)
	}
	if status, err := store.Load(); err != nil || status.Enabled {
		t.Fatalf("local schedule was silently reenabled: %t %v", status.Enabled, err)
	}
	// A deliberately new coordinator can enrol in shadow mode after the
	// old instance has been permanently retired.
	fresh := sharedTestConfig()
	fresh.InstanceID = strings.Repeat("e", 32)
	if err := saveSharedResetConfig(roots, fresh); err != nil {
		t.Fatal(err)
	}
	if got, err := loadSharedResetConfig(roots); err != nil || got == nil || got.InstanceID != fresh.InstanceID || got.Mode != sharedResetShadow {
		t.Fatalf("retirement marker interfered with new shadow enrolment: present=%t error=%v", got != nil, err)
	}

}

func TestSharedImportPreservesActiveHintOnlyForExactPortfolio(t *testing.T) {
	now := time.Unix(800, 0).UTC()
	ids, err := resetcoord.NewIdentityMap(bytes.Repeat([]byte{17}, 32), []codex.LogicalAccount{
		{Key: "machine-key", Identity: codex.AccountIdentity{AccountID: "workspace", UserID: "user"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	account, _ := ids.Account("machine-key")
	local := &quota.DemandHint{Start: now.Add(-10 * time.Minute), Until: now.Add(time.Hour), Multiplier: 2, ReferenceRate: 3, AccountRates: map[string]float64{"machine-key": 3},
		Workloads: []quota.DemandHintWorkload{{AccountKey: "machine-key", EligibleAccounts: []string{"machine-key"}, BurnUnitsPerS: 3}}}
	got := canonicalImportedDemandHint(local, ids, []string{account}, now)
	if got == nil || got.AccountRates[account] != 3 || got.Workloads[0].AccountKey != account ||
		!got.Until.Equal(local.Until) || !got.Start.Equal(now) || got.Multiplier != 2 || local.AccountRates["machine-key"] != 3 {
		t.Fatalf("unexpected migrated demand: %+v", got)
	}
	if got := canonicalImportedDemandHint(local, ids, []string{account, "unknown"}, now); got != nil {
		t.Fatal("an existing local hint cannot stand for a larger shared portfolio")
	}
}

func TestSharedResetExpansionArguments(t *testing.T) {
	var cli CLI
	parser, err := kong.New(&cli)
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"codex", "resets", "shared", "expand", "https://example.test", "instance"}
	if _, err := parser.Parse(args); err == nil {
		t.Fatal("accepted expansion without a roster")
	}
	ctx, err := parser.Parse(append(args, "account1", "account2"))
	if err != nil {
		t.Fatal(err)
	}
	if got := ctx.Command(); got != "codex resets shared expand <endpoint> <instance-id> <accounts>" {
		t.Fatalf("wrong expansion grammar: %s", got)
	}
}
