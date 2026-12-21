package codex

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/jacobcxdev/cq/internal/auth"
	"github.com/jacobcxdev/cq/internal/credentials"
	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/httputil"
)

type RefreshExchange func(context.Context, string) (*auth.CodexTokenResponse, error)

type RefreshResult struct {
	Ref      CandidateRef
	Revision Revision
	Material CredentialMaterial
}

// CredentialReferenceRefresher refreshes credentials without exposing material
// outside the credential authority boundary.
type CredentialReferenceRefresher interface {
	RefreshReference(context.Context, CandidateRef, Revision) (CandidateRef, Revision, error)
}

var (
	ErrRefreshUnavailable          = errors.New("Codex managed refresh unavailable")
	ErrRefreshIneligible           = errors.New("Codex credential lineage is not refresh eligible")
	ErrRefreshOutcomeIndeterminate = errors.New("Codex refresh outcome indeterminate")
)

type RefreshPersistenceError struct{ Err error }

func (e *RefreshPersistenceError) Error() string {
	return fmt.Sprintf("persist refreshed Codex credential: %v", e.Err)
}
func (e *RefreshPersistenceError) Unwrap() error { return e.Err }

type refreshFlight struct {
	done    chan struct{}
	result  RefreshResult
	err     error
	waiters int
}

type retainedRefresh struct {
	issuedAt             time.Time
	ref                  CandidateRef
	operationID          string
	selection            RefreshMutationSelection
	commitDigest         string
	material             CredentialMaterial
	materialReady        bool
	materialCommitted    bool
	attemptPersisted     bool
	attemptIndeterminate bool
	resultPersisted      bool
	expiresIn            int64
	resultErr            error
}

func RefreshEligible(record ManagedRecord) bool {
	return record.Metadata.Version == 1 &&
		record.Metadata.Provenance == ProvenanceCQOAuth &&
		record.Metadata.RefreshOwnership == RefreshCQOwnedNeverExported &&
		record.Metadata.OperationState == OperationReady &&
		record.Metadata.OperationID == "" &&
		!record.RefreshSuspended &&
		record.Credential.RefreshToken != ""
}

// CredentialAuthorityOpener is called exclusively by the elected endpoint
// owner, before serving RPCs. Clients never open a second journal.
type CredentialAuthorityOpener func(context.Context, CredentialOwnerCapability, fsutil.DurableFileSystem, string) (CredentialAuthorityCapabilities, func() error, error)

// RefreshOwnerInitializer binds the journal and refresh authority to a newly elected owner.
func RefreshOwnerInitializer(open CredentialAuthorityOpener) CredentialOwnerInitializer {
	return func(ctx context.Context, c *CredentialCoordinator, owner CredentialOwnerCapability) error {
		if err := initialiseCredentialOwner(ctx, c, owner); err != nil {
			return err
		}
		if open == nil {
			return nil
		}
		// Local journal failure must block rotation without taking healthy sessions offline.
		caps, release, err := open(ctx, owner, c.Store.FS, c.StateDir)
		if err != nil {
			c.refreshAuthorityErr = err
			return ctx.Err()
		}
		defer clear(caps.RootKey)
		if err := c.bindRefreshAuthority(caps); err != nil {
			c.refreshAuthorityErr = errors.Join(err, release())
			return nil
		}
		closeStores := c.closeRefresh
		c.closeRefresh = func() error { return errors.Join(closeStores(), release()) }
		c.refreshAuthorityErr = c.finishInterruptedRefresh(ctx)
		return nil
	}
}

func newRefreshCoordinator(fs fsutil.DurableFileSystem, client httputil.Doer) (*CredentialCoordinator, string, error) {
	if client == nil {
		return nil, "", errors.New("Codex refresh HTTP client unavailable")
	}
	return newDefaultCredentialCoordinator(fs, func(ctx context.Context, refreshToken string) (*auth.CodexTokenResponse, error) {
		return auth.RefreshCodexToken(ctx, client, refreshToken)
	})
}

func OpenDefaultCredentialRefreshControl(ctx context.Context, fs fsutil.DurableFileSystem, client httputil.Doer, authority CredentialAuthorityOpener) (*CredentialControl, error) {
	c, path, err := newRefreshCoordinator(fs, client)
	if err != nil {
		return nil, err
	}
	return OpenCredentialControlPrepared(ctx, path, c, RefreshOwnerInitializer(authority))
}

// OpenDefaultRecoveringCredentialRefreshControl is reserved for supervised
// owner startup that may replace an exactly proved stale endpoint.
func OpenDefaultRecoveringCredentialRefreshControl(ctx context.Context, fs fsutil.DurableFileSystem, client httputil.Doer, authority CredentialAuthorityOpener) (*CredentialControl, error) {
	c, path, err := newRefreshCoordinator(fs, client)
	if err != nil {
		return nil, err
	}
	return OpenRecoveringCredentialControlPrepared(ctx, path, c, RefreshOwnerInitializer(authority))
}

// OpenDefaultRecoveringCredentialRefreshControlWithLegacyMaintenanceVerifier
// is the supervised proxy-owner opener with explicit online-finalise runtime
// verification. Automatic refresh and ordinary credential paths never invoke
// the verifier.
func OpenDefaultRecoveringCredentialRefreshControlWithLegacyMaintenanceVerifier(ctx context.Context, fs fsutil.DurableFileSystem, client httputil.Doer, verifier LegacyMaintenanceFinaliseVerifier, authority CredentialAuthorityOpener) (*CredentialControl, error) {
	c, path, err := newRefreshCoordinator(fs, client)
	if err != nil {
		return nil, err
	}
	return OpenRecoveringCredentialControlPreparedWithLegacyMaintenanceVerifier(ctx, path, c, RefreshOwnerInitializer(authority), verifier)
}

// OpenDefaultRecoveringCredentialRefreshControlWithLegacyMaintenanceVerifierAndRecoveryRecorder
// forwards the privacy-safe exact-recovery gate through the refresh-control
// facade used by supervised proxy startup.
func OpenDefaultRecoveringCredentialRefreshControlWithLegacyMaintenanceVerifierAndRecoveryRecorder(ctx context.Context, fs fsutil.DurableFileSystem, client httputil.Doer, verifier LegacyMaintenanceFinaliseVerifier, recorder CredentialEndpointRecoveryRecorder, authority CredentialAuthorityOpener) (*CredentialControl, error) {
	c, path, err := newRefreshCoordinator(fs, client)
	if err != nil {
		return nil, err
	}
	return OpenRecoveringCredentialControlPreparedWithLegacyMaintenanceVerifierAndRecoveryRecorder(ctx, path, c, RefreshOwnerInitializer(authority), verifier, recorder)
}

func (c *CredentialCoordinator) Refresh(ctx context.Context, ref CandidateRef, expected Revision) (RefreshResult, error) {
	key := string(ref.CandidateID) + ":" + string(expected)
	c.refreshMu.Lock()
	if c.refreshFlights == nil {
		c.refreshFlights = make(map[string]*refreshFlight)
	}
	if existing := c.refreshFlights[key]; existing != nil {
		existing.waiters++
		c.refreshMu.Unlock()
		select {
		case <-ctx.Done():
			return RefreshResult{}, ctx.Err()
		case <-existing.done:
			return existing.result, existing.err
		}
	}
	flight := &refreshFlight{done: make(chan struct{})}
	c.refreshFlights[key] = flight
	c.refreshMu.Unlock()
	defer func() {
		close(flight.done)
		c.refreshMu.Lock()
		delete(c.refreshFlights, key)
		c.refreshMu.Unlock()
	}()

	flight.result, flight.err = c.refreshOnce(ctx, ref, expected)
	return flight.result, flight.err
}

func (c *CredentialCoordinator) refreshOnce(ctx context.Context, ref CandidateRef, expected Revision) (RefreshResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.finishPendingRemovalLocked(ctx); err != nil {
		return RefreshResult{}, err
	}
	record, err := c.loadRef(ref)
	if err != nil {
		return RefreshResult{}, err
	}
	if record.Metadata.Revision != expected {
		return RefreshResult{}, ErrStaleRevision
	}
	if c.refreshAuthorityErr != nil {
		return RefreshResult{}, ErrCredentialAuthorityUnavailable
	}
	if result, ok, err := c.retryRetainedLocked(ctx, record); ok || err != nil {
		return result, err
	}
	if changed, err := c.suspendSharedRefreshLocked(&record); err != nil {
		return RefreshResult{}, err
	} else if changed {
		return RefreshResult{}, ErrRefreshIneligible
	}
	if !RefreshEligible(record) {
		return RefreshResult{}, ErrRefreshIneligible
	}
	if c.RefreshExchange == nil {
		return RefreshResult{}, ErrRefreshUnavailable
	}

	operationID, err := c.Store.randomID("refresh")
	if err != nil {
		return RefreshResult{}, err
	}
	if c.RefreshMutations == nil || c.CredentialOwner == nil {
		return RefreshResult{}, errors.New("Codex refresh mutation authority unavailable")
	}
	// A failed write for a different account may still own the single journal.
	if err := c.finishInterruptedRefresh(ctx); err != nil {
		return RefreshResult{}, err
	}
	if mutation, ok := c.RefreshMutations.(*RefreshMutationStore); ok {
		if owner, ok := c.CredentialOwner.(*CredentialOwnerStore); ok {
			if err := pruneCompletedRefresh(mutation, owner); err != nil {
				return RefreshResult{}, err
			}
		}
	}
	selection, err := c.RefreshMutations.SelectRefreshMutation(operationID, ref, expected, fullRefreshMutationCapacity())
	if err != nil {
		return RefreshResult{}, err
	}
	c.retainRefresh(record.Metadata.CandidateID, retainedRefresh{ref: ref, operationID: operationID, selection: selection})
	result, _, err := c.retryRetainedLocked(ctx, record)
	return result, err
}

func (c *CredentialCoordinator) completeRefreshMutation(operationID, commitDigest string) error {
	receiptDigest, err := c.CredentialOwner.PublishReceipt(operationID, commitDigest)
	if err != nil {
		return err
	}
	_, err = c.RefreshMutations.CompleteRefreshMutation(operationID, receiptDigest)
	return err
}

func (c *CredentialCoordinator) retryRetainedLocked(ctx context.Context, record ManagedRecord) (RefreshResult, bool, error) {
	c.refreshMu.Lock()
	retained, ok := c.refreshRetained[record.Metadata.CandidateID]
	c.refreshMu.Unlock()
	if !ok {
		return RefreshResult{}, false, nil
	}
	if record.Metadata.OperationState != OperationRefreshing && record.Metadata.OperationState != OperationRotationUncertain && record.Metadata.OperationState != OperationReady {
		return RefreshResult{}, true, ErrRefreshIneligible
	}
	if retained.materialReady && !retained.materialCommitted && record.Metadata.OperationState == OperationReady && record.Metadata.OperationID == "" && record.Credential == retained.material {
		retained.materialCommitted = true
	}
	state := credentials.Rotation[CredentialMaterial]{Material: retained.material, MaterialReady: retained.materialReady, MaterialCommitted: retained.materialCommitted, AttemptPersisted: retained.attemptPersisted, AttemptIndeterminate: retained.attemptIndeterminate, ResultPersisted: retained.resultPersisted, ExpiresIn: retained.expiresIn, ResultErr: retained.resultErr}
	update := func(state credentials.Rotation[CredentialMaterial]) {
		retained.material, retained.materialReady, retained.materialCommitted = state.Material, state.MaterialReady, state.MaterialCommitted
		retained.attemptPersisted, retained.attemptIndeterminate, retained.resultPersisted = state.AttemptPersisted, state.AttemptIndeterminate, state.ResultPersisted
		retained.expiresIn, retained.resultErr = state.ExpiresIn, state.ResultErr
		c.retainRefresh(record.Metadata.CandidateID, retained)
	}
	completed := false
	err := credentials.Rotate(ctx, &state, credentials.Hooks[CredentialMaterial]{
		Prepare: func() error {
			if retained.commitDigest == "" {
				digest, err := c.CredentialOwner.PublishCommit(retained.operationID, retained.selection.ReservationDigest, retained.selection.CapacityLeaseDigest)
				if err != nil {
					return err
				}
				retained.commitDigest = digest
				c.retainRefresh(record.Metadata.CandidateID, retained)
			}
			if !state.AttemptIndeterminate && state.ResultErr == nil && !state.MaterialReady && record.Metadata.OperationState == OperationReady {
				record.Metadata.OperationState = OperationRefreshing
				record.Metadata.OperationID = retained.operationID
				if err := c.Store.Commit(&record, record.Metadata.Revision); err != nil {
					return &RefreshPersistenceError{Err: err}
				}
			}
			return nil
		},
		PersistAttempt: func() error {
			if err := c.persistRefreshAttempt(retained); err != nil {
				return &RefreshPersistenceError{Err: err}
			}
			return nil
		},
		Exchange: func(ctx context.Context) (CredentialMaterial, int64, error) {
			tokens, err := c.RefreshExchange(ctx, record.Credential.RefreshToken)
			if err != nil {
				return CredentialMaterial{}, 0, err
			}
			if tokens == nil || tokens.AccessToken == "" {
				return CredentialMaterial{}, 0, errors.New("Codex refresh returned empty access token")
			}
			now := time.Now
			if c.Now != nil {
				now = c.Now
			}
			retained.issuedAt = now().UTC()
			material := record.Credential
			material.AccessToken = tokens.AccessToken
			if tokens.RefreshToken != "" {
				material.RefreshToken = tokens.RefreshToken
			}
			if tokens.IDToken != "" {
				material.IDToken = tokens.IDToken
			}
			return material, tokens.ExpiresIn, nil
		},
		Changed: update,
		PersistResult: func(state credentials.Rotation[CredentialMaterial]) error {
			update(state)
			if err := c.persistRefreshResult(retained); err != nil {
				return &RefreshPersistenceError{Err: err}
			}
			return nil
		},
		Commit: func(state credentials.Rotation[CredentialMaterial]) error {
			record.Metadata.OperationState = OperationReady
			record.Metadata.OperationID = ""
			if state.ResultErr != nil {
				if !isDefinitiveRefreshError(state.ResultErr) {
					record.Metadata.OperationState = OperationRotationUncertain
					record.Metadata.OperationID = retained.operationID
				}
			} else {
				record.Credential = state.Material
				// Recovery must not extend the token lifetime by the downtime.
				record.Document["last_refresh"] = retained.issuedAt.Format(time.RFC3339Nano)
				record.setAccessExpiry(retained.issuedAt, state.ExpiresIn)
			}
			if err := c.Store.Commit(&record, record.Metadata.Revision); err != nil {
				if state.ResultErr == nil {
					c.restoreRotationUncertain(&record, retained.operationID)
				}
				return &RefreshPersistenceError{Err: err}
			}
			return nil
		},
		Complete: func() error {
			if err := c.completeRefreshMutation(retained.operationID, retained.commitDigest); err != nil {
				return &RefreshPersistenceError{Err: err}
			}
			completed = true
			return nil
		},
	})
	if errors.Is(err, credentials.ErrOutcomeIndeterminate) {
		err = ErrRefreshOutcomeIndeterminate
	}
	if completed {
		c.clearRetained(record.Metadata.CandidateID)
	}
	if err != nil {
		return RefreshResult{}, true, err
	}
	return RefreshResult{Ref: recordRef(record), Revision: record.Metadata.Revision, Material: record.Credential}, true, nil
}

func (c *CredentialCoordinator) persistRefreshAttempt(retained retainedRefresh) error {
	recorder, ok := c.CredentialOwner.(CredentialOwnerRecoveryRecorder)
	if !ok {
		return nil
	}
	return recorder.PublishRefreshAttempt(retained.operationID, retained.commitDigest)
}

func (c *CredentialCoordinator) persistRefreshResult(retained retainedRefresh) error {
	if retained.resultPersisted {
		return nil
	}
	recorder, ok := c.CredentialOwner.(CredentialOwnerRecoveryRecorder)
	if !ok {
		return nil
	}
	result := CredentialOwnerRefreshResult{Material: retained.material, IssuedAt: retained.issuedAt, ExpiresIn: retained.expiresIn}
	if retained.resultErr != nil {
		result.Error = retained.resultErr.Error()
		result.Definitive = isDefinitiveRefreshError(retained.resultErr)
	}
	return recorder.PublishRefreshResult(retained.operationID, retained.commitDigest, result)
}

func (c *CredentialCoordinator) retainRefresh(candidateID CandidateID, retained retainedRefresh) {
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()
	if c.refreshRetained == nil {
		c.refreshRetained = make(map[CandidateID]retainedRefresh)
	}
	c.refreshRetained[candidateID] = retained
}

func (c *CredentialCoordinator) clearRetained(candidateID CandidateID) {
	c.refreshMu.Lock()
	delete(c.refreshRetained, candidateID)
	c.refreshMu.Unlock()
}

func (c *CredentialCoordinator) suspendSharedRefreshLocked(record *ManagedRecord) (bool, error) {
	data, err := c.Store.FS.ReadFile(filepath.Join(c.Store.Home, ".codex", "auth.json"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	active, ok := parseAccountData(data, "")
	if !ok || active.RefreshToken == "" || active.RefreshToken != record.Credential.RefreshToken {
		return false, nil
	}
	if record.Metadata.RefreshOwnership == RefreshExportedToSystem {
		return false, nil
	}
	expected := record.Metadata.Revision
	record.Metadata.RefreshOwnership = RefreshExportedToSystem
	if err := c.Store.Commit(record, expected); err != nil {
		return false, err
	}
	return true, nil
}

func (c *CredentialCoordinator) restoreRotationUncertain(record *ManagedRecord, operationID string) {
	current, err := c.Store.Load(record.Path)
	if err != nil {
		return
	}
	if current.Metadata.OperationState == OperationRotationUncertain && current.Metadata.OperationID != "" {
		return
	}
	expected := current.Metadata.Revision
	current.Metadata.OperationState = OperationRotationUncertain
	if current.Metadata.OperationID == "" {
		current.Metadata.OperationID = operationID
	}
	_ = c.Store.Commit(&current, expected)
}

type definitiveRefreshError interface{ RefreshDefinitive() bool }

func isDefinitiveRefreshError(err error) bool {
	var definitive definitiveRefreshError
	return errors.As(err, &definitive) && definitive.RefreshDefinitive()
}

// recoverRefreshOnList lets the next scheduled inventory repair a transient
// storage failure even when no other login needs renewing. Never wait for an
// in-flight exchange or hide healthy accounts if storage is still unavailable.
func (c *CredentialCoordinator) recoverRefreshOnList(ctx context.Context) {
	if !c.mu.TryLock() {
		return
	}
	defer c.mu.Unlock()
	if c.refreshAuthorityErr != nil || len(c.refreshRetained) == 0 {
		return
	}
	if _, removing, err := c.Journal.Load(); err != nil || removing {
		return
	}
	_ = c.finishInterruptedRefresh(ctx)
}

// finishInterruptedRefresh runs at startup or under the coordinator lock.
// Inventory omits busy records, so waiting for a caller to retry one would
// strand the journal and prevent unrelated accounts from renewing.
func (c *CredentialCoordinator) finishInterruptedRefresh(ctx context.Context) error {
	for _, pending := range c.refreshRetained {
		record, err := c.loadRef(pending.ref)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		meta := record.Metadata
		// A manual login, removal, or already committed rotation wins.
		if err == nil && meta.Version == 1 && meta.Provenance == ProvenanceCQOAuth && meta.RefreshOwnership == RefreshCQOwnedNeverExported &&
			meta.OperationID == pending.operationID && (meta.OperationState == OperationRefreshing || meta.OperationState == OperationRotationUncertain) {
			// A live owner can still hold the reply in memory after a failed
			// write. On restart only a durable reply has a known outcome.
			if pending.resultPersisted || pending.materialReady || pending.resultErr != nil {
				if !pending.materialReady && pending.resultErr == nil {
					return ErrRefreshOutcomeIndeterminate
				}
				_, _, err := c.retryRetainedLocked(ctx, record)
				if _, stillPending := c.refreshRetained[meta.CandidateID]; stillPending {
					return err
				}
				continue
			}
			if pending.attemptIndeterminate {
				record.Metadata.OperationState = OperationRotationUncertain
			} else {
				record.Metadata.OperationState = OperationReady
				record.Metadata.OperationID = ""
			}
			if err := c.Store.Commit(&record, meta.Revision); err != nil {
				return err
			}
		}
		if pending.commitDigest == "" {
			pending.commitDigest, err = c.CredentialOwner.PublishCommit(pending.operationID, pending.selection.ReservationDigest, pending.selection.CapacityLeaseDigest)
			if err != nil {
				return err
			}
		}
		if err := c.completeRefreshMutation(pending.operationID, pending.commitDigest); err != nil {
			return err
		}
		c.clearRetained(pending.ref.CandidateID)
	}
	return nil
}
