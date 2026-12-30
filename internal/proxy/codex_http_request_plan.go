package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	codex "github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/quota"
)

// CodexHTTPRequestRouteSnapshotter supplies all durable route state in one
// context-aware read. Implementations must return detached data.
type CodexHTTPRequestRouteSnapshotter interface {
	LoadRouteSnapshot(context.Context, LeaseKey, []codex.AccountKey, CodexLeaseAuthorityPolicy) (CodexLeaseRouteSnapshot, error)
}

// CodexHTTPRequestPlanRuntime is the one durable mutation performed by the
// factory after every other fallible preparation step has completed.
type CodexHTTPRequestPlanRuntime interface {
	BeginRequestContext(context.Context, CodexLeaseRequestPlan) (*CodexLeaseRequestHandle, error)
}

type codexHTTPRequestPlanRuntimeWaiter interface {
	AcquireRequestPlanningContext(context.Context, LeaseKey, []codex.AccountKey, CodexLeaseAuthorityPolicy) (func(), error)
}

type codexHTTPRequestPlanRuntimeIngressWaiter interface {
	observeRequestIngressContinuityContext(context.Context, LeaseKey, CodexLeaseAuthorityPolicy, CodexLeaseRequestEvidence) (*codexLeaseIngressContinuityBinding, error)
	acquireRequestPlanningWithContinuityContext(context.Context, LeaseKey, []codex.AccountKey, CodexLeaseAuthorityPolicy, CodexLeaseRequestEvidence, *codexLeaseIngressContinuityBinding) (*codexLeaseIngressContinuityClaim, func(), error)
}

type codexWebSocketPrewarmRuntime interface {
	adoptWebSocketPrewarmContext(context.Context, []codex.AccountKey, CodexPrewarmAdoptionRequest) (*CodexLeaseRequestHandle, error)
}

// CodexHTTPRequestPlanInput contains caller-owned native request bytes and the
// only credential revision affinity available outside durable route state.
type CodexHTTPRequestPlanInput struct {
	Encoded          []byte
	Headers          http.Header
	AcceptedRevision codex.Revision
	ExpectedBound    *CodexLeaseBoundExpectation

	retainedPlanning *codexHTTPRequestPlanningGuard
}

// CodexRetainedHTTPRequestClaim transfers one exact retained binding and its
// lane-planning ownership to the matching request build.
type CodexRetainedHTTPRequestClaim struct {
	ExpectedBound CodexLeaseBoundExpectation

	planning *codexHTTPRequestPlanningGuard
}

func (claim *CodexRetainedHTTPRequestClaim) release() {
	if claim != nil && claim.planning != nil {
		claim.planning.release()
	}
}

type codexHTTPRequestPlanningGuard struct {
	mu       sync.Mutex
	owner    *CodexHTTPRequestPlanFactory
	key      LeaseKey
	ingress  *codexLeaseIngressContinuityClaim
	releasef func()
	consumed bool
	released bool
}

func newCodexHTTPRequestPlanningGuard(factory *CodexHTTPRequestPlanFactory, key LeaseKey, ingress *codexLeaseIngressContinuityClaim, release func()) *codexHTTPRequestPlanningGuard {
	return &codexHTTPRequestPlanningGuard{owner: factory, key: key, ingress: ingress, releasef: release}
}

func (guard *codexHTTPRequestPlanningGuard) consume(factory *CodexHTTPRequestPlanFactory, key LeaseKey) (func(), *codexLeaseIngressContinuityClaim, error) {
	if guard == nil {
		return nil, nil, ErrCodexLeaseAuthorityMismatch
	}
	guard.mu.Lock()
	defer guard.mu.Unlock()
	if guard.released || guard.consumed || guard.owner != factory || guard.key != key {
		return nil, nil, ErrCodexLeaseAuthorityMismatch
	}
	guard.consumed = true
	return guard.release, guard.ingress, nil
}

func (guard *codexHTTPRequestPlanningGuard) release() {
	if guard == nil {
		return
	}
	guard.mu.Lock()
	if guard.released {
		guard.mu.Unlock()
		return
	}
	guard.released = true
	release := guard.releasef
	guard.releasef = nil
	guard.mu.Unlock()
	if release != nil {
		release()
	}
}

// ProbeRetained performs the non-mutating half of retained routing. A claimed
// result owns the exact lane-planning guard until Build consumes or releases it.
func (factory *CodexHTTPRequestPlanFactory) ProbeRetained(ctx context.Context, input CodexHTTPRequestPlanInput) (*CodexRetainedHTTPRequestClaim, bool, error) {
	if factory == nil || factory.Inventory == nil || factory.Routes == nil {
		return nil, true, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanUnavailable, nil)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	inspection, err := factory.inspect(ctx, input.Encoded, input.Headers)
	if err != nil {
		return nil, false, nil
	}
	defer inspection.Release()
	protocol, err := inspection.Protocol()
	if err != nil || !protocol.Metadata.Found || !protocol.Metadata.Strong {
		return nil, false, nil
	}
	key := NewCodexLeaseKey(protocol.Metadata.Metadata)
	evidence := codexLeaseRequestEvidenceFromProtocol(protocol)
	ingressObservation, err := factory.observeRequestIngressContinuity(ctx, key, evidence)
	if err != nil {
		return nil, true, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanBegin, err)
	}
	inventory, err := factory.Inventory.List(ctx)
	if err != nil {
		return nil, true, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanInventory, err)
	}
	accounts := codexHTTPRequestPlanAccountKeys(inventory)
	releasePlanning, ingressContinuity, err := factory.acquireRequestPlanningWithEvidence(ctx, key, accounts, evidence, ingressObservation)
	if err != nil {
		return nil, true, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanBegin, err)
	}
	planning := newCodexHTTPRequestPlanningGuard(factory, key, ingressContinuity, releasePlanning)
	transferred := false
	defer func() {
		if !transferred {
			planning.release()
		}
	}()
	snapshot, err := factory.Routes.LoadRouteSnapshot(ctx, key, accounts, factory.Authority)
	if err != nil || snapshot.JournalGeneration == 0 {
		return nil, true, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanRouteSnapshot, err)
	}
	switch snapshot.Classification {
	case CodexRestoredLaneHistorical:
		if snapshot.HistoricalAuthoritative && !snapshot.RestartableFailedHead {
			return nil, true, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanRouteSnapshot, ErrCodexStaleTurn)
		}
	case CodexRestoredLaneCurrent:
		if snapshot.BoundIdentity.Authoritative && containsCodexLeaseEpoch(factory.Authority.RetainedAuthoritativeEpochs, snapshot.BoundIdentity.ModeEpoch) && snapshot.BoundAccountKey != "" && snapshot.BoundRecordGeneration != 0 {
			transferred = true
			return &CodexRetainedHTTPRequestClaim{
				ExpectedBound: CodexLeaseBoundExpectation{
					Identity:         snapshot.BoundIdentity,
					AccountKey:       snapshot.BoundAccountKey,
					RecordGeneration: snapshot.BoundRecordGeneration,
				},
				planning: planning,
			}, true, nil
		}
	}
	return nil, false, nil
}

// CodexPreparedHTTPRequest transfers one frozen replay request and its durable
// prepared lifecycle handle to the request session.
type CodexPreparedHTTPRequest struct {
	Dispatch  CodexFrozenDispatchPlan
	Frozen    *CodexFrozenRequest
	Lifecycle CodexHTTPRequestLifecycle

	leaseHandle            *CodexLeaseRequestHandle
	receipt                *codexTurnReceiptHandle
	portableQuotaRetry     bool
	temporarilyUnavailable []codex.AccountKey
}

// Refresh stale reserve evidence outside the planning gate. The refresher
// shares the service's in-flight and Retry-After limits. A failed read leaves
// normal admission checks in force on the new plan.
func (p CodexPreparedHTTPRequest) refreshStaleReserve(ctx context.Context, planner CodexNativeHTTPRequestPlanner) {
	factory, _ := planner.(*CodexHTTPRequestPlanFactory)
	if factory == nil || factory.Capacity == nil {
		return
	}
	reserve := factory.Capacity.Reserve
	if reserve == nil || reserve.Refresher == nil {
		return
	}
	status := reserve.Status()
	if status.Blocked && status.Reason == "usage_stale" && containsCodexHTTPRequestAccountKey(p.temporarilyUnavailable, status.AccountKey) {
		reserve.Refresher.Refresh(ctx, []codex.AccountKey{status.AccountKey})
	}
}

// CodexHTTPRequestPlanErrorCode classifies preparation failures without
// exposing request, identity, credential, header, or dependency error text.
type CodexHTTPRequestPlanErrorCode string

const (
	CodexHTTPRequestPlanUnavailable   CodexHTTPRequestPlanErrorCode = "unavailable"
	CodexHTTPRequestPlanInspect       CodexHTTPRequestPlanErrorCode = "inspect"
	CodexHTTPRequestPlanInventory     CodexHTTPRequestPlanErrorCode = "inventory"
	CodexHTTPRequestPlanRouteSnapshot CodexHTTPRequestPlanErrorCode = "route_snapshot"
	CodexHTTPRequestPlanDispatch      CodexHTTPRequestPlanErrorCode = "dispatch_plan"
	CodexHTTPRequestPlanFreeze        CodexHTTPRequestPlanErrorCode = "freeze"
	CodexHTTPRequestPlanBegin         CodexHTTPRequestPlanErrorCode = "begin_request"
)

// CodexRequestFailureReason is a credential-free reason suitable for route
// diagnostics and stderr. Unknown dependency text is never retained.
type CodexRequestFailureReason string

const (
	CodexRequestFailureUnknown                        CodexRequestFailureReason = "unknown"
	CodexRequestFailureContextCanceled                CodexRequestFailureReason = "context_canceled"
	CodexRequestFailureDeadlineExceeded               CodexRequestFailureReason = "deadline_exceeded"
	CodexRequestFailureFrozenRequestReleased          CodexRequestFailureReason = "frozen_request_released"
	CodexRequestFailureLeaseWriterUnavailable         CodexRequestFailureReason = "lease_writer_unavailable"
	CodexRequestFailureLeaseTrustLost                 CodexRequestFailureReason = "lease_trust_lost"
	CodexRequestFailureLegacyQuarantine               CodexRequestFailureReason = "legacy_quarantine"
	CodexRequestFailureStaleTurn                      CodexRequestFailureReason = "stale_turn"
	CodexRequestFailureConcurrentTurn                 CodexRequestFailureReason = "concurrent_turn"
	CodexRequestFailureContinuity                     CodexRequestFailureReason = "continuity"
	CodexRequestFailureLeaseAuthorityMismatch         CodexRequestFailureReason = "lease_authority_mismatch"
	CodexRequestFailureLeaseInvalidMutation           CodexRequestFailureReason = "lease_invalid_mutation"
	CodexRequestFailureCredentialAuthorityUnavailable CodexRequestFailureReason = "credential_authority_unavailable"
	CodexRequestFailureSessionPolicyUnavailable       CodexRequestFailureReason = "session_policy_unavailable"
	CodexRequestFailureSessionPolicyContinuity        CodexRequestFailureReason = "session_policy_continuity"
	CodexRequestFailureCapabilityRouteUnavailable     CodexRequestFailureReason = "capability_route_unavailable"
	CodexRequestFailureDispatchPermitInvalid          CodexRequestFailureReason = "dispatch_permit_invalid"
	CodexRequestFailureDispatchPermitReplayed         CodexRequestFailureReason = "dispatch_permit_replayed"
)

type CodexHTTPRequestPlanFailure struct {
	Stage  CodexHTTPRequestPlanErrorCode
	Reason CodexRequestFailureReason
}

// CodexHTTPRequestPlanError deliberately retains only safe sentinel identity.
type CodexHTTPRequestPlanError struct {
	Code     CodexHTTPRequestPlanErrorCode
	Reason   CodexRequestFailureReason
	identity error
}

func (err *CodexHTTPRequestPlanError) Error() string {
	if err == nil {
		return "Codex HTTP request preparation failed"
	}
	return "Codex HTTP request preparation failed: " + string(err.Code)
}

func (err *CodexHTTPRequestPlanError) Is(target error) bool {
	return err != nil && err.identity != nil && target == err.identity
}

func newCodexHTTPRequestPlanError(code CodexHTTPRequestPlanErrorCode, cause error) error {
	var capacityErr *CachedUsageLimitError
	if errors.As(cause, &capacityErr) {
		return capacityErr
	}

	return &CodexHTTPRequestPlanError{
		Code:     code,
		Reason:   codexRequestFailureReason(cause),
		identity: codexHTTPRequestPlanSafeIdentity(cause),
	}
}

func codexRequestFailureReason(cause error) CodexRequestFailureReason {
	var continuityErr *codexContinuityError
	if errors.As(cause, &continuityErr) {
		return safeCodexRequestFailureReason(CodexRequestFailureReason(continuityErr.reason))
	}
	switch {
	case errors.Is(cause, context.Canceled):
		return CodexRequestFailureContextCanceled
	case errors.Is(cause, context.DeadlineExceeded):
		return CodexRequestFailureDeadlineExceeded
	case errors.Is(cause, ErrCodexFrozenRequestReleased):
		return CodexRequestFailureFrozenRequestReleased
	case errors.Is(cause, ErrCodexLeaseWriterUnavailable):
		return CodexRequestFailureLeaseWriterUnavailable
	case errors.Is(cause, ErrCodexLeaseTrustLost):
		return CodexRequestFailureLeaseTrustLost
	case errors.Is(cause, ErrCodexLegacyQuarantine):
		return CodexRequestFailureLegacyQuarantine
	case errors.Is(cause, ErrCodexStaleTurn):
		return CodexRequestFailureStaleTurn
	case errors.Is(cause, ErrCodexConcurrentTurn):
		return CodexRequestFailureConcurrentTurn
	case errors.Is(cause, ErrCodexContinuity):
		return CodexRequestFailureContinuity
	case errors.Is(cause, ErrCodexLeaseAuthorityMismatch):
		return CodexRequestFailureLeaseAuthorityMismatch
	case errors.Is(cause, ErrCodexLeaseInvalidMutation):
		return CodexRequestFailureLeaseInvalidMutation
	case errors.Is(cause, codex.ErrCredentialAuthorityUnavailable):
		return CodexRequestFailureCredentialAuthorityUnavailable
	case errors.Is(cause, ErrSessionPolicyUnavailable):
		return CodexRequestFailureSessionPolicyUnavailable
	case errors.Is(cause, ErrSessionPolicyContinuity):
		return CodexRequestFailureSessionPolicyContinuity
	case errors.Is(cause, ErrCapabilityRouteUnavailable):
		return CodexRequestFailureCapabilityRouteUnavailable
	case errors.Is(cause, ErrCallerDispatchPermitInvalid):
		return CodexRequestFailureDispatchPermitInvalid
	case errors.Is(cause, ErrCallerDispatchPermitReplayed):
		return CodexRequestFailureDispatchPermitReplayed
	}
	var routeErr *CodexRoutePolicyError
	if errors.As(cause, &routeErr) {
		return safeCodexRequestFailureReason(CodexRequestFailureReason(routeErr.Status))
	}
	return CodexRequestFailureUnknown
}

func safeCodexRequestFailureReason(reason CodexRequestFailureReason) CodexRequestFailureReason {
	switch reason {
	case CodexRequestFailureUnknown,
		CodexRequestFailureContextCanceled,
		CodexRequestFailureDeadlineExceeded,
		CodexRequestFailureFrozenRequestReleased,
		CodexRequestFailureLeaseWriterUnavailable,
		CodexRequestFailureLeaseTrustLost,
		CodexRequestFailureLegacyQuarantine,
		CodexRequestFailureStaleTurn,
		CodexRequestFailureConcurrentTurn,
		CodexRequestFailureContinuity,
		CodexRequestFailureLeaseAuthorityMismatch,
		CodexRequestFailureLeaseInvalidMutation,
		CodexRequestFailureCredentialAuthorityUnavailable,
		CodexRequestFailureSessionPolicyUnavailable,
		CodexRequestFailureSessionPolicyContinuity,
		CodexRequestFailureCapabilityRouteUnavailable,
		CodexRequestFailureDispatchPermitInvalid,
		CodexRequestFailureDispatchPermitReplayed,
		CodexRequestFailureReason(codexContinuityUnexpectedTurnState),
		CodexRequestFailureReason(codexContinuityTurnStatePresenceMismatch),
		CodexRequestFailureReason(codexContinuityTurnStateMismatch),
		CodexRequestFailureReason(codexContinuityPreviousResponseMismatch),
		CodexRequestFailureReason(codexContinuityEncryptedAffinityMissing),
		CodexRequestFailureReason(codexContinuityAccountAffinityMismatch),
		CodexRequestFailureReason(CodexRoutePlanDefaultMissing),
		CodexRequestFailureReason(CodexRoutePlanDefaultUnresolved),
		CodexRequestFailureReason(CodexRoutePlanDefaultIncompatible),
		CodexRequestFailureReason(CodexRoutePlanDefaultUnroutable),
		CodexRequestFailureReason(CodexRoutePlanBoundUnresolved),
		CodexRequestFailureReason(CodexRoutePlanBoundIncompatible),
		CodexRequestFailureReason(CodexRoutePlanBoundUnroutable),
		CodexRequestFailureReason(CodexRoutePlanAffinityUnresolved),
		CodexRequestFailureReason(CodexRoutePlanAffinityIncompatible),
		CodexRequestFailureReason(CodexRoutePlanAffinityUnroutable),
		CodexRequestFailureReason(CodexRoutePlanCanceled),
		CodexRequestFailureReason(CodexRoutePlanInvalidCandidate):
		return reason
	default:
		return CodexRequestFailureUnknown
	}
}

func codexHTTPRequestPlanSafeIdentity(cause error) error {
	for _, safe := range []error{
		context.Canceled,
		context.DeadlineExceeded,
		ErrCodexFrozenRequestReleased,
		ErrCodexLeaseWriterUnavailable,
		ErrCodexLeaseTrustLost,
		ErrCodexLegacyQuarantine,
		ErrCodexStaleTurn,
		ErrCodexConcurrentTurn,
		ErrCodexContinuity,
		ErrCodexLeaseAuthorityMismatch,
		ErrCodexLeaseInvalidMutation,
		codex.ErrCredentialAuthorityUnavailable,
	} {
		if errors.Is(cause, safe) {
			return safe
		}
	}
	return nil
}

type codexHTTPRequestPlanFactoryOperations struct {
	inspect       func(context.Context, []byte, http.Header) (*CodexFrozenRequestInspection, error)
	buildDispatch func(context.Context, CodexFrozenDispatchInput) (CodexFrozenDispatchPlan, error)
	freeze        func(context.Context, *CodexFrozenRequestInspection, RouteChoice, CodexRequestHeadroom, HeadroomMode) (*CodexFrozenRequest, error)
}

// CodexHTTPRequestPlanFactory performs one inspect, inventory read, route
// snapshot, frozen dispatch build, request freeze, and durable BeginRequest.
type CodexHTTPRequestPlanFactory struct {
	Inventory         codex.CredentialInventory
	Capacity          *CodexCapacityLedger
	Routes            CodexHTTPRequestRouteSnapshotter
	Runtime           CodexHTTPRequestPlanRuntime
	DefaultAccountKey codex.AccountKey
	PinnedAccountKey  codex.AccountKey
	Authority         CodexLeaseAuthorityPolicy
	Headroom          CodexRequestHeadroom
	HeadroomMode      HeadroomMode
	Now               func() time.Time
	SessionPolicy     *SessionPolicyResolver
	CyberEligibility  *CyberEligibilityStore
	DaybreakState     CodexDaybreakState
	DispatchPermits   CallerDispatchPermitAuthority
	TransportKind     string
	TurnReceipts      *CodexTurnReceiptStore

	RecoverScheduledQuota func(context.Context, []codex.AccountKey) bool
	ResetScheduler        *CodexResetScheduler

	operations codexHTTPRequestPlanFactoryOperations
}

func (factory *CodexHTTPRequestPlanFactory) CyberEligibilityStore() *CyberEligibilityStore {
	if factory == nil {
		return nil
	}
	return factory.CyberEligibility
}

// A WebSocket delta cannot move its previous response to another account. If
// Cyber was disabled and policy offers a cheaper account, ask Codex to replay
// the turn with full history before planning the new route. Unknown capacity
// cannot justify discarding a working continuation.
func (factory *CodexHTTPRequestPlanFactory) ShouldResetCyberOff(ctx context.Context, protocol CodexProtocolRequest, active codex.AccountKey) bool {
	if factory == nil || factory.CyberEligibility == nil || factory.SessionPolicy == nil ||
		factory.PinnedAccountKey != "" || protocol.CyberEnabled() ||
		!containsCodexHTTPRequestAccountKey(factory.CyberEligibility.Members(), active) {
		return false
	}
	inventory, err := factory.Inventory.List(ctx)
	if err != nil {
		return false
	}
	accounts := codexHTTPRequestPlanAccountKeys(inventory)
	now := time.Now()
	if factory.Now != nil {
		now = factory.Now()
	}
	caller, _ := runtimeCallerAuthority(ctx)
	decision, err := factory.enforceRequestSessionPolicy(ctx, caller, protocol, accounts, "", now)
	if err != nil || decision.daybreakBound {
		return false
	}
	candidates, err := ProjectCodexRoutePolicyCandidates(inventory, factory.Capacity, codexHTTPRequestPlanRequirements(protocol), nil, now)
	if err != nil {
		return false
	}
	activeCandidate := CodexRoutePolicyCandidate{Value: decision.AccountValues[active]}
	for _, candidate := range candidates {
		if candidate.Choice.AccountKey == active {
			activeCandidate.SystemAccount = candidate.SystemAccount
			activeCandidate.QuotaSpendDeadline = candidate.QuotaSpendDeadline
			break
		}
	}
	for _, candidate := range candidates {
		account := candidate.Choice.AccountKey
		candidate.Value = decision.AccountValues[account]
		if account != active && candidate.Routable && candidate.Compatible && codexRoutePolicyCapacity(candidate).State == CapacityPositive &&
			containsCodexHTTPRequestAccountKey(decision.Allowed, account) &&
			!quota.SpendDeadlineBefore(activeCandidate.QuotaSpendDeadline, candidate.QuotaSpendDeadline) &&
			codexRoutePolicyAccountValueLess(candidate, activeCandidate) {
			return true
		}
	}
	return false
}

// Build prepares one immutable native HTTP request and commits its first
// prepared attempt. Success transfers Frozen and Lifecycle ownership.
func (factory *CodexHTTPRequestPlanFactory) Build(ctx context.Context, input CodexHTTPRequestPlanInput) (CodexPreparedHTTPRequest, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	return factory.buildOnce(ctx, input)
}

func (factory *CodexHTTPRequestPlanFactory) buildOnce(ctx context.Context, input CodexHTTPRequestPlanInput) (CodexPreparedHTTPRequest, error) {
	var result CodexPreparedHTTPRequest
	if factory == nil || factory.Inventory == nil || factory.Routes == nil || factory.Runtime == nil {
		return result, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanUnavailable, nil)
	}

	inspection, err := factory.inspect(ctx, input.Encoded, input.Headers)
	if err != nil {
		emitCodexTrace(ctx, CodexTraceEvent{Phase: "request_inspection", Outcome: "error", Reason: string(codexRequestFailureReason(err))})
		return result, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanInspect, err)
	}
	defer func() { inspection.Release() }()

	protocol, err := inspection.Protocol()
	if err == nil {
		protocol, err = factory.restoreDaybreakForGoal(ctx, inspection, protocol)
	}
	if factory.TransportKind == "http" {
		replaceCodexRequestObservation(ctx, protocol, err)
		emitCodexRequestIngressObservation(ctx)
	}
	if err != nil {
		emitCodexTrace(ctx, CodexTraceEvent{Phase: "request_inspection", Outcome: "error", Reason: string(codexRequestFailureReason(err))})
		return result, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanInspect, err)
	}
	emitCodexTrace(ctx, CodexTraceEvent{Phase: "request_inspection", Outcome: "success", RequestKind: string(protocol.Metadata.Metadata.RequestKind)})
	metadata := protocol.Metadata.Metadata
	key := NewCodexLeaseKey(metadata)
	evidence := codexLeaseRequestEvidenceFromProtocol(protocol)
	var ingressObservation *codexLeaseIngressContinuityBinding
	if input.retainedPlanning == nil {
		ingressObservation, err = factory.observeRequestIngressContinuity(ctx, key, evidence)
		if err != nil {
			return result, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanBegin, err)
		}
	}

	inventory, err := factory.Inventory.List(ctx)
	if err != nil {
		emitCodexTrace(ctx, CodexTraceEvent{Phase: "inventory", Outcome: "error", Reason: string(codexRequestFailureReason(err))})
		return result, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanInventory, err)
	}
	emitCodexTrace(ctx, CodexTraceEvent{Phase: "inventory", Outcome: "success", Reason: fmt.Sprintf("accounts=%d", len(inventory.Accounts))})
	unfilteredInventory := inventory
	accounts := codexHTTPRequestPlanAccountKeys(inventory)
	releasePlanning, ingressContinuity, err := factory.acquireOrConsumeRequestPlanning(ctx, key, accounts, evidence, ingressObservation, input.retainedPlanning)
	if err != nil {
		return result, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanBegin, err)
	}
	defer releasePlanning()
	displacedTurnState := ""
	// Recheck after acquiring the lane gate: an earlier request may have moved
	// this turn to another account while this request waited for planning.
	if factory.TransportKind == "http" && protocol.Metadata.Found && protocol.Metadata.Strong && protocol.HasTurnState && protocol.PreviousResponseID == "" {
		if resolver, ok := factory.Runtime.(interface {
			reboundTurnState(context.Context, LeaseKey, CodexLeaseAuthorityPolicy, string) (bool, error)
		}); ok {
			stale, resolveErr := resolver.reboundTurnState(ctx, key, factory.Authority, protocol.TurnState)
			if resolveErr != nil {
				return result, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanBegin, resolveErr)
			}
			if stale {
				displacedTurnState = protocol.TurnState
				inspection.Release()
				withoutState := input.Headers.Clone()
				deleteCodexTurnStateHeader(withoutState)
				inspection, err = factory.inspect(ctx, input.Encoded, withoutState)
				if err != nil {
					return result, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanInspect, err)
				}
				protocol, err = inspection.Protocol()
				if err != nil {
					return result, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanInspect, err)
				}
				protocol, err = factory.restoreDaybreakForGoal(ctx, inspection, protocol)
				if err != nil {
					return result, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanInspect, err)
				}
				ingressContinuity = nil
			}
		}
	}
	snapshot, err := factory.Routes.LoadRouteSnapshot(ctx, key, accounts, factory.Authority)
	if err != nil || snapshot.JournalGeneration == 0 {
		emitCodexTrace(ctx, CodexTraceEvent{Phase: "lease_snapshot", Outcome: "error", Reason: string(codexRequestFailureReason(err))})
		return result, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanRouteSnapshot, err)
	}
	emitCodexTrace(ctx, CodexTraceEvent{Phase: "lease_snapshot", Outcome: "loaded", Lease: codexTraceLeaseSnapshot(snapshot)})
	if !codexHTTPRequestExpectedBoundMatchesSnapshot(input.ExpectedBound, snapshot) {
		return result, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanRouteSnapshot, ErrCodexLeaseAuthorityMismatch)
	}
	boundSnapshot := snapshot
	redistributionGeneration := uint64(0)
	if input.ExpectedBound == nil && snapshot.RedistributionGeneration != 0 && protocol.Metadata.Strong && metadata.RequestKind == CodexRequestTurn && protocol.PreviousResponseID == "" && !protocol.HasPreviousResponseID {
		positive := factory.redistributionInventory(ctx, protocol, snapshot, inventory)
		portable := !protocol.HasTurnState
		if protocol.HasTurnState && len(positive.Accounts) != 0 && factory.TransportKind == "http" {
			if resolver, ok := factory.Runtime.(interface {
				redistributionTurnState(context.Context, LeaseKey, CodexLeaseAuthorityPolicy, string) (bool, error)
			}); ok {
				recognised, resolveErr := resolver.redistributionTurnState(ctx, key, factory.Authority, protocol.TurnState)
				if resolveErr != nil {
					return result, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanBegin, resolveErr)
				}
				if recognised {
					inspection.Release()
					withoutState := input.Headers.Clone()
					deleteCodexTurnStateHeader(withoutState)
					inspection, err = factory.inspect(ctx, input.Encoded, withoutState)
					if err != nil {
						return result, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanInspect, err)
					}
					protocol, err = inspection.Protocol()
					if err != nil {
						return result, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanInspect, err)
					}
					protocol, err = factory.restoreDaybreakForGoal(ctx, inspection, protocol)
					if err != nil {
						return result, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanInspect, err)
					}
					portable = true
				}
			}
		}
		if portable && len(positive.Accounts) != 0 {
			redistributionGeneration = snapshot.RedistributionGeneration
			inventory = positive
			ingressContinuity = nil
			snapshot.BoundAccountKey = ""
			snapshot.BoundIdentity = CodexJournalRecordIdentity{}
			snapshot.BoundRecordGeneration = 0
			snapshot.BoundChoice = RouteChoice{}
			snapshot.BoundRequiresAccount = false
			snapshot.AffinityAccountKey = ""
			snapshot.AffinityRequiresAccount = false
			snapshot.AffinityEffectiveModel = ""
			snapshot.AffinityPresent = false
		}
	}
	// The full create after pre-turn compaction establishes its own account.
	// Keep preparation as soft affinity, but do not enforce it as turn authority.
	if input.ExpectedBound == nil && snapshot.BoundPreTurnCompleted && metadata.RequestKind == CodexRequestTurn && codexHTTPRequestAccountUnavailablePortable(protocol) {
		snapshot.BoundAccountKey = ""
		snapshot.BoundIdentity = CodexJournalRecordIdentity{}
		snapshot.BoundRecordGeneration = 0
		snapshot.BoundChoice = RouteChoice{}
		snapshot.BoundRequiresAccount = false
		snapshot.AffinityRequiresAccount = false
	}
	snapshot = codexHTTPRequestDetachPortableUnavailableRoute(snapshot, protocol, input.ExpectedBound)
	snapshot = codexHTTPRequestDetachInvalidatedPortableRoute(snapshot, protocol, input.ExpectedBound)

	now := time.Now()
	if factory.Now != nil {
		now = factory.Now()
	}
	caller, callerOK := runtimeCallerAuthority(ctx)
	policyDecision := SessionPolicyDecision{Allowed: sortedAccountKeys(accounts), AccountValues: map[codex.AccountKey]PoolValue{}, Status: PolicyDecisionUnbound}
	if factory.SessionPolicy != nil {
		policyDecision, err = factory.enforceRequestSessionPolicy(ctx, caller, protocol, accounts, snapshot.BoundAccountKey, now)
		if err != nil {
			emitCodexTrace(ctx, CodexTraceEvent{Phase: "pool_policy", Outcome: "error", Reason: string(codexRequestFailureReason(err))})
			return result, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanDispatch, err)
		}
		if policyDecision.Status == PolicyDecisionSelected {
			inventory = filterCodexHTTPRequestInventory(inventory, policyDecision.Allowed)
		}
	}
	cyberActive := factory.CyberEligibility != nil && protocol.CyberEnabled()
	if cyberActive {
		var eligible []codex.AccountKey
		inventory, eligible = filterCodexCyberInventory(factory.CyberEligibility, inventory, protocol)
		if len(inventory.Accounts) == 0 {
			return result, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanDispatch, ErrCapabilityRouteUnavailable)
		}
		policyDecision.Allowed = eligible
	}
	if snapshot.Classification == CodexRestoredLaneUnseen && input.ExpectedBound == nil &&
		codexHTTPRequestAccountUnavailablePortable(protocol) && snapshot.AffinityAccountKey != "" {
		switchAccount := cyberActive && !containsCodexHTTPRequestAccountKey(codexHTTPRequestPlanAccountKeys(inventory), snapshot.AffinityAccountKey)
		if !cyberActive && !policyDecision.daybreakBound && factory.CyberEligibility != nil && containsCodexHTTPRequestAccountKey(factory.CyberEligibility.Members(), snapshot.AffinityAccountKey) {
			for _, account := range inventory.Accounts {
				if account.Routable && !account.Unstable && policyDecision.AccountValues[account.Key] < policyDecision.AccountValues[snapshot.AffinityAccountKey] {
					switchAccount = true
					break
				}
			}
		}
		if switchAccount {
			snapshot.AffinityAccountKey = ""
			snapshot.AffinityRequiresAccount = false
			snapshot.AffinityEffectiveModel = ""
		}
	}
	emitCodexTrace(ctx, CodexTraceEvent{
		Phase: "pool_policy", Outcome: string(policyDecision.Status), Pool: policyDecision.Pool,
		PoolID: string(policyDecision.PoolID), Reason: fmt.Sprintf("allowed=%d revision=%d", len(policyDecision.Allowed), policyDecision.PolicyRevision),
	})
	requirements := codexHTTPRequestPlanRequirements(protocol)
	affinityAccountKey, continuityAccountKey, err := codexHTTPRequestTaskAffinityAccounts(snapshot, protocol, now)
	affinityEffectiveModel := snapshot.AffinityEffectiveModel
	if codexHTTPRequestPortableRequiredAffinity(snapshot, protocol) {
		affinityEffectiveModel = ""
	}
	authenticatedCallerAccount := codex.AccountKey("")
	authenticatedCodexCaller := false
	callerIdentity, callerIdentityPresent := runtimeCallerIdentity(ctx)
	callerDomain := NormalCallerDomain("")
	callerIndexEpoch := uint64(0)
	callerContinuityAccount := codex.AccountKey("")
	if callerOK {
		callerDomain = caller.Domain
		callerIndexEpoch = caller.IndexEpoch
		if caller.Domain == NormalCallerCodex {
			callerContinuityAccount, authenticatedCodexCaller = codexAuthenticatedCallerMapping(unfilteredInventory, caller, callerIdentity)
		}
		authenticatedCallerAccount, _ = codexAuthenticatedCallerMapping(inventory, caller, callerIdentity)
	}
	resetInventory := inventory
	noteCodexObservation(ctx, codexObservationFields{
		CallerMappingObserved:  true,
		CallerDomain:           string(callerDomain),
		CallerIdentityPresent:  callerIdentityPresent,
		CallerContinuityMapped: callerContinuityAccount != "",
		CallerRoutingMapped:    authenticatedCallerAccount != "",
		CallerIndexEpoch:       callerIndexEpoch,
	})
	if callerOK && caller.Domain == NormalCallerCodex && !authenticatedCodexCaller {
		return result, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanDispatch, ErrCodexLeaseAuthorityMismatch)
	}
	if errors.Is(err, ErrCodexLeaseAuthorityMismatch) && authenticatedCallerAccount != "" {
		continuityAccountKey = authenticatedCallerAccount
		err = nil
	}
	if err != nil {
		return result, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanDispatch, err)
	}
	if policyDecision.Status == PolicyDecisionSelected && affinityAccountKey != "" &&
		!containsCodexHTTPRequestAccountKey(policyDecision.Allowed, affinityAccountKey) {
		affinityAccountKey = ""
		affinityEffectiveModel = ""
	}
	authenticatedBoundContinuation := authenticatedCodexCaller &&
		snapshot.Classification == CodexRestoredLaneCurrent &&
		snapshot.BoundAccountKey != "" && snapshot.BoundIdentity.Authoritative && snapshot.BoundRecordGeneration != 0
	authenticatedCallerContinuity := authenticatedBoundContinuation ||
		(authenticatedCodexCaller && continuityAccountKey != "" &&
			(protocol.PreviousResponseID != "" || protocol.HasTurnState))
	expectedBound := input.ExpectedBound
	if expectedBound == nil && authenticatedBoundContinuation {
		expectedBound = &CodexLeaseBoundExpectation{
			Identity:         snapshot.BoundIdentity,
			AccountKey:       snapshot.BoundAccountKey,
			RecordGeneration: snapshot.BoundRecordGeneration,
		}
	}
	boundAccountKey := snapshot.BoundAccountKey
	if continuityAccountKey != "" {
		if boundAccountKey != "" && boundAccountKey != continuityAccountKey {
			return result, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanDispatch, ErrCodexLeaseAuthorityMismatch)
		}
		boundAccountKey = continuityAccountKey
	}
	if boundAccountKey == "" {
		boundAccountKey = factory.PinnedAccountKey
	}
	defaultAccountKey := factory.DefaultAccountKey
	if (cyberActive || policyDecision.daybreakBound) && !containsCodexHTTPRequestAccountKey(codexHTTPRequestPlanAccountKeys(inventory), defaultAccountKey) {
		defaultAccountKey = inventory.Accounts[0].Key
	}
	accountUnavailablePortable := boundAccountKey != "" && codexHTTPRequestAccountUnavailablePortable(protocol) &&
		continuityAccountKey == "" && !authenticatedBoundContinuation
	dispatchUnavailable := append([]codex.AccountKey(nil), snapshot.QuotaExhaustedAccountKeys...)
	if !snapshot.RestartableFailedHead && codexHTTPRequestAccountUnavailablePortable(protocol) {
		dispatchUnavailable = mergeCodexHTTPRequestAccountKeys(dispatchUnavailable, snapshot.UnavailableAccountKeys)
	}
	dispatchInput := CodexFrozenDispatchInput{
		Inventory:                   inventory,
		Capacity:                    factory.Capacity,
		Requirements:                requirements,
		Provisional:                 cloneCodexHTTPRequestPlanProvisional(snapshot.Provisional),
		AccountValues:               policyDecision.AccountValues,
		AffinityAccountKey:          affinityAccountKey,
		AffinityEffectiveModel:      affinityEffectiveModel,
		DefaultAccountKey:           defaultAccountKey,
		BoundAccountKey:             boundAccountKey,
		UnavailableAccountKeys:      dispatchUnavailable,
		ProbeUnavailableAccountKeys: append([]codex.AccountKey(nil), snapshot.QuotaExhaustedAccountKeys...),
		ProbeUnavailableWhenAll:     true,
		AcceptedRevision:            input.AcceptedRevision,
		Now:                         now,
	}
	if boundAccountKey == "" && expectedBound == nil && snapshot.Classification == CodexRestoredLaneUnseen &&
		protocol.Metadata.Strong && metadata.RequestKind == CodexRequestTurn && codexHTTPRequestAccountUnavailablePortable(protocol) {
		dispatchInput.avoidOverloadedRoutes = true
	}
	if factory.TransportKind == "websocket" && authenticatedCodexCaller && boundAccountKey == "" && expectedBound == nil &&
		boundSnapshot.BoundPortableReset && containsCodexHTTPRequestAccountKey(boundSnapshot.UnavailableAccountKeys, boundSnapshot.BoundAccountKey) &&
		factory.Capacity != nil && factory.Capacity.routeIsOverloaded(boundSnapshot.BoundAccountKey, boundSnapshot.BoundChoice.EffectiveModel) {
		dispatchInput.recoverOverloadedModel = boundSnapshot.BoundChoice.EffectiveModel
	}
	// A continuation cannot move its response or turn state to another account.
	// Keep its exhausted binding available for one quota probe instead of
	// removing it from the candidate set and reporting a routing failure.
	boundQuotaProbe := boundAccountKey != "" && containsCodexHTTPRequestAccountKey(snapshot.QuotaExhaustedAccountKeys, boundAccountKey)
	if boundQuotaProbe {
		dispatchInput.UnavailableAccountKeys = excludeCodexHTTPRequestAccountKeys(dispatchUnavailable, []codex.AccountKey{boundAccountKey})
	}
	allowOpenAIAPIFallback := factory.PinnedAccountKey == "" &&
		policyDecision.Status == PolicyDecisionUnbound &&
		!policyDecision.daybreakBound && !protocol.CyberEnabled() &&
		metadata.RequestKind == CodexRequestTurn && codexHTTPRequestAccountUnavailablePortable(protocol)
	dispatch, err := factory.buildDispatch(ctx, dispatchInput)
	if err != nil {
		var limit *CachedUsageLimitError
		if allowOpenAIAPIFallback && errors.As(err, &limit) {
			poolAccounts := limit.weeklyRefillAccounts
			if len(poolAccounts) == 0 {
				poolAccounts = codexHTTPRequestPlanAccountKeys(inventory)
			}
			if codexAPIFallbackQuotaExhausted(factory.Capacity, poolAccounts, nil) {
				limit.openAIAPIFallbackAccounts = poolAccounts
			}
		}
		if errors.As(err, &limit) && len(limit.weeklyRefillAccounts) != 0 && policyDecision.Status == PolicyDecisionSelected {
			_, _, active, policyErr := factory.SessionPolicy.capabilityPolicy(policyDecision.PoolID, policyDecision.PolicyRevision)
			if active || policyErr != nil {
				// Capability rules have not yet narrowed the eligible accounts.
				limit.weeklyRefillAccounts = nil
			}
		}
		emitCodexTrace(ctx, CodexTraceEvent{Phase: "route_selection", Outcome: "error", Reason: string(codexRequestFailureReason(err))})
		return result, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanDispatch, err)
	}
	dispatchAccounts := dispatch.Accounts()
	if len(dispatchAccounts) == 0 {
		return result, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanDispatch, dispatch.TerminalError())
	}
	choice := dispatchAccounts[0].Choice()
	emitCodexTrace(ctx, CodexTraceEvent{
		Phase: "route_selection", Outcome: string(dispatch.Status()), AccountHint: codexTraceAccountHint(choice.AccountKey),
		Candidates: codexTraceDispatchCandidates(dispatch), Pool: policyDecision.Pool, PoolID: string(policyDecision.PoolID),
	})
	if policyDecision.Status == PolicyDecisionSelected {
		capabilityPolicy, capabilityEvidence, active, policyErr := factory.SessionPolicy.capabilityPolicy(policyDecision.PoolID, policyDecision.PolicyRevision)
		if policyErr != nil {
			return result, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanDispatch, policyErr)
		}
		if active {
			if !callerOK {
				return result, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanDispatch, ErrCapabilityRouteUnavailable)
			}
			fullCreateChoice, routeErr := ResolveCapabilityRoute(capabilityPolicy, capabilityEvidence, CallerRequestAuthorityV1{
				SchemaVersion: 1, AllowedAccounts: policyDecision.Allowed, PreferredAccount: choice.AccountKey, AccountWorkspaces: codexCapabilityAccountWorkspaces(resetInventory, policyDecision.Allowed), EvaluatedAt: now,
				FinalScope: codexCapabilityFinalScope(factory.TransportKind, input.Encoded, protocol, choice, caller),
			})
			if routeErr != nil {
				return result, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanDispatch, routeErr)
			}
			resetInventory = filterCodexHTTPRequestInventory(resetInventory, fullCreateChoice.AllowedAccounts)
			allowed := fullCreateChoice.AllowedAccounts
			if boundAccountKey != "" && !accountUnavailablePortable {
				allowed = []codex.AccountKey{boundAccountKey}
			}
			finalChoice, routeErr := ResolveCapabilityRoute(capabilityPolicy, capabilityEvidence, CallerRequestAuthorityV1{
				SchemaVersion: 1, AllowedAccounts: allowed, PreferredAccount: choice.AccountKey, AccountWorkspaces: codexCapabilityAccountWorkspaces(resetInventory, allowed), EvaluatedAt: now,
				FinalScope: codexCapabilityFinalScope(factory.TransportKind, input.Encoded, protocol, choice, caller),
			})
			if routeErr != nil {
				return result, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanDispatch, routeErr)
			}
			policyDecision.Allowed = append([]codex.AccountKey(nil), finalChoice.AllowedAccounts...)
			inventory = filterCodexHTTPRequestInventory(resetInventory, finalChoice.AllowedAccounts)
			dispatchInput.Inventory = inventory
			dispatch, err = factory.buildDispatch(ctx, dispatchInput)
			if err != nil {
				return result, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanDispatch, err)
			}
			dispatchAccounts = dispatch.Accounts()
			if len(dispatchAccounts) == 0 {
				return result, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanDispatch, ErrCapabilityRouteUnavailable)
			}
			choice = dispatchAccounts[0].Choice()
			finalChoice, routeErr = ResolveCapabilityRoute(capabilityPolicy, capabilityEvidence, CallerRequestAuthorityV1{
				SchemaVersion: 1, AllowedAccounts: finalChoice.AllowedAccounts, PreferredAccount: choice.AccountKey, AccountWorkspaces: codexCapabilityAccountWorkspaces(inventory, finalChoice.AllowedAccounts), EvaluatedAt: now,
				FinalScope: codexCapabilityFinalScope(factory.TransportKind, input.Encoded, protocol, choice, caller),
			})
			if routeErr != nil || finalChoice.AccountKey != choice.AccountKey {
				return result, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanDispatch, ErrCapabilityRouteUnavailable)
			}
		}
	}
	if redistributionGeneration == 0 && expectedBound == nil && authenticatedCodexCaller && snapshot.BoundAccountKey == "" &&
		boundSnapshot.Classification == CodexRestoredLaneCurrent && !boundSnapshot.RestartableFailedHead &&
		boundSnapshot.BoundAccountKey == choice.AccountKey && boundSnapshot.BoundIdentity.Authoritative &&
		boundSnapshot.BoundRecordGeneration != 0 && containsCodexHTTPRequestAccountKey(boundSnapshot.QuotaExhaustedAccountKeys, choice.AccountKey) {
		authenticatedBoundContinuation = true
		authenticatedCallerContinuity = true
		expectedBound = &CodexLeaseBoundExpectation{
			Identity:         boundSnapshot.BoundIdentity,
			AccountKey:       boundSnapshot.BoundAccountKey,
			RecordGeneration: boundSnapshot.BoundRecordGeneration,
		}
	}
	quotaExhaustionProbe := containsCodexHTTPRequestAccountKey(snapshot.QuotaExhaustedAccountKeys, choice.AccountKey)
	if policyDecision.Status == PolicyDecisionSelected {
		available := excludeCodexHTTPRequestAccountKeys(policyDecision.Allowed, dispatchUnavailable)
		if quotaExhaustionProbe {
			policyDecision.Allowed = []codex.AccountKey{choice.AccountKey}
		} else if len(available) != 0 {
			policyDecision.Allowed = available
		}
	}
	if boundAccountKey == "" && codexHTTPRequestAccountUnavailablePortable(protocol) {
		dispatch.accountUnavailablePortable = true
	}
	if factory.PinnedAccountKey == "" && len(resetInventory.Accounts) > 1 {
		resetPlan := dispatch
		if boundAccountKey != "" {
			resetInput := dispatchInput
			resetInput.Inventory = resetInventory
			resetInput.UnavailableAccountKeys = dispatchUnavailable
			resetPlan, err = factory.planAccountReset(ctx, resetInput, choice)
			if err != nil {
				return result, err
			}
		}
		dispatch = dispatch.withAccountUnavailableResetCandidates(resetPlan, choice)
		if accountUnavailablePortable && !quotaExhaustionProbe {
			dispatch = dispatch.withAccountUnavailableFallbacks(resetPlan, choice)
		}
	}
	if accountUnavailablePortable {
		dispatch.accountUnavailablePortable = true
	}
	if input.ExpectedBound != nil && (choice.AccountKey != input.ExpectedBound.AccountKey || choice.EffectiveModel != snapshot.BoundChoice.EffectiveModel) {
		return result, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanDispatch, ErrCodexLeaseAuthorityMismatch)
	}
	shadowAdvice := codexNoAffinityShadowResult{Comparison: CodexTurnReceiptShadowNotApplicable}
	if factory.TurnReceipts != nil && codexTurnReceiptEligible(protocol) {
		shadowAdvice = codexNoAffinityShadowAdvice(ctx, dispatch, dispatchInput.DefaultAccountKey, dispatchInput.BoundAccountKey, dispatchAccounts[0])
	}
	emitCodexTrace(ctx, CodexTraceEvent{Phase: "request_freeze", Outcome: "started", AccountHint: codexTraceAccountHint(choice.AccountKey)})
	frozen, err := factory.freeze(ctx, inspection, choice)
	if err != nil {
		emitCodexTrace(ctx, CodexTraceEvent{Phase: "request_freeze", Outcome: "error", AccountHint: codexTraceAccountHint(choice.AccountKey), Reason: string(codexRequestFailureReason(err))})
		return result, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanFreeze, err)
	}
	emitCodexTrace(ctx, CodexTraceEvent{Phase: "request_freeze", Outcome: "success", AccountHint: codexTraceAccountHint(choice.AccountKey)})
	permitDigest := ""
	if policyDecision.Status == PolicyDecisionSelected {
		if !callerOK || factory.DispatchPermits == nil {
			frozen.Release()
			return result, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanDispatch, ErrCallerDispatchPermitInvalid)
		}
		permit, permitErr := factory.DispatchPermits.IssueAndConsume(ctx, CallerDispatchPermitRequestV2{
			CallerAdmissionDigest: caller.ConsumptionDigest, CallerDomain: caller.Domain, CallerSubjectID: caller.SubjectID,
			SessionDigest: policyDecision.SessionDigest, PoolID: policyDecision.PoolID, RoutingGeneration: policyDecision.PolicyRevision,
			AllowedAccounts: policyDecision.Allowed, SelectedAccount: choice.AccountKey,
		})
		if permitErr != nil {
			frozen.Release()
			return result, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanDispatch, permitErr)
		}
		permitDigest = permit.Digest
	}
	leasePlan := codexHTTPRequestLeasePlan(key, accounts, factory.Authority, protocol, choice, dispatch, expectedBound, continuityAccountKey != "" || authenticatedBoundContinuation, authenticatedCallerContinuity, permitDigest, quotaExhaustionProbe)
	// A turn started on a rescue socket can reach normal routing for the
	// first time as a full compaction. Give that request its own admission
	// without inventing a preceding turn or changing the provider payload.
	if snapshot.Classification == CodexRestoredLaneUnseen && expectedBound == nil &&
		metadata.RequestKind == CodexRequestCompaction && metadata.CompactionPhase == CodexCompactionMidTurn &&
		protocol.Metadata.Strong && codexHTTPRequestAccountUnavailablePortable(protocol) {
		leasePlan.CompactionPhase = CodexCompactionStandalone
	}
	leasePlan.RedistributionGeneration = redistributionGeneration
	leasePlan.Evidence.displacedTurnState = displacedTurnState
	leasePlan.ingressContinuity = ingressContinuity
	emitCodexTrace(ctx, CodexTraceEvent{Phase: "lease_begin", Outcome: "started", AccountHint: codexTraceAccountHint(choice.AccountKey)})
	handle, err := factory.Runtime.BeginRequestContext(ctx, leasePlan)
	if err != nil {
		emitCodexTrace(ctx, CodexTraceEvent{Phase: "lease_begin", Outcome: "error", AccountHint: codexTraceAccountHint(choice.AccountKey), Reason: string(codexRequestFailureReason(err))})
		if handle != nil {
			_, cleanupErr := handle.AbandonBeforeDispatchContext(context.WithoutCancel(ctx))
			err = errors.Join(err, cleanupErr)
		}
		frozen.Release()
		return result, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanBegin, err)
	}
	if handle == nil {
		emitCodexTrace(ctx, CodexTraceEvent{Phase: "lease_begin", Outcome: "error", AccountHint: codexTraceAccountHint(choice.AccountKey), Reason: "nil_handle"})
		frozen.Release()
		return result, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanBegin, nil)
	}
	emitCodexTrace(ctx, CodexTraceEvent{Phase: "lease_begin", Outcome: "success", AccountHint: codexTraceAccountHint(choice.AccountKey)})

	factory.updateDaybreakSessionBinding(protocol, policyDecision)

	// A full create can be retried after a definitive quota rejection by
	// discarding the rejected account's turn-state header. Response-ID deltas
	// still require their original account.
	result.portableQuotaRetry = protocol.PreviousResponseID == "" && !protocol.HasPreviousResponseID
	// After ordinary accounts reject, allow one fresh plan to probe an account
	// excluded by an earlier request. A recovery probe cannot renew this budget.
	dispatch.quotaRecoveryRetry = len(snapshot.QuotaExhaustedAccountKeys) > 0 && !quotaExhaustionProbe
	if !allowOpenAIAPIFallback {
		dispatch.openAIAPIFallbackAccounts = nil
	}
	// A temporary exclusion (for example stale reserve data) outlives the
	// socket which recorded it. After a definitive quota rejection allow one
	// new admission cycle before probing historically exhausted accounts.
	// Completion clears only request exclusions, never hard quota marks.
	if result.portableQuotaRetry && factory.PinnedAccountKey == "" && handle.EverAdmitted() &&
		len(snapshot.UnavailableAccountKeys) > len(snapshot.QuotaExhaustedAccountKeys) {
		result.temporarilyUnavailable = excludeCodexHTTPRequestAccountKeys(snapshot.UnavailableAccountKeys, snapshot.QuotaExhaustedAccountKeys)
	}
	result.Dispatch = dispatch
	result.Frozen = frozen
	result.leaseHandle = handle
	result.Lifecycle = NewCodexHTTPRequestLifecycle(handle)
	if trace := codexInstalledHTTPTraceFromContext(ctx); trace != nil {
		requestGeneration, attemptGeneration, durableV2 := codexInstalledHTTPV2Generations(result.Lifecycle)
		trace.plannedRequest(codexInstalledHTTPPlanFacts{
			strongTurn:        protocol.Metadata.Strong && metadata.RequestKind == CodexRequestTurn && codexInstalledHTTPV2NewTurn(result.Lifecycle),
			strongRequest:     protocol.Metadata.Strong,
			zstd:              strings.EqualFold(strings.TrimSpace(input.Headers.Get("Content-Encoding")), "zstd"),
			headroom:          factory.Headroom != nil,
			initialAdmitted:   result.Lifecycle.EverAdmitted(),
			durableV2:         durableV2,
			requestGeneration: requestGeneration,
			attemptGeneration: attemptGeneration,
			dispatch:          dispatch.probe,
		})
		result.Lifecycle = trace.wrapLifecycle(result.Lifecycle)
	}
	result.receipt = factory.registerCodexTurnReceipt(protocol, policyDecision, boundAccountKey, dispatchAccounts[0], shadowAdvice)
	result.Lifecycle = wrapCodexTurnReceiptLifecycle(result.Lifecycle, result.receipt)
	return result, nil
}

// planAccountReset checks the permitted pool without the socket's binding.
// A historical quota mark requires fresh positive capacity before reuse.
func (factory *CodexHTTPRequestPlanFactory) planAccountReset(ctx context.Context, input CodexFrozenDispatchInput, choice RouteChoice) (CodexFrozenDispatchPlan, error) {
	input.UnavailableAccountKeys = mergeCodexHTTPRequestAccountKeys(input.UnavailableAccountKeys, []codex.AccountKey{choice.AccountKey})
	input.ProbeUnavailableAccountKeys = excludeCodexHTTPRequestAccountKeys(input.ProbeUnavailableAccountKeys, []codex.AccountKey{choice.AccountKey})
	input.requireConfirmedQuotaProbe = true
	input.AffinityAccountKey = ""
	input.AffinityEffectiveModel = ""
	input.BoundAccountKey = ""
	input.fallbackFor = &choice
	plan, err := factory.buildDispatch(ctx, input)
	if err != nil {
		var exhausted *CachedUsageLimitError
		if errors.As(err, &exhausted) {
			return CodexFrozenDispatchPlan{}, nil
		}
		return CodexFrozenDispatchPlan{}, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanDispatch, err)
	}
	return plan, nil
}

func codexHTTPRequestAccountUnavailablePortable(protocol CodexProtocolRequest) bool {
	return protocol.PreviousResponseID == "" && !protocol.HasPreviousResponseID &&
		!protocol.HasTurnState
}

func codexHTTPRequestDetachPortableUnavailableRoute(snapshot CodexLeaseRouteSnapshot, protocol CodexProtocolRequest, expected *CodexLeaseBoundExpectation) CodexLeaseRouteSnapshot {
	// A completed bound request proves recovery even if an older quota marker
	// remains. Preserve its continuity and let the bound quota probe recover it.
	if expected != nil || snapshot.BoundRequestCompleted || !codexHTTPRequestAccountUnavailablePortable(protocol) {
		return snapshot
	}
	// Preserve a restartable request's own binding. An unbound failed
	// request may still need to shed affinity inherited from the prior turn.
	if snapshot.RestartableFailedHead && snapshot.BoundAccountKey != "" {
		return snapshot
	}
	// A stale quota marker cannot release continuity after a later uncertain
	// dispatch. Only a drained account rejection permits that portable reset.
	if snapshot.BoundRequiresAccount && !snapshot.BoundPortableReset {
		return snapshot
	}
	unavailable := mergeCodexHTTPRequestAccountKeys(snapshot.UnavailableAccountKeys, snapshot.QuotaExhaustedAccountKeys)
	if containsCodexHTTPRequestAccountKey(unavailable, snapshot.BoundAccountKey) {
		snapshot.BoundAccountKey = ""
		snapshot.BoundIdentity = CodexJournalRecordIdentity{}
		snapshot.BoundRecordGeneration = 0
		snapshot.BoundChoice = RouteChoice{}
		snapshot.BoundRequiresAccount = false
	}
	if containsCodexHTTPRequestAccountKey(unavailable, snapshot.AffinityAccountKey) {
		snapshot.AffinityAccountKey = ""
		snapshot.AffinityRequiresAccount = false
	}
	return snapshot
}

func codexHTTPRequestDetachInvalidatedPortableRoute(snapshot CodexLeaseRouteSnapshot, protocol CodexProtocolRequest, expected *CodexLeaseBoundExpectation) CodexLeaseRouteSnapshot {
	if expected != nil || !snapshot.AffinityInvalidated || snapshot.BoundRequiresAccount || !codexHTTPRequestAccountUnavailablePortable(protocol) {
		return snapshot
	}
	snapshot.BoundAccountKey = ""
	snapshot.BoundIdentity = CodexJournalRecordIdentity{}
	snapshot.BoundRecordGeneration = 0
	snapshot.BoundChoice = RouteChoice{}
	return snapshot
}

func (factory *CodexHTTPRequestPlanFactory) registerCodexTurnReceipt(protocol CodexProtocolRequest, policy SessionPolicyDecision, boundAccountKey codex.AccountKey, account CodexFrozenDispatchAccount, shadow codexNoAffinityShadowResult) *codexTurnReceiptHandle {
	if factory == nil || factory.TurnReceipts == nil || !codexTurnReceiptEligible(protocol) {
		return nil
	}
	metadata := protocol.Metadata.Metadata
	transport := CodexTurnReceiptTransportHTTP
	if factory.TransportKind == "websocket" {
		transport = CodexTurnReceiptTransportWebSocket
	}
	routeReason := CodexTurnReceiptRouteUnknown
	if boundAccountKey != "" {
		routeReason = CodexTurnReceiptRouteBound
	} else {
		switch account.decision {
		case codexRuntimeDecisionAffinityReuse:
			routeReason = CodexTurnReceiptRouteAffinityReuse
		case codexRuntimeDecisionFairnessSelect:
			routeReason = CodexTurnReceiptRouteFairnessSelect
		case codexRuntimeDecisionTerminalDefault:
			routeReason = CodexTurnReceiptRouteTerminalDefault
		}
	}
	pool := ""
	if policy.Status == PolicyDecisionSelected {
		pool = policy.Pool
	}
	shape := classifyCodexRequestShape(protocol, nil)
	choice := account.Choice()
	session := []byte(metadata.SessionID)
	turn := []byte(metadata.TurnID)
	defer zeroRuntimeBytes(session)
	defer zeroRuntimeBytes(turn)
	shadowAlternativeAccountHint := ""
	if shadow.Comparison == CodexTurnReceiptShadowAlternativeAccount && shadow.AlternativeAccountKey != "" {
		shadowAlternativeAccountHint = redactedAccountHint("codex", string(shadow.AlternativeAccountKey))
	}
	return factory.TurnReceipts.register(session, turn, CodexTurnReceiptV2{
		CodexTurnReceiptV1: CodexTurnReceiptV1{
			State:                    CodexTurnReceiptPlanned,
			Transport:                transport,
			RequestKind:              shape.RequestKind,
			RequestLineage:           shape.RequestLineage,
			RequestedModelClass:      shape.RequestedModelClass,
			RequestedReasoningEffort: shape.RequestedReasoningEffort,
			CompactionPhase:          shape.CompactionPhase,
			Pool:                     pool,
			RouteReason:              routeReason,
			PlannedAccountHint:       redactedAccountHint("codex", string(choice.AccountKey)),
		},
		ShadowComparison:             shadow.Comparison,
		ShadowAlternativeAccountHint: shadowAlternativeAccountHint,
	})
}

func codexTurnReceiptEligible(protocol CodexProtocolRequest) bool {
	if !protocol.Metadata.Strong {
		return false
	}
	metadata := protocol.Metadata.Metadata
	return metadata.RequestKind == CodexRequestTurn && metadata.SessionID != "" && metadata.TurnID != ""
}

func codexCapabilityFinalScope(transport string, encoded []byte, protocol CodexProtocolRequest, choice RouteChoice, caller RuntimeCallerAuthorityV1) CapabilityFinalScopeCoreV1 {
	if transport == "" {
		transport = "http"
	}
	encodedDigest := sha256.Sum256(encoded)
	transformationDigest := sha256.Sum256([]byte(protocol.Model + "\x00" + choice.EffectiveModel))
	originDigest := sha256.Sum256([]byte(string(caller.Domain) + "\x00" + caller.SubjectID + "\x00" + caller.ConsumptionDigest + "\x00" + string(choice.AccountKey)))
	return CapabilityFinalScopeCoreV1{
		SchemaVersion: 1, RouteID: "responses", Provider: "codex", TransportKind: transport,
		ProductSurface: string(caller.Domain), AccessPath: "responses", AuthMode: "oauth",
		RequestedModel: protocol.Model, EffectiveModel: choice.EffectiveModel, OutboundModel: choice.EffectiveModel,
		TransformationDigest: hex.EncodeToString(transformationDigest[:]), EncodedRequestDigest: hex.EncodeToString(encodedDigest[:]),
		NormalCredentialOriginBindingDigest: hex.EncodeToString(originDigest[:]),
	}
}

func codexCapabilityAccountWorkspaces(inventory codex.Inventory, allowed []codex.AccountKey) []CapabilityAccountWorkspaceV1 {
	set := make(map[codex.AccountKey]struct{}, len(allowed))
	for _, account := range allowed {
		set[account] = struct{}{}
	}
	workspaces := make([]CapabilityAccountWorkspaceV1, 0, len(allowed))
	for _, account := range inventory.Accounts {
		if _, ok := set[account.Key]; ok && account.Identity.AccountID != "" {
			workspaces = append(workspaces, CapabilityAccountWorkspaceV1{AccountKey: account.Key, Workspace: account.Identity.AccountID})
		}
	}
	sort.Slice(workspaces, func(i, j int) bool { return workspaces[i].AccountKey < workspaces[j].AccountKey })
	return workspaces
}

func filterCodexHTTPRequestInventory(inventory codex.Inventory, allowed []codex.AccountKey) codex.Inventory {
	set := make(map[codex.AccountKey]struct{}, len(allowed))
	for _, account := range allowed {
		set[account] = struct{}{}
	}
	filtered := inventory
	filtered.Accounts = nil
	for _, account := range inventory.Accounts {
		if _, ok := set[account.Key]; ok {
			filtered.Accounts = append(filtered.Accounts, account)
		}
	}
	return filtered
}

func filterCodexCyberInventory(eligibility *CyberEligibilityStore, inventory codex.Inventory, protocol CodexProtocolRequest) (codex.Inventory, []codex.AccountKey) {
	eligible := make([]codex.AccountKey, 0, len(inventory.Accounts))
	unknown := make([]codex.AccountKey, 0, len(inventory.Accounts))
	programme := protocol.routingCyberProgram()
	for _, account := range inventory.Accounts {
		switch eligibility.Status(account.Key, protocol.Model, programme) {
		case CyberAccessEligible:
			eligible = append(eligible, account.Key)
		case CyberAccessUnknown:
			unknown = append(unknown, account.Key)
		}
	}
	// Without a Cyber pool, require positive model evidence before dispatch.
	if len(eligible) == 0 && eligibility.routing != nil {
		eligible = unknown
	}
	return filterCodexHTTPRequestInventory(inventory, eligible), eligible
}

func excludeCodexHTTPRequestAccountKeys(accounts, excluded []codex.AccountKey) []codex.AccountKey {
	if len(excluded) == 0 {
		return append([]codex.AccountKey(nil), accounts...)
	}
	set := make(map[codex.AccountKey]struct{}, len(excluded))
	for _, account := range excluded {
		set[account] = struct{}{}
	}
	filtered := make([]codex.AccountKey, 0, len(accounts))
	for _, account := range accounts {
		if _, unavailable := set[account]; !unavailable {
			filtered = append(filtered, account)
		}
	}
	return filtered
}

func mergeCodexHTTPRequestAccountKeys(left, right []codex.AccountKey) []codex.AccountKey {
	merged := append([]codex.AccountKey(nil), left...)
	seen := make(map[codex.AccountKey]struct{}, len(left)+len(right))
	for _, account := range left {
		seen[account] = struct{}{}
	}
	for _, account := range right {
		if _, duplicate := seen[account]; duplicate {
			continue
		}
		seen[account] = struct{}{}
		merged = append(merged, account)
	}
	return merged
}

func containsCodexHTTPRequestAccountKey(accounts []codex.AccountKey, target codex.AccountKey) bool {
	for _, account := range accounts {
		if account == target {
			return true
		}
	}
	return false
}

// planWebSocketPrewarm selects one memory-only account order. Prewarm carries
// no turn identity and therefore must not create or mutate durable lease state.
func (factory *CodexHTTPRequestPlanFactory) planWebSocketPrewarm(ctx context.Context, input CodexHTTPRequestPlanInput) (CodexFrozenDispatchPlan, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if factory == nil || factory.Inventory == nil {
		return CodexFrozenDispatchPlan{}, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanUnavailable, nil)
	}
	protocol, err := ParseCodexProtocolRequest(input.Encoded, "", nil)
	if err != nil {
		return CodexFrozenDispatchPlan{}, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanInspect, err)
	}
	protocol, err = validateCodexWSPrewarmRequest(input.Encoded, protocol)
	if err != nil {
		return CodexFrozenDispatchPlan{}, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanInspect, err)
	}
	inventory, err := factory.Inventory.List(ctx)
	if err != nil {
		return CodexFrozenDispatchPlan{}, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanInventory, err)
	}
	now := time.Now()
	if factory.Now != nil {
		now = factory.Now()
	}
	accounts := codexHTTPRequestPlanAccountKeys(inventory)
	caller, _ := runtimeCallerAuthority(ctx)
	cyberActive := factory.CyberEligibility != nil && protocol.CyberEnabled()
	decision, policyErr := factory.enforceRequestSessionPolicy(ctx, caller, protocol, accounts, factory.PinnedAccountKey, now)
	if policyErr != nil {
		return CodexFrozenDispatchPlan{}, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanDispatch, policyErr)
	}
	if decision.Status == PolicyDecisionSelected {
		inventory = filterCodexHTTPRequestInventory(inventory, decision.Allowed)
	}
	if cyberActive {
		inventory, decision.Allowed = filterCodexCyberInventory(factory.CyberEligibility, inventory, protocol)
		if len(inventory.Accounts) == 0 {
			return CodexFrozenDispatchPlan{}, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanDispatch, ErrCapabilityRouteUnavailable)
		}
	}
	defaultAccountKey := factory.DefaultAccountKey
	if (cyberActive || decision.daybreakBound) && !containsCodexHTTPRequestAccountKey(codexHTTPRequestPlanAccountKeys(inventory), defaultAccountKey) {
		defaultAccountKey = inventory.Accounts[0].Key
	}
	dispatch, err := factory.buildDispatch(ctx, CodexFrozenDispatchInput{
		Inventory:             inventory,
		Capacity:              factory.Capacity,
		Requirements:          codexHTTPRequestPlanRequirements(protocol),
		AccountValues:         decision.AccountValues,
		DefaultAccountKey:     defaultAccountKey,
		BoundAccountKey:       factory.PinnedAccountKey,
		avoidOverloadedRoutes: true,
		AcceptedRevision:      input.AcceptedRevision,
		Now:                   now,
	})
	if err != nil {
		return dispatch, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanDispatch, err)
	}
	if len(dispatch.Accounts()) == 0 {
		return dispatch, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanDispatch, dispatch.TerminalError())
	}
	return dispatch, nil
}

func (factory *CodexHTTPRequestPlanFactory) beginWebSocketPrewarm(input CodexHTTPRequestPlanInput) (CodexPrewarmReservation, error) {
	if factory == nil {
		return CodexPrewarmReservation{}, ErrCodexLeaseWriterUnavailable
	}
	coordinator, ok := factory.Routes.(*CodexContinuityCoordinator)
	if !ok || coordinator == nil || coordinator.prewarms == nil {
		return CodexPrewarmReservation{}, ErrCodexLeaseWriterUnavailable
	}
	protocol, err := ParseCodexProtocolRequest(input.Encoded, "", nil)
	if err != nil {
		return CodexPrewarmReservation{}, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanInspect, err)
	}
	protocol, err = validateCodexWSPrewarmRequest(input.Encoded, protocol)
	if err != nil {
		return CodexPrewarmReservation{}, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanInspect, err)
	}
	digest := sha256.Sum256(input.Encoded)
	return coordinator.prewarms.Create(protocol.Metadata.Metadata, hex.EncodeToString(digest[:]))
}

func (factory *CodexHTTPRequestPlanFactory) bindWebSocketPrewarm(reservation CodexPrewarmReservation, account codex.AccountKey, downstreamGeneration, upstreamGeneration uint64) (CodexPrewarmReservation, error) {
	if factory == nil {
		return CodexPrewarmReservation{}, ErrCodexLeaseWriterUnavailable
	}
	coordinator, ok := factory.Routes.(*CodexContinuityCoordinator)
	if !ok || coordinator == nil || coordinator.prewarms == nil || reservation.State != CodexPrewarmCreating {
		return CodexPrewarmReservation{}, ErrCodexLeaseWriterUnavailable
	}
	return coordinator.prewarms.BindSockets(reservation.Lane, account, downstreamGeneration, upstreamGeneration)
}

func (factory *CodexHTTPRequestPlanFactory) readyWebSocketPrewarm(reservation CodexPrewarmReservation, responseAnchor, turnState string) (CodexPrewarmReservation, error) {
	if factory == nil {
		return CodexPrewarmReservation{}, ErrCodexLeaseWriterUnavailable
	}
	coordinator, ok := factory.Routes.(*CodexContinuityCoordinator)
	if !ok || coordinator == nil || coordinator.prewarms == nil || reservation.State != CodexPrewarmBoundActive {
		return CodexPrewarmReservation{}, ErrCodexLeaseWriterUnavailable
	}
	return coordinator.prewarms.Ready(reservation.Lane, responseAnchor, turnState)
}

func (factory *CodexHTTPRequestPlanFactory) cancelWebSocketPrewarm(reservation CodexPrewarmReservation) error {
	if factory == nil {
		return ErrCodexLeaseWriterUnavailable
	}
	coordinator, ok := factory.Routes.(*CodexContinuityCoordinator)
	if !ok || coordinator == nil || coordinator.prewarms == nil || reservation.Lane == (LaneKey{}) || reservation.Correlation == "" {
		return ErrCodexLeaseWriterUnavailable
	}
	return coordinator.prewarms.cancel(reservation.Lane, reservation.Correlation)
}

func (factory *CodexHTTPRequestPlanFactory) adoptWebSocketPrewarm(ctx context.Context, input CodexHTTPRequestPlanInput, reservation CodexPrewarmReservation, revalidate CodexPrewarmAdoptionRevalidator) (CodexPreparedHTTPRequest, error) {
	var result CodexPreparedHTTPRequest
	if factory == nil {
		return result, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanUnavailable, nil)
	}
	runtime, ok := factory.Runtime.(codexWebSocketPrewarmRuntime)
	if factory.Inventory == nil || !ok || runtime == nil || reservation.State != CodexPrewarmReady || revalidate == nil {
		return result, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanUnavailable, nil)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	inspection, err := factory.inspect(ctx, input.Encoded, input.Headers)
	if err != nil {
		return result, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanInspect, err)
	}
	defer inspection.Release()
	protocol, err := inspection.Protocol()
	if err == nil {
		protocol, err = factory.restoreDaybreakForGoal(ctx, inspection, protocol)
	}
	if err != nil {
		return result, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanInspect, err)
	}
	metadata := protocol.Metadata.Metadata
	key := NewCodexLeaseKey(metadata)
	if !protocol.Metadata.Strong || key.Lane != reservation.Lane || protocol.PreviousResponseID != reservation.ResponseAnchor ||
		(metadata.RequestKind != CodexRequestTurn && !(metadata.RequestKind == CodexRequestCompaction && metadata.CompactionPhase == CodexCompactionPreTurn)) {
		return result, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanDispatch, ErrCodexContinuity)
	}
	inventory, err := factory.Inventory.List(ctx)
	if err != nil {
		return result, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanInventory, err)
	}
	accounts := codexHTTPRequestPlanAccountKeys(inventory)
	releasePlanning, err := factory.acquireRequestPlanning(ctx, key, accounts)
	if err != nil {
		return result, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanBegin, err)
	}
	defer releasePlanning()
	now := time.Now()
	if factory.Now != nil {
		now = factory.Now()
	}
	caller, _ := runtimeCallerAuthority(ctx)
	cyberActive := factory.CyberEligibility != nil && protocol.CyberEnabled()
	decision, err := factory.enforceRequestSessionPolicy(ctx, caller, protocol, accounts, reservation.AccountKey, now)
	if err != nil {
		emitCodexTrace(ctx, CodexTraceEvent{Phase: "pool_policy", Stage: "prewarm_adoption", Outcome: "error", Reason: string(codexRequestFailureReason(err)), AccountHint: codexTraceAccountHint(reservation.AccountKey)})
		return result, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanDispatch, err)
	}
	if decision.Status == PolicyDecisionSelected {
		inventory = filterCodexHTTPRequestInventory(inventory, decision.Allowed)
	}
	if cyberActive {
		inventory, decision.Allowed = filterCodexCyberInventory(factory.CyberEligibility, inventory, protocol)
		if !containsCodexHTTPRequestAccountKey(codexHTTPRequestPlanAccountKeys(inventory), reservation.AccountKey) {
			return result, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanDispatch, ErrCapabilityRouteUnavailable)
		}
	}
	dispatchInput := CodexFrozenDispatchInput{
		Inventory:         inventory,
		Capacity:          factory.Capacity,
		Requirements:      codexHTTPRequestPlanRequirements(protocol),
		AccountValues:     decision.AccountValues,
		DefaultAccountKey: factory.DefaultAccountKey,
		BoundAccountKey:   reservation.AccountKey,
		AcceptedRevision:  input.AcceptedRevision,
		Now:               now,
	}
	dispatch, err := factory.buildDispatch(ctx, dispatchInput)
	if err != nil {
		return result, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanDispatch, err)
	}
	dispatchAccounts := dispatch.Accounts()
	if len(dispatchAccounts) != 1 || dispatchAccounts[0].Choice().AccountKey != reservation.AccountKey {
		return result, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanDispatch, ErrCodexContinuity)
	}
	choice := dispatchAccounts[0].Choice()
	if factory.PinnedAccountKey == "" && len(inventory.Accounts) > 1 {
		resetPlan, err := factory.planAccountReset(ctx, dispatchInput, choice)
		if err != nil {
			return result, err
		}
		dispatch = dispatch.withAccountUnavailableResetCandidates(resetPlan, choice)
	}
	frozen, err := factory.freeze(ctx, inspection, choice)
	if err != nil {
		return result, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanFreeze, err)
	}
	httpSlots := CodexHTTPAttemptSlots(dispatch)
	slots := make([]CodexPrewarmAttemptSlot, len(httpSlots))
	for index, slot := range httpSlots {
		slots[index] = CodexPrewarmAttemptSlot{AccountKey: slot.AccountKey, CandidateID: slot.CandidateID, Kind: slot.Kind}
	}
	handle, err := runtime.adoptWebSocketPrewarmContext(ctx, accounts, CodexPrewarmAdoptionRequest{
		Key:                        key,
		Policy:                     factory.Authority,
		Choice:                     choice,
		AttemptSlots:               slots,
		RequestKind:                metadata.RequestKind,
		CompactionPhase:            metadata.CompactionPhase,
		Correlation:                reservation.Correlation,
		ResponseAnchor:             reservation.ResponseAnchor,
		TurnState:                  reservation.TurnState,
		ReservationGeneration:      reservation.Generation,
		DownstreamSocketGeneration: reservation.DownstreamSocketGeneration,
		UpstreamSocketGeneration:   reservation.UpstreamSocketGeneration,
		Revalidate:                 revalidate,
	})
	if err != nil || handle == nil {
		frozen.Release()
		return result, newCodexHTTPRequestPlanError(CodexHTTPRequestPlanBegin, err)
	}
	result.Dispatch = dispatch
	result.Frozen = frozen
	result.leaseHandle = handle
	result.Lifecycle = NewCodexHTTPRequestLifecycle(handle)
	factory.updateDaybreakSessionBinding(protocol, decision)
	result.receipt = factory.registerCodexTurnReceipt(protocol, decision, reservation.AccountKey, dispatchAccounts[0], codexNoAffinityShadowResult{Comparison: CodexTurnReceiptShadowNotApplicable})
	result.Lifecycle = wrapCodexTurnReceiptLifecycle(result.Lifecycle, result.receipt)
	return result, nil
}

func (factory *CodexHTTPRequestPlanFactory) enforceRequestSessionPolicy(ctx context.Context, caller RuntimeCallerAuthorityV1, protocol CodexProtocolRequest, accounts []codex.AccountKey, continuity codex.AccountKey, now time.Time) (SessionPolicyDecision, error) {
	if factory.CyberEligibility != nil && factory.SessionPolicy != nil && protocol.CyberEnabled() {
		return enforceSessionCyberPolicy(factory.SessionPolicy, caller, []byte(protocol.Metadata.Metadata.SessionID), protocol.routingCyberProgram(), accounts, continuity, now)
	}
	if protocol.CyberAccessProgram == "" && factory.DaybreakState != nil && factory.SessionPolicy != nil {
		decision, _ := factory.SessionPolicy.resolveCodexSession(protocol, nil)
		if decision.daybreakBound {
			enabled, _, err := factory.DaybreakState.Current(ctx, protocol.Metadata.Metadata.SessionID)
			if err == nil && !enabled {
				protocol.CyberAccessProgram = "standard"
			}
		}
	}
	return enforceSessionPolicy(factory.SessionPolicy, caller, protocol, accounts, continuity, now)
}

func (factory *CodexHTTPRequestPlanFactory) restoreDaybreakForGoal(ctx context.Context, inspection *CodexFrozenRequestInspection, protocol CodexProtocolRequest) (CodexProtocolRequest, error) {
	if factory.DaybreakState == nil || factory.SessionPolicy == nil || !protocol.Metadata.Strong ||
		protocol.Metadata.Metadata.RequestKind != CodexRequestTurn || protocol.routingCyberProgram() != "" {
		return protocol, nil
	}
	decision, _ := factory.SessionPolicy.resolveCodexSession(protocol, nil)
	if !decision.daybreakBound || !isExplicitDaybreakProgramme(decision.daybreakProgramme) {
		return protocol, nil
	}
	enabled, goalActive, err := factory.DaybreakState.Current(ctx, protocol.Metadata.Metadata.SessionID)
	if err != nil || !enabled || !goalActive {
		return protocol, nil
	}
	if err := inspection.restoreDaybreak(decision.daybreakProgramme); err != nil {
		return protocol, err
	}
	return inspection.Protocol()
}

func (factory *CodexHTTPRequestPlanFactory) updateDaybreakSessionBinding(protocol CodexProtocolRequest, decision SessionPolicyDecision) {
	if factory.SessionPolicy == nil || factory.CyberEligibility == nil || factory.CyberEligibility.routing == nil ||
		!protocol.Metadata.Strong || protocol.Metadata.Metadata.RequestKind != CodexRequestTurn {
		return
	}
	var poolID PoolID
	switch {
	case protocol.CyberAccessProgram == "standard":
	case isExplicitDaybreakProgramme(protocol.CyberAccessProgram) && decision.Status == PolicyDecisionSelected:
		poolID = decision.PoolID
	default:
		return
	}
	routing := factory.CyberEligibility.routing
	changed, err := routing.updateDaybreakSessionBinding([]byte(protocol.Metadata.Metadata.SessionID), poolID, protocol.CyberAccessProgram)
	if err != nil {
		fmt.Fprintln(os.Stderr, "cq: failed to update Daybreak session binding")
	} else if changed {
		factory.SessionPolicy.Replace(routing.Current())
	}
}

const codexGPT56PromptCacheFairnessFloor = 30 * time.Minute

func codexHTTPRequestTaskAffinityAccounts(snapshot CodexLeaseRouteSnapshot, protocol CodexProtocolRequest, now time.Time) (codex.AccountKey, codex.AccountKey, error) {
	affinityPresent := snapshot.AffinityPresent || snapshot.AffinityAccountKey != ""
	if codexHTTPRequestPortableRequiredAffinity(snapshot, protocol) {
		if snapshot.AffinityAccountKey == "" {
			return "", "", ErrCodexLeaseAuthorityMismatch
		}
		return snapshot.AffinityAccountKey, "", nil
	}
	requiresContinuity := snapshot.BoundRequiresAccount || snapshot.AffinityRequiresAccount || protocol.PreviousResponseID != "" || protocol.HasTurnState
	if requiresContinuity {
		account := snapshot.BoundAccountKey
		if account == "" {
			account = snapshot.AffinityAccountKey
		}
		if account == "" {
			return "", "", ErrCodexLeaseAuthorityMismatch
		}
		return "", account, nil
	}
	if !affinityPresent {
		return "", "", nil
	}
	if codexGPT56PromptCacheFairnessEligible(snapshot.AffinityEffectiveModel, snapshot.AffinityCacheAdmittedAt, now) {
		return "", "", nil
	}
	if snapshot.AffinityAccountKey == "" {
		return "", "", nil
	}
	return snapshot.AffinityAccountKey, "", nil
}

func codexHTTPRequestPortableRequiredAffinity(snapshot CodexLeaseRouteSnapshot, protocol CodexProtocolRequest) bool {
	return snapshot.Classification == CodexRestoredLaneUnseen && snapshot.AffinityRequiresAccount &&
		codexHTTPRequestAccountUnavailablePortable(protocol)
}

func codexAuthenticatedCallerMapping(inventory codex.Inventory, caller RuntimeCallerAuthorityV1, identity string) (codex.AccountKey, bool) {
	if caller.Domain != NormalCallerCodex {
		return "", false
	}
	parts := strings.Split(identity, "\x00")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return "", false
	}
	accountKey := codex.AccountKey(parts[0])
	candidateID := codex.CandidateID(parts[1])
	for _, account := range inventory.Accounts {
		if account.Key != accountKey || !account.Routable {
			continue
		}
		for _, candidate := range account.Candidates {
			if candidate.Ref.AccountKey == accountKey && candidate.Ref.CandidateID == candidateID && candidate.Routable && !candidate.DispatchBlocked {
				if account.Unstable {
					return "", true
				}
				return accountKey, true
			}
		}
	}
	return "", false
}

func codexGPT56PromptCacheModel(model string) bool {
	return ParseModel(model) == "gpt-5.6-sol"
}

func codexGPT56PromptCacheFairnessEligible(model string, admittedAt, now time.Time) bool {
	return codexGPT56PromptCacheModel(model) && !admittedAt.IsZero() && !now.Before(admittedAt) && !now.Before(admittedAt.Add(codexGPT56PromptCacheFairnessFloor))
}

func codexHTTPRequestPlanRequirements(protocol CodexProtocolRequest) CodexRouteRequirements {
	requirements := CodexRouteRequirements{RequestedModel: protocol.Model}
	metadata := protocol.Metadata.Metadata
	if metadata.RequestKind == CodexRequestCompaction && metadata.CompactionPhase == CodexCompactionPreTurn {
		requirements.RequiredModels = []string{"gpt-5.4", codexSparkModel}
	}
	return requirements
}

func (factory *CodexHTTPRequestPlanFactory) inspect(ctx context.Context, encoded []byte, headers http.Header) (*CodexFrozenRequestInspection, error) {
	if factory.operations.inspect != nil {
		return factory.operations.inspect(ctx, encoded, headers)
	}
	return InspectCodexNativeRequest(ctx, encoded, headers)
}

func deleteCodexTurnStateHeader(headers http.Header) {
	for name := range headers {
		if strings.EqualFold(name, "X-Codex-Turn-State") {
			delete(headers, name)
		}
	}
}

func (factory *CodexHTTPRequestPlanFactory) acquireRequestPlanning(ctx context.Context, key LeaseKey, accounts []codex.AccountKey) (func(), error) {
	release, _, err := factory.acquireRequestPlanningWithEvidence(ctx, key, accounts, CodexLeaseRequestEvidence{}, nil)
	return release, err
}

func (factory *CodexHTTPRequestPlanFactory) observeRequestIngressContinuity(ctx context.Context, key LeaseKey, evidence CodexLeaseRequestEvidence) (*codexLeaseIngressContinuityBinding, error) {
	if waiter, ok := factory.Runtime.(codexHTTPRequestPlanRuntimeIngressWaiter); ok {
		return waiter.observeRequestIngressContinuityContext(ctx, key, factory.Authority, evidence)
	}
	return nil, nil
}

func (factory *CodexHTTPRequestPlanFactory) acquireRequestPlanningWithEvidence(ctx context.Context, key LeaseKey, accounts []codex.AccountKey, evidence CodexLeaseRequestEvidence, observation *codexLeaseIngressContinuityBinding) (func(), *codexLeaseIngressContinuityClaim, error) {
	if waiter, ok := factory.Runtime.(codexHTTPRequestPlanRuntimeIngressWaiter); ok {
		ingress, release, err := waiter.acquireRequestPlanningWithContinuityContext(ctx, key, accounts, factory.Authority, evidence, observation)
		if err != nil {
			return nil, nil, err
		}
		if release == nil {
			return nil, nil, ErrCodexLeaseWriterUnavailable
		}
		return release, ingress, nil
	}
	waiter, ok := factory.Runtime.(codexHTTPRequestPlanRuntimeWaiter)
	if !ok {
		return func() {}, nil, nil
	}
	release, err := waiter.AcquireRequestPlanningContext(ctx, key, accounts, factory.Authority)
	if err != nil {
		return nil, nil, err
	}
	if release == nil {
		return nil, nil, ErrCodexLeaseWriterUnavailable
	}
	return release, nil, nil
}

func (factory *CodexHTTPRequestPlanFactory) acquireOrConsumeRequestPlanning(ctx context.Context, key LeaseKey, accounts []codex.AccountKey, evidence CodexLeaseRequestEvidence, observation *codexLeaseIngressContinuityBinding, retained *codexHTTPRequestPlanningGuard) (func(), *codexLeaseIngressContinuityClaim, error) {
	if retained != nil {
		return retained.consume(factory, key)
	}
	return factory.acquireRequestPlanningWithEvidence(ctx, key, accounts, evidence, observation)
}

func (factory *CodexHTTPRequestPlanFactory) buildDispatch(ctx context.Context, input CodexFrozenDispatchInput) (CodexFrozenDispatchPlan, error) {
	if factory.operations.buildDispatch != nil {
		return factory.operations.buildDispatch(ctx, input)
	}
	return BuildCodexFrozenDispatchPlan(ctx, input)
}

func (factory *CodexHTTPRequestPlanFactory) freeze(ctx context.Context, inspection *CodexFrozenRequestInspection, choice RouteChoice) (*CodexFrozenRequest, error) {
	if factory.operations.freeze != nil {
		return factory.operations.freeze(ctx, inspection, choice, factory.Headroom, factory.HeadroomMode)
	}
	return inspection.Freeze(ctx, choice, factory.Headroom, factory.HeadroomMode)
}

func codexHTTPRequestPlanAccountKeys(inventory codex.Inventory) []codex.AccountKey {
	accounts := make([]codex.AccountKey, 0, len(inventory.Accounts))
	for _, account := range inventory.Accounts {
		if account.Key == "" {
			continue
		}
		accounts = append(accounts, account.Key)
	}
	return accounts
}

func cloneCodexHTTPRequestPlanProvisional(source map[codex.AccountKey]int) map[codex.AccountKey]int {
	if source == nil {
		return nil
	}
	clone := make(map[codex.AccountKey]int, len(source))
	for account, count := range source {
		clone[account] = count
	}
	return clone
}

func codexHTTPRequestLeasePlan(key LeaseKey, accounts []codex.AccountKey, authority CodexLeaseAuthorityPolicy, protocol CodexProtocolRequest, choice RouteChoice, dispatch CodexFrozenDispatchPlan, expected *CodexLeaseBoundExpectation, requiresAccountContinuity, authenticatedCallerContinuity bool, dispatchPermitDigest string, quotaExhaustionProbe bool) CodexLeaseRequestPlan {
	httpSlots := CodexHTTPAttemptSlots(dispatch)
	slots := make([]CodexLeaseAttemptSlotPlan, len(httpSlots))
	for index, slot := range httpSlots {
		slots[index] = CodexLeaseAttemptSlotPlan{
			AccountKey:  slot.AccountKey,
			CandidateID: string(slot.CandidateID),
			Kind:        slot.Kind,
		}
	}
	metadata := protocol.Metadata.Metadata
	var expectedClone *CodexLeaseBoundExpectation
	if expected != nil {
		clone := *expected
		expectedClone = &clone
	}
	return CodexLeaseRequestPlan{
		Key:                           key,
		Accounts:                      append([]codex.AccountKey(nil), accounts...),
		Authority:                     cloneCodexLeaseAuthorityPolicy(authority),
		RequestKind:                   metadata.RequestKind,
		CompactionPhase:               metadata.CompactionPhase,
		RequestedModel:                protocol.Model,
		EffectiveModel:                choice.EffectiveModel,
		RequiredBuckets:               append([]CapacityBucket(nil), choice.RequiredBuckets...),
		Slots:                         slots,
		InitialSlot:                   1,
		ExpectedBound:                 expectedClone,
		RequiresAccountContinuity:     requiresAccountContinuity,
		authenticatedCallerContinuity: authenticatedCallerContinuity,
		DispatchPermitDigest:          dispatchPermitDigest,
		QuotaExhaustionProbe:          quotaExhaustionProbe,
		Evidence:                      codexLeaseRequestEvidenceFromProtocol(protocol),
	}
}

func codexLeaseRequestEvidenceFromProtocol(protocol CodexProtocolRequest) CodexLeaseRequestEvidence {
	return CodexLeaseRequestEvidence{
		PreviousResponseID: protocol.PreviousResponseID,
		TurnState:          protocol.TurnState,
		HasTurnState:       protocol.HasTurnState,
		HasEncryptedState:  protocol.HasEncryptedState,
	}
}

func codexHTTPRequestExpectedBoundMatchesSnapshot(expected *CodexLeaseBoundExpectation, snapshot CodexLeaseRouteSnapshot) bool {
	if expected == nil {
		return true
	}
	return snapshot.Classification == CodexRestoredLaneCurrent &&
		snapshot.BoundIdentity == expected.Identity &&
		snapshot.BoundAccountKey == expected.AccountKey &&
		snapshot.BoundRecordGeneration == expected.RecordGeneration
}
