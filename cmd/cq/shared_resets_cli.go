package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/charmbracelet/x/term"
	"github.com/jacobcxdev/cq/internal/fsutil"
	codex "github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/quota"
	"github.com/jacobcxdev/cq/internal/resetcoord"
	"github.com/jacobcxdev/cq/internal/userdirs"
)

type sharedResetCmd struct {
	Status   struct{} `cmd:"" help:"Show private shared reset status"`
	Accounts struct{} `cmd:"" help:"List opaque account identifiers for an invitation"`
	Enrol    struct {
		Endpoint string `arg:"" help:"HTTPS coordinator origin"`
	} `cmd:"" help:"Enrol this device in shadow mode"`
	Activate    struct{} `cmd:"" help:"Cut over this device from paused local execution"`
	ImportLocal struct{} `cmd:"" help:"Import this device’s paused local reset policy"`
	Invite      struct {
		Endpoint      string   `arg:"" help:"HTTPS coordinator origin"`
		Device        string   `arg:"" help:"Unique device name"`
		Accounts      []string `arg:"" optional:"" help:"Opaque accounts this device may execute for"`
		Preferred     bool     `help:"Prefer this device for planning"`
		CanEditPolicy bool     `help:"Allow this device to edit shared reset policy"`
	} `cmd:"" help:"Create a one-use device invitation"`
	Expand struct {
		Endpoint   string   `arg:"" help:"HTTPS coordinator origin"`
		InstanceID string   `arg:"" help:"Exact coordinator instance from shared status"`
		Accounts   []string `arg:"" help:"All existing and new opaque account identifiers"`
	} `cmd:"" help:"Authorise additional accounts on a paused coordinator"`
	Revoke struct {
		Endpoint string `arg:"" help:"HTTPS coordinator origin"`
		Device   string `arg:"" help:"Device name to revoke"`
	} `cmd:"" help:"Revoke a device using operator credentials"`
	Retire struct {
		Endpoint   string `arg:"" help:"HTTPS coordinator origin"`
		InstanceID string `arg:"" help:"Exact coordinator instance from shared status"`
	} `cmd:"" help:"Permanently retire a paused coordinator, using operator credentials"`
	Leave  struct{} `cmd:"" help:"Return to paused local resets after coordinator retirement"`
	Enable struct {
		AutoEnrol bool `help:"Permit the planner to use newly observed grants"`
	} `cmd:"" help:"Enable execution on the shared coordinator"`
	Pause       struct{}            `cmd:"" help:"Pause shared reset execution"`
	Allow       sharedResetGrantCmd `cmd:"" help:"Authorise a specific observed grant"`
	Hold        sharedResetGrantCmd `cmd:"" help:"Hold a shared reset grant"`
	ReleaseHold sharedResetGrantCmd `cmd:"" help:"Remove a shared grant hold"`
	Pin         struct {
		sharedResetGrantCmd
		At string `required:"" help:"Pinned redemption time in RFC3339"`
	} `cmd:"" help:"Pin a shared grant to a time"`
}

type sharedResetGrantCmd struct {
	Account string `arg:"" help:"Opaque account identifier"`
	Grant   string `arg:"" help:"Opaque grant identifier"`
}

func (cmd sharedResetGrantCmd) ref() resetcoord.GrantRef {
	return resetcoord.GrantRef{Account: cmd.Account, Grant: cmd.Grant}
}

func sharedResetSecret(input *bufio.Reader, prompt string) ([]byte, error) {
	if term.IsTerminal(os.Stdin.Fd()) {
		fmt.Fprintf(os.Stderr, "%s: ", prompt)
		secret, err := term.ReadPassword(os.Stdin.Fd())
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return nil, errors.New("could not read shared reset secret")
		}
		if len(secret) == 0 || len(secret) > 512 {
			clear(secret)
			return nil, errors.New("invalid shared reset secret length")
		}
		return secret, nil
	}
	line, err := input.ReadSlice('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, errors.New("could not read shared reset secret")
	}
	secret := []byte(strings.TrimSpace(string(line)))
	clear(line)
	if len(secret) == 0 || len(secret) > 512 {
		clear(secret)
		return nil, errors.New("invalid shared reset secret length")
	}
	return secret, nil
}

func runSharedResetCommand(ctx context.Context, command string, cmd sharedResetCmd, jsonOutput bool) error {
	roots, err := userdirs.Default()
	if err != nil {
		return err
	}
	input := bufio.NewReaderSize(os.Stdin, 1024)
	var cfg *sharedResetConfig
	// An operator can recover or retire a coordinator from any device,
	// even if that machine's own enrolled credential store is damaged.
	if command != "expand <endpoint> <instance-id> <accounts>" && command != "retire <endpoint> <instance-id>" && command != "revoke <endpoint> <device>" &&
		command != "invite <endpoint> <device>" && command != "invite <endpoint> <device> <accounts>" {
		cfg, err = readSharedResetConfigState(roots, command == "activate", command == "leave")
		if err != nil {
			return err
		}
	}
	switch command {
	case "invite <endpoint> <device>", "invite <endpoint> <device> <accounts>":
		if jsonOutput {
			return errors.New("device invitations are available only as text")
		}
		admin, err := sharedResetSecret(input, "Coordinator operator credential")
		if err != nil {
			return err
		}
		defer clear(admin)
		c, err := resetcoord.New(cmd.Invite.Endpoint, string(admin), nil)
		if err != nil {
			return err
		}
		for _, account := range cmd.Invite.Accounts {
			if !sharedOpaqueID(account) {
				return errors.New("invalid opaque account identifier")
			}
		}
		if len(cmd.Invite.Accounts) == 0 {
			return errors.New("invite requires one or more opaque accounts from `cq codex resets shared accounts`")
		}
		invitation, err := c.Invite(ctx, resetcoord.InviteRequest{Device: cmd.Invite.Device, Accounts: cmd.Invite.Accounts, Preferred: cmd.Invite.Preferred, CanEditPolicy: cmd.Invite.CanEditPolicy})
		if err != nil {
			return err
		}
		fmt.Fprintf(os.Stdout, "One-use invitation for %s, expires %s\n%s\n", cmd.Invite.Device, time.Unix(invitation.ExpiresAt, 0).UTC().Format(time.RFC3339), invitation.Code)
		return nil
	case "expand <endpoint> <instance-id> <accounts>":
		for _, account := range cmd.Expand.Accounts {
			if !sharedOpaqueID(account) {
				return errors.New("invalid opaque account identifier")
			}
		}
		admin, err := sharedResetSecret(input, "Coordinator operator credential")
		if err != nil {
			return err
		}
		defer clear(admin)
		c, err := resetcoord.New(cmd.Expand.Endpoint, string(admin), nil)
		if err != nil {
			return err
		}
		if err := c.Expand(ctx, cmd.Expand.InstanceID, cmd.Expand.Accounts); err != nil {
			return err
		}
		if jsonOutput {
			return json.NewEncoder(os.Stdout).Encode(map[string]string{"expanded_instance": cmd.Expand.InstanceID})
		}
		fmt.Fprintln(os.Stdout, "Shared accounts expanded. Waiting for all devices to confirm. Execution remains paused.")
		return nil
	case "revoke <endpoint> <device>":
		admin, err := sharedResetSecret(input, "Coordinator operator credential")
		if err != nil {
			return err
		}
		defer clear(admin)
		c, err := resetcoord.New(cmd.Revoke.Endpoint, string(admin), nil)
		if err != nil {
			return err
		}
		if _, err := c.Revoke(ctx, cmd.Revoke.Device); err != nil {
			return err
		}
		if jsonOutput {
			return json.NewEncoder(os.Stdout).Encode(map[string]string{"revoked": cmd.Revoke.Device})
		}
		fmt.Fprintln(os.Stdout, "Revoked device", cmd.Revoke.Device)
		return nil
	case "retire <endpoint> <instance-id>":
		admin, err := sharedResetSecret(input, "Coordinator operator credential")
		if err != nil {
			return err
		}
		defer clear(admin)
		c, err := resetcoord.New(cmd.Retire.Endpoint, string(admin), nil)
		if err != nil {
			return err
		}
		retired, err := c.Retire(ctx, cmd.Retire.InstanceID)
		if err != nil {
			return err
		}
		if jsonOutput {
			return json.NewEncoder(os.Stdout).Encode(map[string]string{"retired_instance": retired.InstanceID})
		}
		fmt.Fprintln(os.Stdout, "Retired coordinator instance", retired.InstanceID)
		return nil
	case "accounts":
		var key []byte
		if cfg != nil {
			key, err = cfg.Key()
		} else {
			var encoded []byte
			encoded, err = sharedResetSecret(input, "Shared portfolio identity key")
			if err == nil {
				key, err = (sharedResetConfig{IdentityKey: string(encoded)}).Key()
			}
			clear(encoded)
		}
		if err != nil {
			return err
		}
		defer clear(key)
		return withCodexResetsDependencies(ctx, func(deps codexResetsDependencies) error {
			snapshot, err := deps.App.Backend.Snapshot(ctx)
			if err != nil {
				return err
			}
			ids, err := resetcoord.NewIdentityMap(key, snapshot.Inventory.Accounts)
			if err != nil {
				return err
			}
			type accountView struct {
				Account string `json:"account"`
				Label   string `json:"label"`
			}
			accounts := []accountView{}
			for _, a := range snapshot.Accounts {
				if id, ok := ids.Account(a.AccountKey); ok {
					accounts = append(accounts, accountView{Account: id, Label: a.Email})
				}
			}
			if jsonOutput {
				return json.NewEncoder(os.Stdout).Encode(accounts)
			}
			for _, a := range accounts {
				fmt.Fprintln(os.Stdout, a.Account, a.Label)
			}
			return nil
		})
	case "enrol <endpoint>":
		return enrolSharedResetDevice(ctx, roots, cfg, cmd.Enrol.Endpoint, input, jsonOutput)
	case "status":
		return showSharedResetStatus(ctx, cfg, jsonOutput)
	}
	if cfg == nil {
		return errors.New("enrol this device in shared resets first")
	}
	c, err := cfg.Client(nil)
	if err != nil {
		return err
	}
	shared, err := c.Read(ctx, "")
	if err != nil {
		return err
	}
	if command == "leave" {
		if err := leaveSharedResetConfig(ctx, roots, *cfg, shared.State); err != nil {
			return err
		}
		if jsonOutput {
			return json.NewEncoder(os.Stdout).Encode(map[string]string{"mode": "local"})
		}
		fmt.Fprintln(os.Stdout, "Returned to paused local reset scheduling. Restart the CQ service to load local mode.")
		return nil
	}
	if command == "activate" {
		if shared.State.RosterMismatch {
			return errors.New("shared reset planning requires identical accounts on every device")
		}
		if cfg.Mode != sharedResetActive && shared.State.Policy.Enabled {
			return errors.New("pause shared execution before enrolling this device into execution")
		}
		if err := activateSharedResetConfig(ctx, roots); err != nil {
			return err
		}
		if _, err := c.Activate(ctx); err != nil {
			return fmt.Errorf("local shared authority is durable; rerun activate to acknowledge it to the coordinator: %w", err)
		}
		if jsonOutput {
			return json.NewEncoder(os.Stdout).Encode(map[string]string{"mode": sharedResetActive})
		}
		fmt.Fprintln(os.Stdout, "Shared reset authority selected. Restart the CQ service to load it before enabling shared execution.")
		return nil
	}
	if command == "import-local" {
		return importLocalSharedResetPolicy(ctx, roots, cfg, c, shared.State.Policy, jsonOutput)
	}
	if cfg.Mode != sharedResetActive {
		return errors.New("activate shared mode on this device before editing shared policy")
	}
	p := shared.State.Policy
	var ref resetcoord.GrantRef
	var at time.Time
	switch command {
	case "allow <account> <grant>":
		command, ref = "allow", cmd.Allow.ref()
	case "hold <account> <grant>":
		command, ref = "hold", cmd.Hold.ref()
	case "release-hold <account> <grant>":
		command, ref = "release-hold", cmd.ReleaseHold.ref()
	case "pin <account> <grant>":
		command, ref = "pin", cmd.Pin.ref()
		at, err = time.Parse(time.RFC3339, cmd.Pin.At)
		if err != nil {
			return errors.New("pin time must use RFC3339")
		}
	case "enable":
		if cmd.Enable.AutoEnrol {
			p.AutoEnrol = true
		}
	case "pause":
	default:
		return errors.New("unknown shared reset operation")
	}
	if err := changeSharedResetPolicy(&p, command, ref, at); err != nil {
		return err
	}
	next, err := c.EditPolicy(ctx, p)
	if err != nil {
		return err
	}
	if jsonOutput {
		return json.NewEncoder(os.Stdout).Encode(next.Policy)
	}
	fmt.Fprintf(os.Stdout, "Shared reset policy revision %d saved.\n", next.Policy.Revision)
	return nil
}

func enrolSharedResetDevice(ctx context.Context, roots userdirs.Roots, cfg *sharedResetConfig, endpoint string, input *bufio.Reader, jsonOutput bool) error {
	if cfg != nil {
		return errors.New("this device already has a shared reset configuration")
	}
	c, err := resetcoord.New(endpoint, "", nil)
	if err != nil {
		return err
	}
	fs, err := sharedResetFilesystem(roots)
	if err != nil {
		return err
	}
	if err := fsutil.EnsureSecureDirectory(fs, roots.State); err != nil {
		return err
	}
	lock, err := lockSharedResetAuthority(roots)
	if err != nil {
		return err
	}
	defer lock.Close()
	if cfg, err = loadSharedResetConfig(roots); err != nil {
		return err
	}
	if cfg != nil {
		return errors.New("this device already has a shared reset configuration")
	}
	identity, err := sharedResetSecret(input, "Shared portfolio identity key")
	if err != nil {
		return err
	}
	defer clear(identity)
	next := sharedResetConfig{Version: 1, Endpoint: endpoint, IdentityKey: string(identity), Mode: sharedResetShadow}
	key, err := next.Key()
	if err != nil {
		return err
	}
	clear(key)
	code, err := sharedResetSecret(input, "One-use enrolment code")
	if err != nil {
		return err
	}
	defer clear(code)
	var token [32]byte
	rand.Read(token[:])
	next.Token = base64.RawURLEncoding.EncodeToString(token[:])
	clear(token[:])
	enrolled, err := c.Enrol(ctx, resetcoord.EnrolRequest{Code: string(code), Token: next.Token})
	if err != nil {
		return err
	}
	next.Device, next.InstanceID = enrolled.Device, enrolled.InstanceID
	if err := saveSharedResetConfig(roots, next); err != nil {
		return fmt.Errorf("store enrolled device configuration: %w", err)
	}
	if jsonOutput {
		return json.NewEncoder(os.Stdout).Encode(map[string]string{"mode": next.Mode, "device": next.Device})
	}
	fmt.Fprintf(os.Stdout, "Enrolled %s in shadow mode.\n", next.Device)
	return nil
}

func showSharedResetStatus(ctx context.Context, cfg *sharedResetConfig, jsonOutput bool) error {
	type status struct {
		Mode   string            `json:"mode"`
		Device string            `json:"device,omitempty"`
		State  *resetcoord.State `json:"state,omitempty"`
	}
	view := status{Mode: "local"}
	var statusErr error
	if cfg != nil {
		view.Mode, view.Device = cfg.Mode, cfg.Device
		c, err := cfg.Client(nil)
		if err != nil {
			return err
		}
		snapshot, err := c.Read(ctx, "")
		if err == nil {
			// An armed provider request ID remains private to its reconciliation path.
			for idx := range snapshot.State.Claims {
				snapshot.State.Claims[idx].RequestID = ""
			}
			view.State = &snapshot.State
		} else {
			statusErr = err
		}
	}
	if jsonOutput {
		if err := json.NewEncoder(os.Stdout).Encode(view); err != nil {
			return err
		}
	} else {
		renderSharedResetHumanStatus(os.Stdout, view.Mode, view.Device, view.State)
	}
	return statusErr
}

func renderSharedResetHumanStatus(out io.Writer, mode, device string, state *resetcoord.State) {
	fmt.Fprintln(out, "Codex resets mode", mode)
	if state == nil {
		return
	}
	fmt.Fprintf(out, "Device %s · coordinator policy revision %d · enabled %t\n", device, state.Policy.Revision, state.Policy.Enabled)
	fmt.Fprintln(out, "Coordinator instance", state.InstanceID)
	if state.Retired {
		fmt.Fprintln(out, "Coordinator retired")
	}
	if state.RosterMismatch {
		fmt.Fprintln(out, codexResetScheduleExplanation("account_roster_mismatch"))
	}
	if plan := state.Plan; plan != nil {
		var decision struct {
			AsOf time.Time `json:"as_of"`
		}
		freshness := "fresh"
		if plan.ExpiresAt <= state.Now || plan.PolicyRevision != state.Policy.Revision || plan.ObservationGeneration != state.ObservationGeneration {
			freshness = "stale"
		}
		if json.Unmarshal(plan.Decision, &decision) == nil && !decision.AsOf.IsZero() {
			age := max(0, time.Unix(state.Now, 0).Sub(decision.AsOf)).Truncate(time.Second)
			freshness += fmt.Sprintf(" · age %s", age)
		}
		fmt.Fprintf(out, "Plan revision %d · published by %s · %s\n", plan.Revision, plan.Device, freshness)
	}
	if state.Lease != nil && state.Lease.ExpiresAt > state.Now {
		fmt.Fprintf(out, "Planner %s · term %d\n", state.Lease.Device, state.Lease.Term)
	}
	for _, member := range state.Devices {
		status := "awaiting cutover"
		switch {
		case member.Revoked:
			status = "revoked"
		case member.RosterMismatch:
			status = "local accounts differ from enrolment"
		case member.Active:
			status = "cutover acknowledged"
		}
		fmt.Fprintf(out, "%s · %s\n", member.ID, status)
	}
	var unresolved int
	for _, claim := range state.Claims {
		if claim.State != resetcoord.Completed {
			unresolved++
		}
	}
	if unresolved > 0 {
		fmt.Fprintf(out, "%d unresolved reset claims\n", unresolved)
	}
	for _, observation := range state.Observations {
		for _, grant := range observation.Grants {
			fmt.Fprintf(out, "Grant %s %s\n", observation.Account, grant.Grant)
		}
	}
}

func sharedOpaqueID(id string) bool {
	if len(id) != 64 || strings.ToLower(id) != id {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

func changeSharedResetPolicy(p *resetcoord.Policy, command string, ref resetcoord.GrantRef, at time.Time) error {
	if command != "enable" && command != "pause" && (!sharedOpaqueID(ref.Account) || !sharedOpaqueID(ref.Grant)) {
		return errors.New("shared policy requires opaque account and grant identifiers from shared status")
	}
	switch command {
	case "enable":
		p.Enabled = true
	case "pause":
		p.Enabled = false
	case "allow":
		if !slices.Contains(p.AllowedGrants, ref) {
			p.AllowedGrants = append(p.AllowedGrants, ref)
		}
	case "hold":
		if !slices.Contains(p.Holds, ref) {
			p.Holds = append(p.Holds, ref)
		}
	case "release-hold":
		p.Holds = slices.DeleteFunc(p.Holds, func(v resetcoord.GrantRef) bool { return v == ref })
	case "pin":
		if !at.After(time.Now()) {
			return errors.New("pin time must be in the future")
		}
		p.Pins = slices.DeleteFunc(p.Pins, func(v resetcoord.Pin) bool { return v.GrantRef == ref })
		p.Pins = append(p.Pins, resetcoord.Pin{GrantRef: ref, At: at.Unix()})
	default:
		return errors.New("unknown shared reset policy change")
	}
	return nil
}

func importLocalSharedResetPolicy(ctx context.Context, roots userdirs.Roots, cfg *sharedResetConfig, c *resetcoord.Client, p resetcoord.Policy, jsonOutput bool) error {
	if cfg.Mode != sharedResetShadow {
		return errors.New("import local policy from the chosen shadow device before activating shared mode")
	}
	key, err := cfg.Key()
	if err != nil {
		return err
	}
	defer clear(key)
	return withCodexResetsDependencies(ctx, func(deps codexResetsDependencies) error {
		snapshot, err := deps.App.Backend.Snapshot(ctx)
		if err != nil {
			return err
		}
		ids, err := resetcoord.NewIdentityMap(key, snapshot.Inventory.Accounts)
		if err != nil {
			return err
		}
		lock, err := lockSharedResetAuthority(roots)
		if err != nil {
			return err
		}
		defer lock.Close()
		current, err := loadSharedResetConfig(roots)
		if err != nil {
			return err
		}
		if current == nil || *current != *cfg {
			return errSharedResetAuthorityUnavailable
		}
		fs, err := sharedResetFilesystem(roots)
		if err != nil {
			return err
		}
		schedule := codex.NewResetAutomationStore(fs, filepath.Join(roots.State, "codex-reset-schedule.json"))
		state, err := schedule.Load()
		if err != nil {
			return err
		}
		if err := verifyPausedLocalSharedResetSchedule(roots, state); err != nil {
			return err
		}
		next, err := mergeLocalSharedResetPolicy(p, state, ids, time.Now())
		if err != nil {
			return err
		}
		updated, err := c.EditPolicy(ctx, next)
		if err != nil {
			return err
		}
		now := time.Unix(updated.Now, 0).UTC()
		if state.DemandHint.Active(now) && !updated.Hint.Active(now) {
			if hint := canonicalImportedDemandHint(state.DemandHint, ids, updated.Accounts, now); hint != nil {
				revision := updated.Policy.Revision
				updated, err = c.SetHint(ctx, resetcoord.HintRequest{PolicyRevision: revision, Hint: hint})
				if err != nil {
					return fmt.Errorf("local policy imported at revision %d; workload hint import failed: %w", revision, err)
				}
			} else {
				fmt.Fprintln(os.Stderr, "Local workload hint covers a different account set. Use cq need to set a hint for the shared portfolio.")
			}
		}
		if jsonOutput {
			return json.NewEncoder(os.Stdout).Encode(updated.Policy)
		}
		fmt.Fprintf(os.Stdout, "Imported local reset policy into paused shared revision %d.\n", updated.Policy.Revision)
		return nil
	})
}

// A local hint can transfer only when it describes the entire shared portfolio.
// Keep its frozen rates and expiry. The coordinator starts its authority now.
func canonicalImportedDemandHint(hint *quota.DemandHint, ids *resetcoord.IdentityMap, roster []string, now time.Time) *quota.DemandHint {
	if !hint.Active(now) || len(roster) == 0 || len(roster) != len(hint.AccountRates) {
		return nil
	}
	rates := func(source map[string]float64) map[string]float64 {
		if source == nil {
			return nil
		}
		target := make(map[string]float64, len(source))
		for local, value := range source {
			account, known := ids.Account(codex.AccountKey(local))
			if !known || !slices.Contains(roster, account) {
				return nil
			}
			target[account] = value
		}
		return target
	}
	wire := *hint
	wire.Start = now
	wire.AccountRates = rates(hint.AccountRates)
	wire.OrdinaryAccountRates = rates(hint.OrdinaryAccountRates)
	if len(wire.AccountRates) != len(roster) || wire.OrdinaryKnown && len(wire.OrdinaryAccountRates) != len(roster) {
		return nil
	}
	wire.Workloads = make([]quota.DemandHintWorkload, 0, len(hint.Workloads))
	for _, original := range hint.Workloads {
		work := original
		if original.AccountKey != "" {
			key, known := ids.Account(codex.AccountKey(original.AccountKey))
			if !known {
				return nil
			}
			work.AccountKey = key
		}
		work.EligibleAccounts = make([]string, 0, len(original.EligibleAccounts))
		for _, local := range original.EligibleAccounts {
			key, known := ids.Account(codex.AccountKey(local))
			if !known {
				return nil
			}
			work.EligibleAccounts = append(work.EligibleAccounts, key)
		}
		wire.Workloads = append(wire.Workloads, work)
	}
	if !wire.Valid() {
		return nil
	}
	return &wire
}
