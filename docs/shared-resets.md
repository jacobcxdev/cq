# Shared Codex reset schedules

Run a private coordinator when two CQ installations share OpenAI accounts and
reset credits. Both devices read one plan. Either device can execute an
authorised reset when it has the relevant account, even if the preferred planner
is offline. Your Cloudflare account hosts only your instance. Every enrolled
device keeps its own OpenAI credentials and routes its own requests. The
coordinator stores opaque account and grant identifiers, planning observations,
policy, revisions, and claim outcomes.

## Deploy the coordinator

The `jacobcxdev/cq` release tags also trigger the [coordinator deployment
workflow](../.github/workflows/deploy-coordinator.yml). It verifies the signed
stable tag against reviewed `main`, tests the coordinator, and deploys to
Cloudflare. To set it up, restrict the `cq-coordinator-production` GitHub
environment to release tags and set its `CLOUDFLARE_ACCOUNT_ID` variable and
`CLOUDFLARE_API_TOKEN` secret. Use a Cloudflare deployment token scoped to the
target account. Keep `CQ_OPERATOR_TOKEN` in the Worker secrets. The first
deployment needs that secret before devices can enrol. Rerun a failed job from
the same current release tag after correcting its configuration.

### Manual deployment

Use the [Worker deployment template](../coordinator/wrangler.toml) in a checkout
matching your CQ release. Choose a Worker name in the template and authenticate
Wrangler to your Cloudflare account. Deploy, then supply the operator credential
at the secret prompt.

```sh
cd coordinator
npx wrangler@4.171.0 login
npx wrangler@4.171.0 deploy
npx wrangler@4.171.0 secret put CQ_OPERATOR_TOKEN
```

Generate two independent secrets. Use 32 random bytes encoded as unpadded
base64url for each. Keep the operator credential in your password manager.
Share the identity key privately with your devices. Each device uses the same
identity key to derive opaque account and grant identifiers. The key stays on
the devices. The operator credential authorises device invitations,
revocation, roster expansion, and retirement. Enrolment pins each device to this coordinator’s persistent
instance identity. If a device reports an identity mismatch, verify the Worker
origin and its existing Durable Object before proceeding. Treat a replacement
instance as a migration and reconcile unresolved claims first.

Use the deployed Worker HTTPS origin for the CQ commands below. Keep the bound
SQLite Durable Object across Worker upgrades. Use a separate Worker deployment
for a separate portfolio. See [Cloudflare Wrangler commands](https://developers.cloudflare.com/workers/wrangler/commands/general/)
and [Cloudflare Worker secrets](https://developers.cloudflare.com/workers/configuration/secrets/).

## Enrol devices in shadow mode

On each device, run `cq codex resets shared accounts` and enter the shared
identity key when prompted. Compare the resulting account identifiers across the
devices. Accounts with the same underlying provider identity and quota scope
should agree. Every device must have the same complete account set. If one
device has an extra or missing account, align the local account lists before
enrolling. Verify the identity key and sign-in on each device if the identifiers
differ. Use the opaque identifiers from CQ in each invitation.

From a trusted terminal, create an invitation for each device. Set the preferred
planner and policy editor when inviting the device that will usually administer
the schedule. Each invitation lists the account identifiers that device can
observe and redeem for. In these examples, substitute the real Worker origin and
opaque accounts. Add more account identifiers as separate arguments.

```sh
cq codex resets shared invite https://cq-example.workers.dev mac --preferred --can-edit-policy ACCOUNT
cq codex resets shared invite https://cq-example.workers.dev jacob-pc ACCOUNT
```

Transfer each one-use invitation code privately. On the intended device, run
`cq codex resets shared enrol https://cq-example.workers.dev` and enter the
identity key and invitation code at the prompts. CQ stores a device credential
in its private state directory. Keep the devices enrolled with distinct names
and invitations.

Restart the CQ service on both devices so they observe and publish in shadow
mode. Run `cq codex resets shared status` on each and compare the reported
revision, planner, age, and visible accounts. Verify the scoped advice in the
main display. The coordinator starts with redemption disabled. Shadow mode
allows you to check the shared view while your existing local schedule still
owns redemption. The main display and schedule status show that local schedule
while the device observes the shared coordinator. On the weekly quota row,
`󰦖` shows the next refill and `` marks an announced global reset. The rows
below show `󰖅` for known banked credits, `󱢏` for planned resets, `󰅕` for
time between resets, and `󰻢` for the earliest known credit expiry. A
conditional reset time carries `~`. The pool gauge and burn recommendation
sit below the weekly quota bar.

## Transfer execution to the coordinator

1. On each device, stop any in-flight manual reset command. Pause the local
   schedule with `cq codex resets schedule disable`. Reconcile all unresolved
   local attempts and compare the current provider inventory with the shared
   status. Bring any other local executors for these accounts into this cutover.
2. Confirm shared redemption is still disabled. On the device that owns the
   original policy, run `cq codex resets shared import-local`. This copies
   pending allowed grants, cancellations as holds, explicit pins and fixed
   dates, and existing consent to auto-enrol. It also copies a live workload
   hint with its original expiry if the account roster matches and the
   coordinator has no live hint. Compare the imported policy with the original
   schedule. Earlier receipts remain in local history.
3. Run `cq codex resets shared activate` on both devices and restart each CQ
   service. Confirm both now report shared authority and acknowledged cutover.
   The coordinator requires an acknowledgement from every enrolled device
   before enabling execution. Keep older CQ installs
   paused for the shared accounts. An authorised editor can adjust opaque grants
   listed in shared status with `shared allow ACCOUNT GRANT`,
   `shared hold ACCOUNT GRANT`, or `shared pin ACCOUNT GRANT --at RFC3339`.
4. From an authorised policy editor, run
   `cq codex resets shared enable` to use explicitly authorised credits, or
   `cq codex resets shared enable --auto-enrol` to authorise future eligible
   grants on the enrolled accounts. Use `cq codex resets shared pause`
   to pause execution for every device.

Local schedule commands after cutover may refer to retained local history.
Use `cq codex resets shared status` to inspect the shared plan and claims,
and `cq codex resets shared status --json` for revision and policy details.
`cq`, `cq codex resets recommend`, and `cq codex resets schedule status` show
the shared planning decision when it is current, with account countdowns and
pace for each scope with attributable demand. If a newer balance changes the
forecast, account rows can show last planned dates while CQ replans. Those
dates do not count towards the current runway. Use JSON output for plan revision
numbers. To redeem manually while
weekly allowance remains, explicitly pin the exact shared grant and wait until
the pin is due. The shared claim path checks the provider and records the result.

## Demand and adaptive planning

Local and shared scheduling use the same planner. With one enrolled device,
equivalent observations, policy, and time produce the same advice and credit
timing. An additional device provides evidence about current burn, ordinary
historical burn, and the accounts eligible for its workload. CQ chooses one
measurement for each physical quota window. For overlapping observations it
uses the common eligible accounts and avoids applying one device’s calibrated
traffic forecast to both. A device with continuous coverage but no local
work can observe the same balance changes without restricting which accounts
can serve the other device. Mixed or unknown active routes stay conservative.
Raw traffic, model history, and provider credentials
stay on the device. Independent pools such as Codex Cyber still have their own
routing eligibility and display scope.

If a device gains or loses a local account, CQ reports the mismatch on its
next check and suspends shared planning and new credit claims on all enrolled
devices. Ordinary quota and local routing remain available.

For account removals, update the coordinator and every enrolled CQ service,
then bring all enrolled devices online with the same remaining accounts.
Each device must report the same non-empty, fully verified subset within five
minutes of the others. CQ normally refreshes observations every 30 seconds.
After agreement, the coordinator discards the old plan, planner lease, quota
observations, and workload hint. It keeps policy, activation, and claim
history. A fresh plan can be published in shadow mode with execution paused.
If you still need the workload hint, set it again for the reduced portfolio.

An armed or indeterminate claim on a departing account keeps the roster change
pending until the claim is reconciled. If fresh provider evidence is needed,
restore access to that account temporarily. Claims on retained accounts stay
exclusive and can be reconciled from fresh provider evidence.

For a disagreement, restore the enrolled account set on the differing device.
For additions, run `cq codex resets shared accounts` on every device and
verify that all opaque identifiers match. Pause shared execution, resolve
any outstanding reset claims, and check the instance ID in
`cq codex resets shared status`. Authorise the complete expanded set once
from a trusted terminal, supplying the operator credential when prompted.

```sh
cq codex resets shared expand ENDPOINT INSTANCE_ID ACCOUNT1 ACCOUNT2 NEW_ACCOUNT
```

Expansion must include every enrolled account and at least one new account.
It preserves device credentials, activation, policy settings, and claim history.
It clears pending invitations, the workload hint, the lease, the plan, and
old observations. Each enrolled device must confirm its local inventory before
planning resumes. Check shared status for agreement and a fresh plan. Execution
remains paused until explicitly enabled. For replacements, reconcile removals
before authorising additions or follow the handoff procedure below.

Use `cq need` on either device to set or clear the portfolio’s workload hint.
The hint retains the captured rates and its original expiry when the planner
changes devices. It affects forecasts while execution is paused. In shadow
mode it affects the shared preview, while the local executor keeps its local
schedule and hint until cutover. If the account roster changed during enrolment,
set a fresh hint after import so its rates cover the current accounts.

Online CQ services publish fresh evidence periodically. A change to quota,
grants, workload evidence, or the hint can prompt an earlier replan. The plan
also refreshes when a workload or hint interval ends. The coordinator rejects
new reservations from superseded plans and preserves any redemption that has
already been authorised for dispatch.

## Recover safely

A device with fresh authority can redeem a scheduled credit while the preferred
planner is offline. A device that takes over planning publishes a new revision.
When contact is lost after dispatch is authorised, the durable claim keeps the
account reserved for that specific grant and request. CQ reconciles a confirmed
provider outcome before another credit can be used on that account. An observed
balance increase alone cannot establish which grant caused it.

During a coordinator outage, the devices can use ordinary quota and report the
age of the last plan. Shared redemption waits for coordination to return.
If both devices are asleep or lack the required account credentials, execution
waits for an eligible device. A credit can expire in that interval.

If a device is lost, revoke its credential with
`cq codex resets shared revoke ENDPOINT DEVICE`. Revocation prevents new
authority and leaves any armed attempt available for reconciliation. If you
restore a Durable Object from an earlier backup, keep execution paused until the
devices’ journals and provider inventory have been reconciled. A restored
snapshot can predate a committed claim.

## Return to a local schedule

Pause shared execution with `cq codex resets shared pause`. Reconcile all
outstanding coordinator claims and device attempts. Read the coordinator’s
instance ID from shared status. Enter that exact ID with the operator
credential to retire the instance permanently.

```sh
cq codex resets shared retire ENDPOINT INSTANCE_ID
cq codex resets shared leave
```

Run `shared leave` on each device and restart each CQ service. It verifies the
retirement record at the enrolled origin before removing local shared
authority. Keep the retired Durable Object available until all devices have
left. The retained retirement record prevents a disconnected enrolled device
from resuming shared redemption. If you restore coordinator storage from
before retirement, keep device execution paused and reconcile before using it.
Local schedules stay paused after leaving. Designate one device to run a local
schedule before enabling one for the same accounts.

## Verify a change

Run `node --test coordinator/*.test.mjs` and
`go test -race -count=1 ./internal/resetcoord ./internal/app ./cmd/cq`.
The coordinator tests exercise concurrent claims, planner takeover, deadline
boundaries, and interrupted execution. For an installation smoke test, use two
devices with a simulated provider. Confirm one logical redemption during
simultaneous requests, matching plan revisions in both CLIs, and zero new
redemption requests while the coordinator is unreachable.
