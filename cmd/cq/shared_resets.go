package main

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jacobcxdev/cq/internal/fsutil"
	codex "github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/resetcoord"
	"github.com/jacobcxdev/cq/internal/userdirs"
)

const (
	sharedResetShadow        = "shadow"
	sharedResetActive        = "shared"
	sharedResetConfigFile    = "codex-shared-resets.json"
	sharedResetAuthorityFile = "codex-shared-resets.authority"
)

var (
	errSharedResetAuthorityUnavailable = errors.New("shared Codex reset authority is unavailable")
	errSharedResetLocalActive          = errors.New("pause the local Codex reset schedule before cutover")
	errSharedResetPending              = errors.New("reconcile all local Codex reset attempts before cutover")
)

type sharedResetConfig struct {
	Version     int    `json:"version"`
	InstanceID  string `json:"instance_id"`
	Endpoint    string `json:"endpoint"`
	Device      string `json:"device"`
	Token       string `json:"token"`
	IdentityKey string `json:"identity_key"`
	Mode        string `json:"mode"`
}

func sharedResetConfigPath(roots userdirs.Roots) string {
	return filepath.Join(roots.State, sharedResetConfigFile)
}

func sharedResetAuthorityPath(roots userdirs.Roots) string {
	return filepath.Join(roots.State, sharedResetAuthorityFile)
}

func sharedResetFilesystem(roots userdirs.Roots) (fsutil.OSFileSystem, error) {
	if !filepath.IsAbs(roots.State) {
		return fsutil.OSFileSystem{}, errSharedResetAuthorityUnavailable
	}
	return (fsutil.OSFileSystem{}).WithPrivateDestination(roots.State)
}

func loadSharedResetConfig(roots userdirs.Roots) (*sharedResetConfig, error) {
	return readSharedResetConfig(roots, false)
}

// Only the explicit cutover command may resume a matching, interrupted write.
func readSharedResetConfig(roots userdirs.Roots, resumeCutover bool) (*sharedResetConfig, error) {
	return readSharedResetConfigState(roots, resumeCutover, false)
}

func readSharedResetConfigState(roots userdirs.Roots, resumeCutover, resumeLeave bool) (*sharedResetConfig, error) {
	fs, err := sharedResetFilesystem(roots)
	if err != nil {
		return nil, err
	}
	marker, markerErr := fsutil.ReadSecureFile(fs, sharedResetAuthorityPath(roots), 64)
	if markerErr != nil && !errors.Is(markerErr, os.ErrNotExist) {
		return nil, errSharedResetAuthorityUnavailable
	}
	retired := retiredSharedResetIdentity(string(marker))
	data, err := fsutil.ReadSecureFile(fs, sharedResetConfigPath(roots), 4096)
	if errors.Is(err, os.ErrNotExist) && (errors.Is(markerErr, os.ErrNotExist) || retired != "") {
		return nil, nil
	}
	if err != nil {
		return nil, errSharedResetAuthorityUnavailable
	}
	defer clear(data)
	var cfg sharedResetConfig
	if json.Unmarshal(data, &cfg) != nil || cfg.validate() != nil {
		return nil, errSharedResetAuthorityUnavailable
	}
	if retired != "" {
		if retired == cfg.InstanceID {
			if resumeLeave {
				return &cfg, nil
			}
			return nil, nil
		}
		if cfg.Mode != sharedResetShadow {
			return nil, errSharedResetAuthorityUnavailable
		}
		return &cfg, nil
	}
	if markerErr == nil && (string(marker) != cfg.authorityMarker() || (!resumeCutover && cfg.Mode != sharedResetActive)) ||
		markerErr != nil && cfg.Mode == sharedResetActive {
		return nil, errSharedResetAuthorityUnavailable
	}
	return &cfg, nil
}

func (cfg sharedResetConfig) validate() error {
	u, err := url.Parse(cfg.Endpoint)
	key, keyErr := cfg.Key()
	defer clear(key)
	token, tokenErr := base64.RawURLEncoding.DecodeString(cfg.Token)
	instance, instanceErr := hex.DecodeString(cfg.InstanceID)
	defer clear(token)
	if cfg.Version != 1 || err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawPath != "" || u.Opaque != "" || strings.Contains(cfg.Endpoint, "#") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		cfg.Device == "" || len(cfg.Device) > 64 || strings.ContainsAny(cfg.Device, "\r\n\t ") ||
		tokenErr != nil || len(token) != 32 || keyErr != nil || instanceErr != nil || len(instance) != 16 || strings.ToLower(cfg.InstanceID) != cfg.InstanceID ||
		(cfg.Mode != sharedResetShadow && cfg.Mode != sharedResetActive) {
		return errors.New("invalid shared Codex reset configuration")
	}
	return nil
}

func (cfg sharedResetConfig) authorityMarker() string {
	return "cq-shared-reset-v1 " + cfg.InstanceID + "\n"
}

func retiredSharedResetIdentity(marker string) string {
	id, ok := strings.CutPrefix(marker, "cq-shared-reset-retired-v1 ")
	if !ok || !strings.HasSuffix(id, "\n") {
		return ""
	}
	id = strings.TrimSuffix(id, "\n")
	b, err := hex.DecodeString(id)
	if err != nil || len(b) != 16 || strings.ToLower(id) != id {
		return ""
	}
	return id
}

func (cfg sharedResetConfig) Client(transport *http.Client) (*resetcoord.Client, error) {
	client, err := resetcoord.New(cfg.Endpoint, cfg.Token, transport)
	if err != nil {
		return nil, err
	}
	return client.BindInstance(cfg.InstanceID)
}

func (cfg sharedResetConfig) Key() ([]byte, error) {
	key, err := base64.RawURLEncoding.DecodeString(cfg.IdentityKey)
	if err != nil || len(key) != 32 {
		clear(key)
		return nil, errors.New("invalid reset portfolio identity key")
	}
	return key, nil
}

func saveSharedResetConfig(roots userdirs.Roots, cfg sharedResetConfig) error {
	if err := cfg.validate(); err != nil {
		return err
	}
	fs, err := sharedResetFilesystem(roots)
	if err != nil {
		return err
	}
	if err := fsutil.EnsureSecureDirectory(fs, roots.State); err != nil {
		return err
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	defer clear(data)
	return fsutil.SecureAtomicWrite(fs, sharedResetConfigPath(roots), data)
}

func lockSharedResetAuthority(roots userdirs.Roots) (fsutil.ExclusiveLock, error) {
	fs, err := sharedResetFilesystem(roots)
	if err != nil {
		return nil, err
	}
	if err := fsutil.EnsureSecureDirectory(fs, roots.State); err != nil {
		return nil, err
	}
	return fsutil.AcquireExclusiveLock(fs, sharedResetConfigPath(roots)+".lock")
}

func activateSharedResetConfig(ctx context.Context, roots userdirs.Roots) error {
	fs, err := sharedResetFilesystem(roots)
	if err != nil {
		return err
	}
	lock, err := lockSharedResetAuthority(roots)
	if err != nil {
		return err
	}
	defer lock.Close()
	cfg, err := readSharedResetConfig(roots, true)
	if err != nil {
		return err
	}
	if cfg == nil {
		return errors.New("enrol this device in shadow mode first")
	}
	if cfg.Mode == sharedResetActive {
		return nil
	}
	schedule := codex.NewResetAutomationStore(fs, filepath.Join(roots.State, "codex-reset-schedule.json"))
	executor, err := schedule.AcquireExecutor()
	if err != nil {
		return fmt.Errorf("lock local reset executor: %w", err)
	}
	defer executor.Close()
	state, err := schedule.Load()
	if err != nil {
		return err
	}
	if err := verifyPausedLocalSharedResetSchedule(roots, state); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// A partial write leaves the marker present, so there is no fallback to local redemption.
	if err := fsutil.SecureAtomicWrite(fs, sharedResetAuthorityPath(roots), []byte(cfg.authorityMarker())); err != nil {
		return err
	}
	cfg.Mode = sharedResetActive
	return saveSharedResetConfig(roots, *cfg)
}

func verifyPausedLocalSharedResetSchedule(roots userdirs.Roots, state codex.ResetAutomationState) error {
	if state.Enabled {
		return errSharedResetLocalActive
	}
	for _, entry := range state.Entries {
		if entry.Claimed() || entry.LastError == "consume_indeterminate" {
			return errSharedResetPending
		}
	}
	attempts, err := codex.NewResetAttemptStore(fsutil.OSFileSystem{}, roots.Cache)
	if err != nil {
		return err
	}
	// Disallow attempts even when an old credential is no longer enrolled.
	entries, err := attempts.FS.ReadDir(attempts.Dir)
	if err != nil {
		return err
	}
	if len(entries) != 0 {
		return errSharedResetPending
	}
	return nil
}

// A permanently retired instance has no executor authority. Keep a small
// retirement marker so interrupted credential removal does not reopen it.
func leaveSharedResetConfig(ctx context.Context, roots userdirs.Roots, cfg sharedResetConfig, state resetcoord.State) error {
	if !state.Retired || state.Policy.Enabled || state.InstanceID != cfg.InstanceID {
		return errors.New("retire the exact shared coordinator before returning to local resets")
	}
	for _, claim := range state.Claims {
		if claim.State != resetcoord.Completed {
			return errSharedResetPending
		}
	}
	fs, err := sharedResetFilesystem(roots)
	if err != nil {
		return err
	}
	lock, err := lockSharedResetAuthority(roots)
	if err != nil {
		return err
	}
	defer lock.Close()
	current, err := readSharedResetConfigState(roots, false, true)
	if err != nil {
		return err
	}
	if current == nil || *current != cfg {
		return errSharedResetAuthorityUnavailable
	}
	schedule := codex.NewResetAutomationStore(fs, filepath.Join(roots.State, "codex-reset-schedule.json"))
	executor, err := schedule.AcquireExecutor()
	if err != nil {
		return err
	}
	defer executor.Close()
	local, err := schedule.Load()
	if err != nil {
		return err
	}
	if err := verifyPausedLocalSharedResetSchedule(roots, local); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	dir, err := fs.OpenSecureDirectory(roots.State)
	if err != nil {
		return err
	}
	defer dir.Close()
	remove, ok := dir.(fsutil.IdentityBoundRemover)
	if !ok {
		return fsutil.ErrSecureCapabilityUnavailable
	}
	saved, identity, err := fsutil.ReadSecureFileInDirectoryWithIdentity(fs, dir, sharedResetConfigFile, 4096)
	if err != nil {
		return err
	}
	defer clear(saved)
	var verified sharedResetConfig
	if err := json.Unmarshal(saved, &verified); err != nil || verified != cfg {
		return errSharedResetAuthorityUnavailable
	}
	marker := []byte("cq-shared-reset-retired-v1 " + cfg.InstanceID + "\n")
	if err := fsutil.SecureAtomicWriteInDirectory(fs, dir, sharedResetAuthorityFile, marker); err != nil {
		return err
	}
	if err := remove.RemoveChecked(sharedResetConfigFile, identity); err != nil {
		return err
	}
	return dir.Sync()
}

// Merge paused local policy into paused coordinator policy using its current revision.
// Completed/Missed/Skipped rows record outcomes rather than future authority.
func mergeLocalSharedResetPolicy(shared resetcoord.Policy, local codex.ResetAutomationState, ids *resetcoord.IdentityMap, now time.Time) (resetcoord.Policy, error) {
	if shared.Enabled || local.Enabled {
		return shared, errors.New("pause both reset schedules before importing local policy")
	}
	next := shared
	next.AutoEnrol = next.AutoEnrol || local.AutoEnrol
	next.AllowedGrants = slices.Clone(next.AllowedGrants)
	next.Holds = slices.Clone(next.Holds)
	next.Pins = slices.Clone(next.Pins)
	for _, e := range local.Entries {
		if e.Claimed() || e.LastError == "consume_indeterminate" {
			return shared, errSharedResetPending
		}
		if e.State == codex.ResetAutomationCompleted || e.State == codex.ResetAutomationMissed || e.State == codex.ResetAutomationSkipped ||
			e.ExpiresAt != nil && !e.ExpiresAt.After(now) {
			continue
		}
		account, ok := ids.Account(e.AccountKey)
		grant, err := ids.Grant(e.AccountKey, e.CreditID)
		if !ok || err != nil {
			return shared, errors.New("cannot import a local reset entry whose account has no shared identity")
		}
		ref := resetcoord.GrantRef{Account: account, Grant: grant}
		if e.State == codex.ResetAutomationCancelled {
			if !slices.Contains(next.Holds, ref) {
				next.Holds = append(next.Holds, ref)
			}
			continue
		}
		if !slices.Contains(next.AllowedGrants, ref) {
			next.AllowedGrants = append(next.AllowedGrants, ref)
		}
		if !e.Pinned && local.Mode != codex.ResetAutomationFixed {
			continue
		}
		if e.At == nil {
			continue
		}
		candidate := resetcoord.Pin{GrantRef: ref, At: e.At.Unix()}
		idx := slices.IndexFunc(next.Pins, func(pin resetcoord.Pin) bool { return pin.GrantRef == candidate.GrantRef })
		if idx < 0 {
			next.Pins = append(next.Pins, candidate)
		} else if next.Pins[idx] != candidate {
			return shared, errors.New("local and shared schedules pin the same grant at different times")
		}
	}
	return next, nil
}
