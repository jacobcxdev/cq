package main

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"time"

	"github.com/jacobcxdev/cq/internal/app"
	"github.com/jacobcxdev/cq/internal/fsutil"
	codex "github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/quota"
	"github.com/jacobcxdev/cq/internal/resetcoord"
	"github.com/jacobcxdev/cq/internal/userdirs"
)

const sharedResetViewFile = "codex-reset-shared-view.json"

type sharedResetRuntime struct {
	client     *resetcoord.Client
	instanceID string
	identity   func(context.Context) (*resetcoord.IdentityMap, error)
	identify   func(context.Context, app.CodexSharedResetRequest) (resetcoord.GrantRef, error)
	revision   func() (uint64, error)
}

func (r sharedResetRuntime) Reserve(ctx context.Context, input app.CodexSharedResetRequest) (app.CodexSharedResetReservation, error) {
	var empty app.CodexSharedResetReservation
	ref, err := r.identify(ctx, input)
	if err != nil {
		return empty, err
	}
	view, err := r.client.Read(ctx, "")
	if err != nil {
		return empty, err
	}
	revision, err := r.revision()
	if err != nil {
		return empty, err
	}
	if view.State.InstanceID != r.instanceID || view.State.Plan == nil || view.State.Plan.Revision != revision {
		return empty, errors.New("shared reset plan changed before reservation")
	}
	requestID := "cq-reset-shared-v1-" + ref.Grant
	claim, err := r.client.Reserve(ctx, resetcoord.ReserveRequest{
		Revision: revision, Account: ref.Account, Grant: ref.Grant, RequestID: requestID,
	})
	if err != nil {
		return empty, err
	}
	if claim.Account != ref.Account || claim.Grant != ref.Grant || claim.RequestID != requestID ||
		claim.State != resetcoord.Reserved || claim.Device != view.State.Device || claim.ResetAt != input.WeeklyResetAt.Unix() {
		return empty, errors.New("shared reset reservation does not match this request")
	}
	return app.CodexSharedResetReservation{ClaimID: claim.ID, RequestID: requestID, AuthorityID: r.instanceID}, nil
}

func (r sharedResetRuntime) Arm(ctx context.Context, reservation app.CodexSharedResetReservation, input app.CodexSharedResetRequest) error {
	if reservation.AuthorityID != r.instanceID || r.instanceID == "" {
		return errors.New("shared reset claim belongs to another coordinator")
	}
	ref, err := r.identify(ctx, input)
	if err != nil {
		return err
	}
	claim, err := r.client.Arm(ctx, resetcoord.ArmRequest{
		ClaimID: reservation.ClaimID, ResetAt: input.WeeklyResetAt.Unix(),
		Remaining: input.WeeklyRemaining, ObservedAt: input.ObservedAt.Unix(),
	})
	if err != nil {
		return err
	}
	if claim.ID != reservation.ClaimID || claim.RequestID != reservation.RequestID || claim.State != resetcoord.Armed ||
		claim.Account != ref.Account || claim.Grant != ref.Grant || claim.ResetAt != input.WeeklyResetAt.Unix() {
		return errors.New("shared reset coordinator did not arm this claim")
	}
	return nil
}

func (r sharedResetRuntime) Complete(ctx context.Context, reservation app.CodexSharedResetReservation, result app.CodexSharedResetOutcome) error {
	if reservation.AuthorityID != r.instanceID || r.instanceID == "" {
		return errors.New("shared reset claim belongs to another coordinator")
	}
	request := resetcoord.CompleteRequest{ClaimID: reservation.ClaimID, Outcome: resetcoord.Indeterminate}
	switch result.Outcome {
	case codex.ConsumeReset:
		request.Outcome = resetcoord.Applied
		if !result.WeeklyResetAt.IsZero() {
			request.ResetAt = result.WeeklyResetAt.Unix()
		}
	case codex.ConsumeAlreadyRedeemed:
		if !result.WeeklyResetAt.IsZero() {
			request.Outcome = resetcoord.Applied
			request.ResetAt = result.WeeklyResetAt.Unix()
		}
	case codex.ConsumeNothingToReset, codex.ConsumeNoCredit:
		request.Outcome = resetcoord.NotApplied
	}
	claim, err := r.client.Complete(ctx, request)
	if err != nil {
		return err
	}
	if claim.ID != reservation.ClaimID || claim.RequestID != reservation.RequestID || claim.Outcome != request.Outcome {
		return errors.New("shared reset coordinator did not record this outcome")
	}
	return nil
}

func (r sharedResetRuntime) Inspect(ctx context.Context, reservation app.CodexSharedResetReservation) (app.CodexSharedResetClaimStatus, error) {
	var status app.CodexSharedResetClaimStatus
	if reservation.AuthorityID != r.instanceID || r.instanceID == "" {
		return status, errors.New("shared reset claim belongs to another coordinator")
	}
	view, err := r.client.Read(ctx, "")
	if err != nil {
		return status, err
	}
	if view.State.InstanceID != r.instanceID {
		return status, errors.New("shared reset coordinator identity changed")
	}
	for _, claim := range view.State.Claims {
		if claim.ID != reservation.ClaimID {
			continue
		}
		if claim.RequestID != reservation.RequestID {
			return status, errors.New("shared reset claim identity changed")
		}
		switch claim.Outcome {
		case resetcoord.Applied:
			status.Outcome = codex.ConsumeReset
			if claim.ResultResetAt > 0 {
				status.WeeklyResetAt = time.Unix(claim.ResultResetAt, 0).UTC()
			}
		case resetcoord.NotApplied:
			status.Outcome = codex.ConsumeNothingToReset
		case resetcoord.Indeterminate:
			status.Active = true
		default:
			status.Active = claim.State == resetcoord.Armed ||
				claim.State == resetcoord.Reserved && claim.ExpiresAt > view.State.Now
		}
		break
	}
	return status, nil
}

func (r sharedResetRuntime) ObserveRecovery(ctx context.Context, accounts []codex.AccountKey, since time.Time) ([]app.CodexSharedResetPeerClaim, error) {
	if r.identity == nil {
		return nil, errors.New("shared reset account mapping unavailable")
	}
	ids, err := r.identity(ctx)
	if err != nil {
		return nil, err
	}
	eligible := make(map[string]codex.AccountKey, len(accounts))
	for _, key := range accounts {
		if opaque, ok := ids.Account(key); ok {
			eligible[opaque] = key
		}
	}
	view, err := r.client.Read(ctx, "")
	if err != nil {
		return nil, err
	}
	if view.State.InstanceID != r.instanceID {
		return nil, errors.New("shared reset coordinator identity changed")
	}
	var claims []app.CodexSharedResetPeerClaim
	for _, claim := range view.State.Claims {
		key, wanted := eligible[claim.Account]
		if !wanted || claim.Device == view.State.Device {
			continue
		}
		active := claim.State == resetcoord.Armed || claim.State == resetcoord.ClaimIndeterminate ||
			claim.State == resetcoord.Reserved && claim.ExpiresAt > view.State.Now
		recent := claim.Outcome == resetcoord.Applied && claim.CompletedAt >= since.Unix() && claim.ResultResetAt > claim.ResetAt
		if !active && !recent {
			continue
		}
		peer := app.CodexSharedResetPeerClaim{
			AccountKey: key, RequestID: claim.RequestID, Active: active,
			BeforeResetAt: time.Unix(claim.ResetAt, 0).UTC(),
		}
		if recent {
			peer.WeeklyResetAt = time.Unix(claim.ResultResetAt, 0).UTC()
		}
		claims = append(claims, peer)
	}
	return claims, nil
}

func sharedResetSchedule(fs fsutil.DurableFileSystem, roots userdirs.Roots) *codex.ResetAutomationStore {
	return codex.NewResetAutomationStore(fs, filepath.Join(roots.State, sharedResetViewFile))
}

func bindSharedResetRuntime(service *app.CodexResetApp, fs fsutil.DurableFileSystem, roots userdirs.Roots, inventory codex.CredentialInventory) error {
	service.BeginLocalResetAuthority = func() (func(), error) {
		lock, err := lockSharedResetAuthority(roots)
		if err != nil {
			return nil, err
		}
		current, err := loadSharedResetConfig(roots)
		if err != nil || current != nil && current.Mode == sharedResetActive {
			_ = lock.Close()
			return nil, errSharedResetAuthorityUnavailable
		}
		return func() { _ = lock.Close() }, nil
	}
	cfg, err := loadSharedResetConfig(roots)
	if err != nil || cfg == nil {
		return err
	}
	key, err := cfg.Key()
	if err != nil {
		return err
	}
	client, err := cfg.Client(&http.Client{})
	if err != nil {
		return err
	}
	identity := func(ctx context.Context) (*resetcoord.IdentityMap, error) {
		snapshot, err := inventory.List(ctx)
		if err != nil {
			return nil, err
		}
		return resetcoord.NewInventoryIdentityMap(key, snapshot)
	}
	service.SharedPlanning = app.NewCodexSharedPlanning(client, identity)
	service.SharedPlanning.View = sharedResetSchedule(fs, roots)
	if cfg.Mode == sharedResetActive {
		service.Schedule = service.SharedPlanning.View
		service.SharedReset = sharedResetRuntime{
			client:     client,
			instanceID: cfg.InstanceID,
			identity:   identity,
			revision: func() (uint64, error) {
				state, err := service.Schedule.Load()
				if err != nil {
					return 0, err
				}
				if state.SharedPlan == nil || state.SharedPlan.At(time.Now()).State != "current" {
					return 0, errors.New("no fresh shared reset plan")
				}
				return state.SharedPlan.Revision, nil
			},
			identify: func(ctx context.Context, request app.CodexSharedResetRequest) (resetcoord.GrantRef, error) {
				current, err := loadSharedResetConfig(roots)
				if err != nil || current == nil || *current != *cfg {
					return resetcoord.GrantRef{}, errSharedResetAuthorityUnavailable
				}
				ids, err := identity(ctx)
				if err != nil {
					return resetcoord.GrantRef{}, err
				}
				account, ok := ids.Account(request.AccountKey)
				if !ok {
					return resetcoord.GrantRef{}, errors.New("account is unavailable in the shared reset portfolio")
				}
				grant, err := ids.Grant(request.AccountKey, request.CreditID)
				return resetcoord.GrantRef{Account: account, Grant: grant}, err
			},
		}
	}
	return nil
}

func loadSharedResetReportStatus(now time.Time) *quota.SharedResetPlanStatus {
	roots, err := userdirs.Default()
	if err != nil {
		return nil
	}
	cfg, err := loadSharedResetConfig(roots)
	if err == nil && cfg == nil {
		return nil
	}
	state, err := sharedResetSchedule(fsutil.OSFileSystem{}, roots).Load()
	status := quota.SharedResetPlanStatus{}
	if err == nil && state.SharedPlan != nil {
		status = *state.SharedPlan
	}
	status.Shadow = cfg != nil && cfg.Mode == sharedResetShadow
	status = status.At(now)
	return &status
}
