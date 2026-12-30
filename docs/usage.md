# Using CQ

[Start here](../README.md) · [Configuration](configuration.md) · [Troubleshooting](troubleshooting.md)

This guide covers everyday operations and links to the operator procedures. Run `cq COMMAND --help` before using a new command; commands shown with uppercase placeholders need values from your own account/model/status output.

## Quota checks and output

### Providers

- **Claude** discovers stored accounts, fetches profile and usage data in parallel, refreshes eligible tokens, and reports each account.
- **Codex** discovers system, CQ-managed, and declared external accounts. Ordinary checks do not activate, remove, refresh, or rewrite system credentials. Eligible CQ-owned credentials refresh only through CQ's coordinator.
- **Gemini** uses [Antigravity CLI](https://antigravity.google/docs/cli/commands/usage/) 1.5.22 or newer. CQ reads the Gemini five-hour and weekly windows from `agy usage --json` and excludes third-party model quotas.
- **Z.ai** reads saved browser sessions or Coding Plan API keys. Paid subscriptions expose 5-hour and weekly quota; Start Plan routes expose their separate token pools and entitlement windows. Monthly MCP usage appears separately when supplied by the API. Reset times remain unknown when Z.ai omits them.
- **Grok** reports included subscription quota for multiple CQ-owned or verified borrowed CodexBar accounts, preserving the actual allowance period. Its subscription model catalogue is account-specific; public xAI API keys and purchased balances are outside this integration. See [Grok setup and current limits](#grok-subscriptions).

If the Codex usage endpoint returns 404 with an OpenAI routing cookie (`__oailb`), CQ retries the same read once through the configured egress. The cookie stays in memory for that fetch only; account and session cookies are excluded. Cookie-bearing retries do not follow redirects. Other errors and 404 responses without a usable routing cookie retain their normal error handling.

### Cache and history

Successful quota rows are cached by provider. Default TTL is 30 seconds; `--refresh` bypasses it. If one account has a transient fetch failure and a matching usable cached row exists, cq shows stale quota with original error context instead of hiding that account. Auth errors are never written as fresh cache data.

Codex weekly pace estimates use the original observation time on an ordinary cache hit. Rereading the same balances counts down to the projected gap. A failed fetch or a balance cached before a confirmed refill does not provide a new pace estimate.

cq also keeps per-account/window burn history. Exhaustion ETA uses the **shorter of the recent-rate and whole-window-average estimates**: fast burns shorten it, while idle periods cannot extend it beyond the whole-window baseline. Recent rates use a 30-minute EWMA half-life, at least five minutes between samples, and a 15-minute observation warmup. Exact percentages are used when available. Resets, upward adjustments, precision changes, and observation gaps over two hours restart warmup; stale or mismatched snapshots fall back to the whole-window average. Matching cached reads can reuse a forecast for up to 15 minutes without advancing history.

Account, aggregate, and proxy-pool ETAs select the same rate per account before weighting capacity and consumption. Budget pace and the main gauge retain their existing window-based calculations; the secondary imminent-block warning retains its separate EWMA. Cache and history failures degrade to uncached/cold-start behaviour.

### TTY report

For each provider/account, cq can show:

- plan/account identity and active credential marker;
- remaining percentage and reset time for each quota window;
- usage pace and smoothed burn rate;
- projected burndown;
- aggregate coverage across two or more usable accounts;
- demand/supply gauge: overburn on the left, on-pace centre and underburn on the right, with gap/waste timing metrics;
- Codex proxy-eligible subset when discovery and routing eligibility differ;
- cached/stale and error context.

Account rows within every provider use the same TTY ordering: the active/current account first, then higher known account values, then higher known usage multipliers and matching tier labels, then the earliest relevant reset. Codex account value is the maximum value across all routing-pool memberships; a known account outside every pool has value zero. Providers without account-value metadata skip that key. Explicit valid multipliers are used for other providers, while Codex retains its documented plan fallbacks. Plans without known multipliers, including current Z.ai and Grok plan labels, group alphabetically by their case-insensitive tier name rather than receiving an invented capacity weight. The relevant reset belongs to the shared window with the least remaining allowance, or a scoped window when no shared window exists. When several windows are exhausted, recovery uses their latest reset. Unknown values, multipliers and missing or expired limiting resets follow known ones; email and account ID break remaining ties. Account selection follows the available report metadata, with fresher identity metadata taking precedence when supplied. This ordering affects TTY display only, leaving provider order, JSON order and routing decisions unchanged. Gemini's ordinary single-account display is unaffected.

The proxy compares refill deadlines within eligible groups. An earlier deadline
wins when allowances are comparable. Account bindings, model eligibility, and
explicit routing constraints still apply. A five-hour limit can block spending
even when weekly quota remains. With measured rates for both windows, CQ can
prioritise the current short cycle when later cycles would cap throughput and
leave weekly quota unused.

In JSON, `natural_spend` gives the applicable `windows` and `deadline_unix`
before credit or account policy, or a `reason` of `depleted` or `unknown`.
This describes allowance timing. Actual routing also depends on the request.
Claude compares fresh weekly clocks or, for short-only accounts, five-hour
clocks. Mixed periods retain the remaining-quota comparison. Codex keeps its
weekly planning horizon, weights, pools, reserve, and credit rules. Gemini
reports its single account without selecting between accounts.

Gauge position uses the demand/supply ratio `rho`, with 0.95–1.05 on pace. Overburn severity uses the capacity deficit `1 - 1/rho`, with moderate/severe boundaries above 20%/40%; underburn uses surplus `1 - rho`, with boundaries above 30%/60%. Gap deadlines and projected waste are displayed metrics, not period-based severity buckets. An imminent-gap warning preserves the natural ratio-derived position.

TTY icons require a [Nerd Font](https://www.nerdfonts.com/). Recommended: [`jacobcxdev/tap/liga-sf-mono-nerd-font`](https://github.com/jacobcxdev/homebrew-tap).

### Codex subscription labels and capacity

TTY output uses readable plan/seat labels while JSON retains machine-facing plan and tier metadata. The included-usage weights below are relative to a Plus allowance, as represented by CQ's current catalogue; they are not speed-mode consumption multipliers, guaranteed request counts or spend balances.

| Provider plan identifier | TTY label | Known included-usage weight |
|---|---|---|
| `plus` | `plus` | 1× baseline |
| `prolite` | `pro 10x` | Personal Pro 10× |
| `pro` | `pro 20x` | Personal Pro 20× |
| `promax` | `pro 50x` | Personal Pro 50× |
| `team` | `business` | Standard Business 1× baseline |
| `self_serve_business_prolite` | `business premium 5x` | Business Premium 5× |
| `self_serve_business_usage_based` | `business` | No fixed included-usage weight inferred |

The baseline 1× suffix is omitted in TTY labels. An explicit valid positive upstream tier suffix such as `_10x` takes precedence over a plan fallback. An unfamiliar or malformed explicit tier does not silently borrow the plan's weight. Historical snapshots retain their recorded tier; current catalogue fallbacks do not rewrite old observations. Personal Pro 10×/20×/50× and Business Premium 5× are separate tiers; CQ does not treat every Business seat as personal Pro.

Other recognised plan names have readable labels, including enterprise, automation, education and research variants, without inventing a fixed allowance. Unknown plan identifiers remain visible. When a usable Codex account in an aggregate has no known fixed capacity, CQ omits that capacity-weighted aggregate/summary rather than assuming 1×; its individual quota row remains available. The same rule applies to the relevant proxy-pool subset. An omitted aggregate is not proof that the account is depleted.

Quota JSON preserves `plan` and `rate_limit_tier` metadata instead of replacing those fields with a prettified label. The tier can be reported upstream or derived from CQ's documented plan fallback when absent. Account-list JSON similarly retains its machine-facing label/tier values. Consumers should use these fields, not parse the TTY text.

The plan label identifies a subscription or seat type, not the organisation's name. When credential/usage data does not provide an authoritative business/workspace title, CQ shows the available email or account identity and leaves that title absent. It does not guess a business name from an email domain, a plan identifier or an opaque workspace ID.

### JSON report

Redirect or pipe JSON for machine consumption. A terminal report can be pretty-printed and coloured; redirected JSON is encoded without terminal colour. Trace `--json` is JSONL, with one event per line, rather than the quota report's single document.

```bash
cq --json
cq --json check codex
cq codex accounts --json
cq gemini accounts --json
cq gemini remove
cq gemini connect
```

JSON includes provider results, aggregates, cache age, error codes, proxy eligibility, and an `availability` object for automated consumers:

- `available`: normal work is safe.
- `limited`: quota is low; conserve it for small, necessary, or approved work.
- `exhausted`: new work should not route there without explicit override.

For example, with optional `jq` installed:

```sh
cq --json check codex | jq '.providers[] | {id, availability}'
cq --json check codex | jq '.providers[].results[] | {email, status, error}'
```

The report root contains `generated_at` and `providers`. Each provider has `id`, `name`, `availability`, `results` and optional `aggregate`, `proxy_eligibility` and `proxy_pools`. Results contain identity, windows, status, cache/error information and provider-specific metadata. Optional fields may be absent. Account listings, model listings, service snapshots and reset schedules have their own output shapes; do not parse one as another. See the current domain definitions in [`report.go`](../internal/app/report.go) and [`quota`](../internal/quota) when building a consumer.

Availability uses the best usable account: `limited` means a known remaining margin from 1% through 5%; `exhausted` also covers `reason: unavailable` when every result is an error. Inspect `reason` and result errors before treating that state as confirmed quota exhaustion. Unknown remaining percentage can be `-1`; an absent reset is not an immediate reset. Missing windows are not zero quota. The dashboard can complete successfully while individual providers report errors, so scripts must inspect the JSON as well as the process exit status. `proxy status --strict` deliberately makes unhealthy reconciled state a non-zero result; plain service/status inspection has different semantics.

Account-level `active` means credential default/current account. It is not a proxy routing decision; pins, bindings, eligibility, continuity, and failover can select another account.

## Accounts and authentication

### Claude

A plain `login` adds a stored account; `--activate` also writes its active credential projection. `switch` changes that projection. Removing a stored account and upstream account deletion are separate operations.

```bash
cq claude login --activate
cq claude accounts
cq claude switch EMAIL
cq claude remove EMAIL [EMAIL ...]
```

Claude login uses browser OAuth. Stored account credentials support multi-account checks and proxy routing.

### Codex

A plain `login` stores the account for CQ. `login --activate` and `switch` explicitly change the system credential used by clients; automatic routing never does this. Switching can require reconnecting clients or MCP servers. Use `accounts` to inspect identity before removal.

```bash
cq codex login --activate
cq codex accounts
cq codex switch EMAIL
cq codex remove EMAIL [EMAIL ...]
cq codex credits status EMAIL
cq codex credits disable EMAIL
cq codex credits enable EMAIL
cq codex resets list
cq codex resets recommend
cq codex resets use EMAIL
cq codex resets use EMAIL --credit CREDIT_ID --yes
```

Account selectors vary: `switch`/`remove` take an email; routing/reset commands accept their documented email, CQ alias or opaque AccountKey. Multiple matching identities require an unambiguous reference.

`cq codex credits disable ACCOUNT` requires included quota for that logical account on CQ-routed requests. Other accounts keep their existing permission. The setting applies across managed, system and external credential candidates, persists across restarts, and takes effect without restarting CQ. `enable` restores extra credit permission; it does not buy credits or change OpenAI billing settings. `status` reports the permission, with `--json` available on all three commands.

Disabled accounts require a fresh upstream included-allowance check before each inference dispatch. Pinned accounts, default fallbacks, credential retries, reused WebSockets, compaction and window priming follow the same rule. Missing or invalid allowance data refuses dispatch. The permission follows the upstream account-and-user identity even when adding or removing a credential changes CQ's routing key.

These controls apply in normal mode. Explicit rescue mode forwards requests directly with the caller’s credentials, so upstream charges can apply even when extra credits are disabled in CQ. Concurrent usage and upstream reporting delays mean a local check cannot guarantee zero backend charges.

Codex account headers show a green `󱏑` when extra credits are enabled and available, red `󰾯` when enabled with no available credits, and bold red `󰗤` when disabled. Quota and credit availability come from upstream usage; CQ's permission is independent of the native app's projected credit balance.

#### OpenAI Platform API credit balances

Connect each Platform account you want CQ to read and use for fallback. During one-time enrolment, CQ opens your browser’s remote-debugging settings if debugging is off. Enable debugging and allow the connection if prompted, then sign in to Platform in the separate window CQ opens in your browser. CQ discovers your default organisation, associates it with the matching Codex login, and closes that window automatically. CQ reuses a linked project key or prompts for one. Leave the prompt blank for balance-only access.

```sh
cq codex api-credits connect
cq codex api-credits read
cq codex api-credits read --json
cq codex api-credits disconnect
cq codex api-credits disconnect --all
```

To create a dedicated key, type `create` at the project key prompt or run `cq codex api-credits connect --service-account` in an interactive terminal. CQ shows the organisation and project before prompting for a one-time organisation admin key. It uses the [OpenAI service account API](https://developers.openai.com/api/reference/resources/admin/subresources/organization/subresources/projects/subresources/service_accounts/methods/create) and stores only the resulting project key for fallback. If several projects exist without a default, choose one with `--project-id`. Check the new service account’s permissions and limits in Platform. Disconnecting removes the local link. Revoke the service account separately in Platform when no longer needed.

Use `--api-key` to supply an existing key with its current limits. Use `--no-fallback` to retain billing reads and disable fallback for this profile. A balance alone does not indicate that a key is linked. `read --json` includes `fallback_enabled` and the proxy trace reports `project_key_unavailable` when a project or key is missing.

Optional positional arguments (`[profile]` and `[organisation]`) and flags (`--project-id`, `--api-key`, `--no-fallback`) remain supported when you want to pick a specific profile name, organisation, or key manually.

Enable remote debugging in the regular browser window at
`dia://inspect/#remote-debugging` in Dia or `chrome://inspect/#remote-debugging`
in Chrome if CQ asks. Use a Chromium browser that
supports this connection. If CQ cannot find the browser's existing data
directory, pass its absolute path with `--browser-data-dir`.

`connect` saves the verified billing session and its Platform refresh credential
in the system credential store. Subsequent reads and renewals run without a
browser. Explicit `--browser`, `--clearance`, and `--clearance-value` options
retain the previous isolated-browser sign-in for existing scripts. A clearance
passed as an argument can appear in process listings and shell history. `read` calls Credit Grants directly over HTTPS. If Platform expires the billing session, CQ renews it over HTTPS and verifies the organisation and balance before using it for fallback. The output contains the available USD balance, organisation, observation time, and a grant expiry when CQ can identify one. The JSON amount is in millionths of a US dollar. CQ bounds the amount by the remaining credit in active grants and reports zero when the balance is negative.

Previously connected billing-only profiles keep working while their sessions are valid. Run `connect` once for each profile to enrol it for automatic renewal. If Platform revokes or expires the refresh credential, or a rotation ends without a confirmed replacement, reconnect that profile. CQ keeps using a verified billing session while it remains valid and withholds the balance when it cannot verify it. An all-profile read reports each profile independently. These commands read billing data. API routing and spending limits belong to the proxy and Platform settings.

`cq check codex` shows locally stored, verified Platform balances in the matching account headers. The running CQ proxy refreshes them in the background every 30 minutes. To load balances immediately, use `cq codex api-credits read` or connect a profile. The display hides a balance after 35 minutes or when its known grant expiry passes, whichever comes first. The Codex pool header totals the displayed balances once per organisation. The wallet uses the share of currently effective grant credit remaining. It is green above 50%, yellow above 20% through 50%, red for positive balances at or below 20%, and bold red at zero.

#### OpenAI API fallback

CQ can use a configured Platform API key when the compatible Codex subscription
pool has exhausted its allowance and no eligible subscription route or
scheduled reset can recover the turn. This is opt-in. See
[configuration](configuration.md#openai-api-fallback) to pair the same credit
coordinator on both devices and select local Platform profiles and keys.

Before dispatch, CQ counts the model input through the public API and reserves
the maximum request cost, including the output limit, against a fresh
organisation credit balance. The earliest contributing grant must cover the
five-minute request timeout. The shared coordinator confirms the reservation
atomically across all enrolled devices, including when they use different
project keys in the same organisation. Missing data, insufficient credit, and coordinator
failure leave the subscription response in place. A confirmed final usage
record can reduce the reservation to the measured cost. An uncertain outcome
retains the full amount.

Fallback supports standard-tier Responses turns on models with known pricing.
CQ preserves readable messages, agent deliveries, local tool calls, and inline
images in messages and tool results. It drops optional encrypted annotations.
Requests that need encrypted arguments, unreadable agent payloads, remote image
URLs, or project-specific file IDs remain ineligible. CQ sends identical image
data for token counting and generation.

Platform billing can
lag, so CQ keeps earlier debits in its calculation even after a fresh reading
or a new grant. The dashboard may already reflect those debits, so fallback
can stop while the dashboard still shows credit.
Provider-side key limits remain the backstop for billing lag and activity
outside the shared coordinator. Confirm that the credits cover the intended
API use. OpenAI excludes Codex API-key usage from its ChatGPT-linked API-credit
benefit. [OpenAI’s API credits benefit terms](https://help.openai.com/en/articles/20001626-api-credits-benefit-for-eligible-chatgpt-subscriptions)

CQ-owned Codex accounts live under `~/.codex/accounts/` with registry metadata. System `~/.codex/auth.json` remains distinct. Automatic quota/routing reads never switch the system account.

The credential coordinator also renews explicitly declared CodexBar managed accounts within 60 seconds of access expiry. It shares CodexBar's account lock and writes renewed tokens and their fingerprint back to the declared owner home; later CodexBar login takes priority. Renewal runs in the background, preserving healthy-account routing. If every credential is unavailable, reads wait up to one second for fast repair. Other external accounts and system auth remain read-only. An ambiguous refresh outcome is retained without replay and can require owner reauthentication.

`cq codex resets recommend` plans across every account shown by `cq codex accounts`. It fetches fresh usage and banked-reset inventories, reports a non-actionable incomplete schedule when any portfolio input is missing, and never consumes a credit. Fresh upstream usage supplies reset dates after consumption; an account may expose one or both shared windows.

`cq codex resets use EMAIL` previews selected credit, current shared usage, and current recommendation, then asks for confirmation with default No. Omit `--credit` to resume a pending attempt or select eligible credit with next expiry. Supply `--yes` only when explicit non-interactive consumption is intended.

An automated reset schedule is optional. Run `cq codex resets recommend` for
a preview, then accept with `cq codex resets recommend --schedule`. Confirmation
defaults to No. New schedules use **fixed** dates. With `--mode adaptive`, enabling
the schedule authorises CQ to enrol and redeem eligible current and future
credits across the visible portfolio. CQ checks for new credits when it replans,
normally every five minutes, including when the queue is empty. Credits with
no useful reset time stay visible while CQ waits for usage to change.
Use `--replace` to replace existing pending entries.
Adaptive schedules created before auto-enrolment keep their previously
approved credits. To add new credits automatically, run
`cq codex resets schedule mode adaptive` and confirm the expanded scope.

Automatic redemption uses the seven-day allowance. Adaptive mode plans dates
and recommended burn together, and a flexible reset waits for the weekly
allowance to run out. CQ rechecks that allowance before redeeming. A five-hour
limit alone leaves the credit banked. Even with a credit available, the report
shows the pace that bridges to the free refill, and what continuing at current
burn would cost. A credit redeemed early starts a new weekly refill clock.
`schedule status` shows the next planned pace change as a percentage of
observed burn. Pace is guidance for your workload. Use an explicit pin to
authorise a specific date.

If Codex rejects a request for shared quota before accepting it, CQ first
tries any ordinary failover. When that runs out, CQ can advance one dated,
unpinned credit from a fresh adaptive plan for an eligible, depleted account.
CQ checks the remaining allowance again before redeeming and retries the
request once after it observes restored capacity. Fixed dates and pins retain
their scheduled times, and CQ does not replay requests already accepted by
Codex. An anchored WebSocket can retry on its existing upstream connection.
If that connection closed, CQ asks the client to resynchronise.

If ordinary failover and immediate recovery leave no eligible weekly quota, CQ
can hold an undispatched or definitively rejected request for an imminent
reset in the active schedule. It waits up to 20 minutes within the client's
deadline, then replans only after confirmed usable weekly quota. Shared
followers need a current executable plan. Preview-only shared actions cannot
hold a request. CQ rechecks the adaptive plan at projected runout if a later
flexible reset is queued.

An approved adaptive credit that expires before its account's natural refill
can give that account priority for new Codex requests that spend shared quota.
The planner models the same expiry priority. Pool membership, capacity limits,
and existing continuation bindings still apply. A reserve releases for the
scheduled next reset under the usual reserve rule.

Set `RESET_AT` to a future RFC3339 timestamp with a timezone, before the selected credit expires. Read `list` and the recommendation first; dates are not inferred from these examples.

```sh
cq codex resets schedule                       # Entries and fresh executor status
cq codex resets schedule mode adaptive         # Confirm a mode change
cq codex resets schedule add EMAIL --at "$RESET_AT"
cq codex resets schedule set ENTRY --at "$RESET_AT"
cq codex resets schedule set ENTRY --follow-mode
cq codex resets schedule remove ENTRY
cq codex resets schedule enable
cq codex resets schedule disable
cq codex resets schedule cancel
```

Manual additions create a disabled fixed schedule. Manual dates must not be in
the past and pin entries in adaptive mode. Active edits and enabling require
confirmation. Non-interactive acceptance requires `--yes`. Disable pauses
execution and replanning. Remove keeps that credit out of future adaptive plans
unless you explicitly add it again. Cancel disables the schedule and cancels
pending entries. A request already sent upstream may finish. Unknown outcomes
remain visible with the same durable retry identity.

Execution requires the CQ proxy runtime. Saved schedules survive restarts; fixed
overdues catch up before expiry, while adaptive work first obtains a complete
fresh plan. Unavailable forecast inputs block adaptive entries; explicit pins
retain their fixed authority after fresh target validation. Status shows the
executor heartbeat, upcoming resets, credit expiry, and redemption history.
A routing refresh warning can accompany a successful redemption. Use `--json`
for full credit IDs and machine-readable warning codes.

For two CQ installations sharing accounts and reset credits, use the opt-in
[self-hosted shared schedule](shared-resets.md). Both devices read the same
plan and coordinate claims through your private instance.

The main Codex report shows the pace for a named event, such as a free weekly
refill or an expiring credit. With one account, the advice appears beneath
its weekly row. When continuing at the current burn rate would require a
credit, the report shows the conditional redemption time. The account balance
and natural refill time come from observed quota. A previously published
trajectory supplies the pace difference when available.

Weekly forecasts count the accounts that could serve the next full request.
An ongoing turn stays on its original account. Account pins and model
restrictions still limit where later work can run. Projected waste measures
unused allowance on the accounts due to refill at the indicated time.
The terminal shows a later pace only when its displayed recommendation changes.

Pool forecasts use only accounts eligible for that pool. When CQ cannot
identify the pool's share of demand, it labels that uncertainty. A projected
credit on an eligible account can still be shown with its portfolio context.
For an older schedule containing dates alone, CQ labels its estimate separately.

Use `cq check codex --json` to inspect `local_workload`. It summarises roughly
the last half hour of model activity seen by this device's proxy, including
active sessions and turns, routed models, requested effort and speed,
provider-confirmed speed where available, and unexplained weekly quota use.
CQ retains five-minute aggregate buckets for seven days. Measured weekly burn
remains the forecast baseline. A local workload can change the next five
minutes of the projection once it has improved predictions on later, comparable
quota readings. The main display mentions that interval when it changes whether
a gap is expected before a free refill.

If you know how long a batch will run, `cq need current 2h` tells CQ to expect
the recently measured Codex workload for the next two hours. Use `cq need 2x 30m`
for twice that workload, or `cq need 0.5x 2 hours and 30 minutes` for half.
CQ shows the expiry when it saves the hint. Each pace percentage compares the
recommended rate for that interval with current consumption across the accounts.
CQ uses recent measurements where available and estimates missing rates from
consumption since the start of each account’s quota cycle. For example,
a batch might call for 150% of current burn for two hours, then 75% until the
refill. When CQ cannot form a percentage, it shows weighted quota points per
hour. A hint updates the forecast even when reset automation is paused.
Setting one requires a recent weekly burn measurement for each account. The
hint expires automatically, and `cq need clear` resumes the ordinary forecast.
With shared resets, set or clear the hint from any enrolled device. The
shared plan follows that hint across devices until it expires or is cleared.

CQ also uses explicit future global reset announcements from
[Codex Resets](https://codex-resets.com) to forecast a free weekly refill
across Codex accounts within the next seven days. The countdown is approximate. Quota and routing
availability still come from Codex. Until the announced time, automatic
redemption holds credits that can survive the refill. Credits that expire
by then remain eligible. This applies to dated entries and request-triggered
recovery. A fixed entry held past its date waits for fresh weekly depletion
before catching up. Manual `resets use` remains available for explicit redemption.

If all eligible Codex accounts reject a request for quota, CQ can hold the
request for up to 20 minutes when its enabled local or current shared schedule
has an imminent refill for a confirmed depleted weekly window. Requests
already accepted upstream continue normally. CQ retries routing after a fresh
quota observation confirms the refill. A hold cannot advance a pinned date,
and ends if the client disconnects or its deadline expires.

Pace advice applies up to the next projected refill. **Burn harder** recommends
a tested increase when it uses more of today's allowance without creating a
gap before that refill. **Slow down** gives a percentage of the estimated
current burn that reaches the refill without going dry. **Keep pace** covers
cases where the model finds no benefit from the faster pace. The gauge can
still show a later gap. Reassess pace once the next refill arrives.

### Gemini

```bash
cq gemini accounts
cq gemini accounts --json
cq gemini remove
cq gemini connect
```

Sign in through Antigravity with `agy login` and check that `agy usage --json` reports subscription quota. The command is unavailable with a Gemini API key. CQ uses it for fresh quota checks and explicit account listings. Run `cq gemini remove` to disconnect the account from CQ while preserving the Antigravity sign-in. Run `cq gemini connect` to enable discovery again.

#### Gemini in the Codex picker

1. Sign in with `agy login` and run `cq check gemini --refresh`. If you previously disconnected Gemini in CQ, run `cq gemini connect` first.
2. Open **ChatGPT via CQ**, choose **Codex**, and open a local chat. Select a Gemini family in the model menu and choose an available reasoning effort.
3. Choose a project and send a coding task. Switch between available OpenAI, Google, Z.ai, xAI, and OpenCode Go models in the same chat. The next turn uses your selection. Steering stays with the running turn.

Look for Gemini under **Google** in the grouped picker. You can [put Google first](configuration.md#desktop-model-picker-order) without changing your default model.

If Desktop offers **Resume** after an interruption, choose it with the composer
empty. CQ passes the unfinished work to the selected agent and keeps the
original message in the chat. An ordinary blank submission still requires input.

For coding tasks, choose an [Orchestrator](https://antigravity.google/docs/models/) variant. The effort selector controls the planner. CQ uses Gemini Hydrogen High for execution. The planner can answer a question directly, so a turn may have no executor calls.

| Planner | Available efforts when supported by your account |
| --- | --- |
| Gemini Neon | Low, Medium, High, XHigh |
| Gemini Carbon | Low, Medium, High |
| Claude Opus 5.5 | Low, Medium, High |

All three Orchestrator variants accept images at every available effort. CQ places temporary copies of the attachments in a private workspace for Antigravity’s image reader and removes them when the turn ends. Project files still require Codex tools. If the CLI substitutes another planner or executor, CQ rejects the turn.

The [Antigravity agent](https://antigravity.google/docs/ide/extensions/acp/) runs each task under your Google subscription. OpenAI model quota and API credits are unnecessary for Gemini inference. Desktop can still require a ChatGPT sign-in and access to its workspace settings. A Google error stops the turn without switching to another provider.

Antigravity can retry a rate-limited request for several minutes. CQ keeps the chat connected during that wait. If Google still declines the request, the turn fails. You can then choose another model in the same chat. CQ does not resubmit the failed turn.

Choosing Gemini shares your task, attached images, applicable global and project `AGENTS.md` instructions, explicit user or project `developer_instructions`, authorised thread and application guidance, the selected workspace and permission context, enabled skill names and locations, selected skill contents, and requested tool results with Google's Antigravity agent. When you send a turn after switching to Gemini, CQ also shares recent visible messages, public summaries, plans, and eligible text results from completed commands and tools in that chat. Switching back to Gemini resumes the saved Antigravity session and adds messages since its last successful turn.

Gemini uses a Codex-specific Antigravity profile. CQ leaves out recognised GPT defaults that Codex carries over from a previous model. This keeps the original chat intact when you switch back. Z.ai still inherits the highest-priority visible GPT template when it has no default of its own.

CQ sends custom base instructions and the developer text that Codex supplies for the Gemini turn, including repeated instructions in their original order. Older chats work without a previous CQ record. Clearing a setting may leave earlier text in the conversation until Codex replaces that history. It cannot erase material already shared with Google.

Antigravity accepts one instruction block. CQ adds the current tools and workspace policy to it and keeps `AGENTS.md` at user level. Codex handles approvals. CQ does not use tool results, quoted user text, encrypted reasoning, or system-role messages as developer guidance.

CQ uses a private [Antigravity agent profile](https://antigravity.google/docs/subagents/) for each thread with the current Codex instructions and permitted tools. The profile lives in CQ’s own workspace. Opening Antigravity on its own uses your usual settings. Older chats can retain the original profile until you compact them. CQ honours Codex’s `features.omit_skill_descriptions` setting and keeps the remaining skills searchable when the initial list fills up.

CQ reads the retained conversation in pages and sends eligible history in chronological order. The destination model’s context window still applies. It excludes previous attachments, private instructions, hidden reasoning, tool arguments, raw provider metadata, and opaque provider state. Failed tools retain their status and visible diagnostics. CQ passes visible text through without filtering by keyword. Use a separate chat to keep earlier messages private.

- **Permissions.** Select the permission profile in Codex. Codex runs file changes and terminal commands in the active turn and handles approvals, workspace boundaries, and network access. Full Access has the same implications as it does for other models. Codex determines which native tools it offers in each mode, including chats without a local project. Plan mode instructs the agent to inspect and propose changes without making them.
- **Terminal.** Gemini can start a command and continue it through the Codex terminal session. A running command can yield control and report its result later. CQ sets no separate command timeout. Network access depends on your Codex permissions.
- **Progress.** Gemini writes its own updates before tool work and at milestones. If Gemini stays silent, Desktop still shows tool activity. Long-running local tools report elapsed time separately. CQ keeps private thoughts out of chat. After five minutes without agent activity, CQ stops waiting for a response. Active tool calls and approval waits pause this check.
- **Context meter.** The meter shows the tokens Antigravity reports in the active session and that model's current capacity. It can decrease after compaction. An absent reading means no measurement is available yet.
- **Compaction.** Select the built-in `/compact` command in Codex to compact a conversation manually. You can do this immediately after switching to Gemini if the chat has visible history. CQ also checks the latest measured occupancy before each new turn. At 90% of the context window, or at a configured `model_auto_compact_token_limit` below the window size, CQ starts a checkpoint before sending the next request. CQ keeps an authenticated checkpoint in the local thread so a later switch can recover the summary. The local transcript does not trigger a second compaction. Antigravity controls context management during an active prompt.
- **Continuity.** Each CQ checkpoint uses two tool-free Google prompts to summarise the conversation and confirm the key facts in a fresh Antigravity session. Both count towards Google usage. CQ keeps the previous session active until the replacement confirms those facts. Manual compaction also requires Codex to accept the summary. A summary can still omit details. Keep critical project requirements in `AGENTS.md`.
- **Skills and tools.** Gemini receives global and project instructions, selected skills, and the local time. It can discover enabled skills and search the current Codex tool catalogue, including deferred Desktop and MCP operations. For chat links, CQ asks Gemini to use `read_thread` with the original host and follow page cursors. Incoming Desktop assignments work in both new and existing chats. Tools still use the current thread's permissions and approval rules.
- **Output.** Native command output defaults to 10,000 tokens. For longer documents use the returned page boundaries or request narrower ranges. Returned text and supported inline images are shared with Google. CQ splits long results into pages of at most 8,000 encoded bytes. Gemini can read the next page with `read_tool_result` without running the original tool again. CQ retains the last 16 paged results for that turn. Images that do not fit receive an omission notice. CQ rejects results larger than the 1 MiB transport limit. Desktop streams public text and keeps commentary separate from the final answer. The timing of messages depends on the agent.
- **Delegation.** Gemini starts independent Codex child threads. Open **Subagents** to inspect their work. Available actions follow the current Codex tool list. In collaboration mode the parent can wait, follow up, or interrupt an agent by task path. The older interface uses thread IDs and offers close and resume actions. A child can delegate again when Codex offers it `spawn_agent`. Increasing the depth limit alone does not enable that tool. Each Gemini child gets its own Antigravity session and reads the project instructions. Include any extra context the child needs in its assignment. Children inherit the parent model unless the caller selects another available model. Codex can list fewer models than it accepts. When the list exceeds 16 entries, the first Gemini description includes the remaining model IDs and efforts. Each child uses its selected provider’s quota. An assignment that only the original provider can read requires a compatible model.

Attach PNG, JPEG, GIF, or WebP images totalling 10 MiB. CQ accepts local and inline images and does not fetch remote attachment URLs.

### Z.ai Coding Plan

Run `cq zai login` to sign in through ZCode's browser OAuth flow. A completed login becomes the preferred account and uses its email as the default label. Repeat for another account; use `--no-activate` to keep the current preferred account or `--label` to choose a custom label. Existing `--zcode` and `--activate` flags remain accepted. CQ uses the inspected ZCode client identity and authentication protocol, exchanges the provider OAuth credential for its business identity, and obtains short-lived project access tokens for paid Coding Plan requests. OAuth sessions are encrypted in the private CQ configuration directory; `zai.json` contains account references rather than OAuth tokens. Each saved login retains its device identity. A fresh installation can register a stable local device UUID without installing ZCode.

For API-key authentication, run `cq zai login --api-key` and paste a Personal Coding Plan API key into the hidden prompt. Repeat for each subscription. Create the key under **API Keys → Personal Coding Plan**; Standard API Keys use separate billing. CQ validates quota access before saving the key in the CQ configuration directory's `zai.json` (default `~/.config/cq/zai.json` on macOS/Linux), using mode `0600` in a private directory. Quota access alone does not prove inference access; `cq zai prime now` checks whether an eligible dormant window can be started. Existing single-key files remain supported. Saved accounts also work for the background proxy service; new accounts and preferred-account changes apply on the next request without restarting CQ.

`ZAI_API_KEY` selects one account for that process. If its exact key has already been verified as belonging to a saved OAuth account, CQ uses that OAuth account; otherwise it uses only the supplied key. Remove the override to use the saved account pool. For scripts, `cq zai login --api-key-stdin` reads the key from standard input without putting it in command arguments.

CQ supports individual Coding Plan subscriptions through Z.ai's global endpoint. Group plans and regional endpoints are not configured separately.

Paid capacity uses Lite as its baseline: Lite is 1×, Pro is 6× and Max is 14×, matching the [published credit allowances](https://docs.z.ai/devpack/overview#usage-instruction). Two current Max subscriptions therefore show `2 × Max 14x = 28x`. If explicit quota caps conflict with those allowances or report legacy token units, CQ keeps the account's percentages visible but excludes its unknown capacity from weighted totals. Start Plan token pools remain separate from paid subscription capacity.

```bash
cq zai login
cq zai login --no-activate
cq zai accounts
cq zai switch ACCOUNT_ID           # Prefer this subscription
cq zai remove ACCOUNT_ID [ACCOUNT_ID ...]  # Remove saved accounts
cq zai remove --api-keys           # Remove stored API-key entries after browser login
cq --refresh check zai
cq models refresh
cq models list --provider zai
```

Browser login replaces only CQ-owned keys whose full value is verified against the OAuth account's personal projects. Unproved keys remain separate. For explicit bulk cleanup, `cq zai remove --api-keys` removes all stored API-key entries while retaining browser accounts and their relative preference order. It requires a saved browser login and makes no provider requests. An environment `ZAI_API_KEY` value remains under the caller's control; CQ never edits the environment or CodexBar's source.

Choose a saved account's billing route explicitly. New browser logins default to `zcode`, the paid Coding Plan gateway; `zcode-start` uses that OAuth account's separate Start Plan token pool. Start Plan access stays on the preferred account and never silently falls back to paid quota. Existing API-key accounts retain their saved route; `responses` is the original API-key route. Route changes apply on the next request.

```sh
cq zai route ACCOUNT_ID zcode
cq zai route ACCOUNT_ID zcode-start
cq zai route API_KEY_ACCOUNT_ID responses
cq zai zcode status ACCOUNT_ID --json
cq zai zcode resets issue ACCOUNT_ID
cq zai zcode resets use ACCOUNT_ID --window=5h
cq zai zcode claims list ACCOUNT_ID
cq zai zcode claims claim ACCOUNT_ID PLAN_ID
```

ZCode reset-card issuance is an explicit eligibility request. Using a card asks for confirmation; a weekly card restores both weekly and five-hour quotas. Durable request identities prevent a repeated accepted action from consuming another card. An unresolved retry uses the same request identity; `--new` confirms a separate action only after the previous one has resolved. Token claims require a currently offered plan, confirmation and the provider's browser verification. Status and offer listing never issue cards or claim plans. No ZCode issuance, card-use or claim schedule is enabled automatically. ZCode's advertised charging coefficient and promotional eligibility are applied by its server; CQ does not multiply displayed quota to simulate them.

On macOS and Windows, the CQ background service checks saved ZCode browser logins for new offers every minute and sends a desktop notification. Open ZCode to claim an offer. Use `cq zai zcode status ACCOUNT_ID` to see the reported balance and expiry.

### Desktop notifications

CQ sends local desktop notifications while its background proxy runs on macOS or a Windows MSI installation, including WinGet. Each device remembers the events it has announced. Notification permissions and banner visibility are managed by the operating system.

Put any categories you want to mute in `disabled_notifications` in `proxy.json`, for example `"disabled_notifications": ["account_exhausted", "zcode_offers"]`. Restart the CQ service to apply the setting. The categories are:

| Category | Event |
| --- | --- |
| `zcode_offers` | A saved ZCode browser login has a new offer. |
| `account_exhausted` | An observed Codex or Z.ai quota window reaches zero. |
| `reset_announced` | A forced global Codex reset is announced. |
| `reset_available` | A banked Codex credit or Z.ai reset card becomes available. |
| `free_reset_applied` | CQ observes an ordinary Codex or Z.ai refill, or the Codex Resets feed confirms a forced global reset. |
| `reset_credit_applied` | A Codex reset credit or Z.ai reset card is confirmed applied. |

The existing `cq zai resets list`, `use` and `schedule` commands also accept saved OAuth accounts. They use the account's business identity to read and select exact returned card IDs. Scheduling remains disabled until explicitly enabled; OAuth does not require an API key or a project access token for these reset operations.

Registry refresh fetches Z.ai's native Codex model catalogue from `https://api.z.ai/api/v1/models` and advertises its models through CQ's model-discovery routes. A compatible Codex client must fetch that catalogue; the client owns picker/cache refresh timing. The native Responses route uses the saved Z.ai key through CQ's proxy. ZCode routes translate Codex Responses into the gateway's Messages protocol, including streamed output and tool continuations. CQ bridges Codex WebSocket requests over HTTP and keeps continuation history for that connection. Codex account credentials remain scoped to Codex upstream requests. CQ handles native Codex v2 compaction triggers by asking GLM for a continuation summary and returning authenticated CQ-owned compact state. On later HTTP or WebSocket requests, CQ restores that summary before forwarding to either provider, including after model or account changes. Original chat history remains with Codex. The older `/responses/compact` endpoint remains unsupported for Z.ai (`501`).

When the preferred account uses `zcode-start`, discovery uses ZCode's public model configuration and that account's current model entitlements, without requesting a paid project token. Context, output limits and reasoning choices come from this source; CQ supplies its validated Codex harness defaults. A source advertising 1,000,000 context tokens retains that value. Future models appear when both the catalogue and current entitlement advertise them. Start requests include ZCode's public source identity and preserve Codex's caller instructions in one ordered block. The Codex harness runs web search through its Search connector. ZCode Messages receives a standard function call and result. See [ZCode protocol and qualification](zcode-routing.md) for the observed billing result, native tool/compaction checks and provider capacity limits.

CQ-owned compact state uses the existing private proxy token as its key source. Retain the existing CQ proxy configuration across reinstalls or host migrations; changing that token makes previously generated CQ compact state unreadable. Provider account switching does not change this key.

CQ refreshes the provider catalogue every five minutes while running; `cq models refresh` requests an immediate refresh. New models appear when Z.ai adds them to that native catalogue for your subscription, without a CQ release or manual registry entry. Codex may retain its own catalogue cache until its next refresh. CQ caps GLM-5.3 automatic compaction at 70% of Codex's usable context window (for example, 665,000 tokens for a 1,000,000-token source window with a 95% input allowance), retaining any earlier provider limit. The cap is recalculated from downloaded metadata. GLM-5.3-Flash, GLM-5-Turbo and future models such as GLM-5.4 keep their provider defaults.

For replayable WebSocket requests, CQ ranks eligible Coding Plan accounts of the same tier and transport by weekly refill even with scheduling disabled. Earlier refills come first, with undated choices last. Each five-hour allowance covers 20% of the weekly quota. When later five-hour windows cannot cover the remaining weekly balance, the current five-hour refill becomes the spend deadline. A missing or elapsed five-hour clock preserves the weekly deadline. The proxy refreshes quota every two minutes even with alerts disabled. CQ rechecks eligibility and order after a peak hold. Start Plan stays separate. Ordinary HTTP retains the preferred eligible account. CQ tries remaining eligible subscriptions if Z.ai returns `401`, `403`, or `429` before a response starts. Each key is tried at most once per request. CQ does not replay a request after a transport error or a started response. WebSocket continuations retain full history across account fallback. HTTP requests containing an opaque `previous_response_id` stay bound to the preferred account, because that upstream state cannot safely move between subscriptions.

CQ skips subscriptions with a zero balance in an active inference quota window. A recorded future reset keeps the account out of rotation even after the quota snapshot's five-minute freshness period. The account is eligible again at reset, or if a newer quota check or CQ reset clears the exhaustion record. When quota is unknown, CQ keeps normal bounded fallback available. Route diagnostics include a redacted account hint and whether a rejected request fell back to another account.

#### Peak and off-peak hours

`cq check zai` shows `󰡴` during peak and `󰡳` off-peak, with a countdown to the next change. Peak is Monday to Friday, 06:00–10:00 UTC. Current Coding Plans charge 1× the model's base credit rate at peak and 0.5× off-peak. Legacy plans use model-specific rates. See [current credit rates](https://docs.z.ai/devpack/overview#credit-calculation) and [legacy rates](https://docs.z.ai/devpack/notice/usage-revision#usage-reference-for-legacy-plans).

```sh
cq zai peak-hold status
cq zai peak-hold disable --current
cq zai peak-hold enable
cq zai peak-hold disable
```

Use `cq zai peak-hold disable --current` to let waiting requests proceed until 10:00 UTC. The pause survives a proxy restart and expires automatically. Outside peak hours this command leaves future windows alone. Use `enable` to end a pause early or `disable` without a flag to turn the hold off permanently.

The proxy checks for changes every five seconds. Waiting requests resume on the same connection when the hold lifts. No service restart or resubmission is needed. `status --json` reports the saved preference in `enabled` and includes `disabled_until` only during a pause.

The countdown is green off-peak, yellow in the final hour before peak, and red during peak. Bold red means the hold applies.

Peak hold defaults to off. While enabled, CQ waits before dispatching new paid Coding Plan requests during peak. Requests already accepted by Z.ai continue. The next request in a multi-step turn can wait until off-peak, then CQ refreshes its account selection and sends it. WebSocket clients receive control-frame pings during the wait. A client that cancels, disconnects, or reaches its own timeout ends that request. ZCode Start and other providers are outside the hold. Paid 5-hour window priming also waits until off-peak.

Start dormant 5-hour windows with a minimal request, or enable automatic priming:

```sh
cq zai prime now
cq zai prime enable
cq zai prime status
cq zai prime disable
```

Automatic priming starts with the next CQ runtime launch. It checks each saved account independently, skips active or exhausted windows, and records dispatch before sending so a crash or uncertain result cannot repeat quota consumption within five hours. Weekly windows start with the subscription and do not need priming. Model selection uses Z.ai's current native catalogue and prefers a Flash model. Priming never consumes reset cards.

Inspect reset cards and use an exact card with default-No confirmation:

```sh
cq zai resets list
cq zai resets use ACCOUNT_ID --window 5h --credit CARD_ID
```

Weekly cards restore both weekly and 5-hour quota. A successful reset restarts the corresponding reset timer. CQ checks availability again after confirmation, saves intent before dispatch, and retains the same request ID if an operator explicitly retries an uncertain result. It never substitutes another card for an unresolved attempt.

Fixed-date schedules remain disabled until explicitly enabled:

```sh
cq zai resets schedule add ACCOUNT_ID --at RFC3339 --window 5h --credit CARD_ID
cq zai resets schedule status
cq zai resets schedule enable
cq zai resets schedule disable
cq zai resets schedule remove ENTRY_ID
cq zai resets schedule cancel
```

Replace `RFC3339` with a future timestamp including its timezone, before the selected card expires. Enabling prompts before accepting automatic card consumption; `--yes` supplies explicit non-interactive consent. Enabled schedules pick up changes without restarting CQ. Each entry binds one exact account and card. Interrupted or uncertain execution remains visible and is not automatically repeated. Existing dates remain pinned. To let CQ also plan from available personal cards, use:

```sh
cq zai resets schedule enable --adaptive
cq zai resets schedule status
```

Adaptive mode refreshes the local plan as quota and card inventory change. It models each account's 5-hour and weekly windows together. A short reset can restore usable capacity only while weekly quota remains. A weekly card can restore both windows when weekly quota is exhausted. CQ favours a natural refill when it can still use the card later, verifies depletion before sending an adaptive reset, and leaves any uncertain redemption for inspection. Use `enable` without `--adaptive` to run fixed dates only, or `disable` to stop both. This schedule is local to the running CQ instance.

`cq check zai` shows available cards, known expiry, and planned or pinned resets beneath the matching account window. It shows a pace target when CQ can estimate the work needed to use an expiring card. The aggregate shows an expiry only within 24 hours. The Z.ai personal card API uses UTC+08:00 for timestamps that omit an offset.

A fresh adaptive plan can advance a reachable, at-risk card deadline ahead of a later natural deadline for replayable WebSocket input. HTTP preferences and opaque continuation bindings retain their existing order.

See [Z.ai's Codex setup](https://docs.z.ai/devpack/tool/codex) for the supported Responses endpoint and model capabilities.

### CodexBar Z.ai discovery

CQ also reads personal/global Z.ai Coding Plan keys configured in CodexBar.
`ZAI_API_KEY` selects only its corresponding account, preferring a saved OAuth
account when exact ownership was previously verified. Borrowed keys are identity
verification candidates, not independent accounts. Unresolved sources stay out
of account lists, quota totals, priming and routing; a credential-free diagnostic
reports incomplete verification. Explicit CQ-owned API-key logins remain usable.
Borrowed credentials never enter CQ's write/removal paths.

Browser login verifies existing subscription keys against the OAuth account's
personal projects. A full key match replaces the CQ-owned key with OAuth and
records an opaque alias to suppress any borrowed duplicate. CodexBar's key stays
in CodexBar. Existing browser logins also gain aliases during quota refresh and
`cq zai accounts`, without signing in again. These refreshes append aliases only;
they preserve saved credentials, routes and logical account preference. Known
aliases need no further identity reads. Request-time account discovery stays
local and read-only. Removing the OAuth login leaves its borrowed keys unresolved
and excluded. A later login with an already verified key retains the OAuth account.
Paid Coding Plan and Start Plan are separate quota pools. A paid API key never
collapses into a `zcode-start` login or changes its selected billing route.

If ownership reads fail, CQ saves the browser login, preserves existing keys and
reports the limitation. Ambiguous CQ-owned keys and keys belonging to different
accounts remain separate; unresolved external keys are excluded. CQ does not
deduplicate or delete keys by matching a label,
email or key prefix. Explicit local key cleanup remains available through the
existing `cq zai remove --api-keys` command after a saved browser login; it is
not an automatic same-account upgrade and never modifies CodexBar.

### Grok

Use `cq grok login`, `accounts`, `switch ACCOUNT` and `remove ACCOUNT` for CQ-owned
subscription sessions. Login becomes preferred by default; `--no-activate`
preserves preference, and switching changes CQ's preference rather than a native
client login. `cq grok resets list` only inspects reward counts/expiry. See
[Grok subscriptions](#grok-subscriptions) for credentials, supported models,
client routing, continuation and qualification limits.

### Credential ownership

| Source | Automatic discovery/routing | Explicit changes |
|---|---|---|
| System Codex `~/.codex/auth.json` | Reads identity and available credential; never refreshes or rewrites it | `codex login --activate` / `switch` are user-directed activation |
| Eligible CQ-owned Codex accounts | Coordinator renews a ready, never-exported CQ-owned OAuth lineage | Login, activation and removal go through that coordinator |
| Declared CodexBar managed accounts | Reads only manifest-declared homes; the live coordinator owner may renew near expiry under CodexBar's lock and publish the new credential/fingerprint back | Newer owner login wins; uncertain refresh outcomes require reconciliation or owner reauthentication |
| Other external/borrowed/exported Codex credentials | Read-only; no speculative refresh | Reauthenticate with the owning tool |
| Gemini / Antigravity | Antigravity CLI owns credentials, project selection, and refresh | Run `agy login` |
| Claude CQ account store | Eligible tokens can refresh | Explicit activation also updates the client credential projection |
| Z.ai browser/API-key accounts | Browser sessions use CQ's encrypted private store; API keys are private stored credentials | Login/switch/remove/route commands; browser reauthentication when required |
| CQ-owned Grok subscriptions | Encrypted session store and adjacent private key; eligible sessions renew through CQ's owned authority | Login, CQ preference changes and removal; reauthenticate after uncertain refresh |
| Borrowed CodexBar Grok/Z.ai sources | Provider-scoped configured credentials are read/verified without adoption or renewal ownership | Repair credentials in CodexBar; CQ does not switch/remove their source records |

Codex's managed-account CodexBar integration reads its declared manifest beneath `~/Library/Application Support/CodexBar` on macOS. Grok/Z.ai use separate [provider-scoped CodexBar configuration](configuration.md#grok-credentials-and-codexbar-sources). Neither discovers arbitrary credential files by scanning the disk. The Dots `--account-source` override controls Dots discovery separately. Removing a CQ reference is not upstream account deletion or token revocation. Preserve originals and use the credential owner's sign-in flow when ownership is uncertain.

### Token refresh

```bash
cq refresh
cq agent install
cq agent uninstall
```

`cq refresh` refreshes eligible Claude, Codex, CQ-owned Grok and OpenCode Go OAuth credentials before expiry. Borrowed CodexBar Grok credentials remain read-only. Complete installers schedule this work using the platform user service manager. Expired accounts or uncertain rotating-token outcomes can still require interactive login with their credential owner.

The scheduled job renews eligible CQ-managed Codex sign-ins that have expired or will expire within 30 minutes. It delegates renewal to the running credential owner or takes ownership when the service is absent. If a renewal fails, CQ continues through the remaining accounts, reports a failure count, and exits with a non-zero status. Successful renewals invalidate the quota cache even if another account fails.

If the same Codex account has a verified, usable external sign-in with more
than 30 minutes left, CQ defers renewing an already expired managed duplicate.
It still renews a managed sign-in approaching expiry. The two stores keep
separate credentials. Interactive login connects to the credential service
after browser authorisation so a service handoff during sign-in is safe.
CQ never repeats a save after losing its acknowledgement.

When the only failures are rejected Codex renewals, `cq refresh` exits
with status 42. The service reports `account_rejected` and an upgrade can
finish. Run `cq check codex` to identify any account needing attention.
A credential service outage, storage error, or mixed failure still fails
the health check.

Ordinary quota and account commands do not change background service registration. Complete installers use `cq service install`; focused `cq agent` commands remain available for maintenance.

After an explicit account switch, already-running clients or MCP servers may need reconnection to reload credential state.

## Harness capability profiles

Harness profiles select optional capabilities without creating a new chat or rewriting history. Install the CQ curation skill, then ask Codex to inspect the installed inventory and prepare a profile for the task:

First save this synthetic definition as `review-definition.json` in your working directory. It disables optional capabilities by default and enables one selected skill. Replace `repo:review` with an ID returned by your own inventory before selecting a real skill.

```json
{
  "description": "A small review capability set",
  "changes": {
    "default": "disabled",
    "skills": {"repo:review": "enabled"}
  }
}
```

```sh
cq codex harness skill install
cq codex harness inventory --project /path/to/project --json
cq codex harness profile list
cq codex harness profile show minimal
cq codex harness profile save review --file review-definition.json
cq codex harness bind minimal review --chat current
cq codex harness explain --chat current --project /path/to/project --json
cq codex harness retry --chat current --project /path/to/project
cq codex harness unbind --chat current
```

Definitions contain a description and `changes`, using `enabled`, `disabled` or `inherit` decisions keyed by stable IDs from `inventory`. `plugins`, `mcp` and `skills` each accept an ID-to-decision map; `"*"` supplies a per-kind default. `changes.default` applies to all kinds. `minimal` disables optional capabilities by default, while `full` restores native baseline choices. Multiple profile names apply in the given order. Saving or copying a definition does not bind it or enable policy. Existing names require explicit `--replace`; built-in `full` and `minimal` cannot be overwritten.

Bindings support every model. `--scope chat` is the default; `--scope project` writes `<project>/.cq/harness.json`, and `--scope global` writes CQ's private user policy. `--model` accepts an exact ID or a family with one trailing wildcard, such as `glm-*`; omit it for all models. Rules apply from global all-model and model-specific rules, through project ancestry, then chat all-model and model-specific rules. `inherit` preserves the previous decision. A first binding enables a fresh policy and requests application for a known chat after saving. Chat and project bindings preserve a disabled policy that already contains rules, saving as pending with `policy_disabled`; use `enable` or an explicit global binding to activate it. Application errors also retain the saved binding and report pending. `--chat current` uses only a validated `CODEX_THREAD_ID`; it does not search session files or chat history. `explain` reads the selected chat's model when `--model` is omitted, reports decision layers and current application status, and keeps the last application receipt separate as an audit record.

`retry` requests one new attempt for a matching failed full-mode receipt whose
current owner advertises retry support. An older full-mode owner must be updated
before retry intent can be saved. It
requires the same chat, project, model and effective profile fingerprint. It
does not rebind the profile, take the launcher's lease or interrupt a turn.
Intent is stored beside the chat's private receipt; shared policy stays unchanged
so older controllers for other chats remain compatible.
The existing full controller consumes the request at its next idle boundary;
duplicate requests for the same failure reuse their nonce. Pending, partial,
successful, stale and plugin-only receipts are refused. Re-read `explain` for
application proof; a saved retry request alone does not establish tool visibility.
A failed model or project switch keeps the observed, rolled-back runtime context
in `model` and `cwd`, and records the failed target separately in
`attempted_context`. Use that target's `--model` and `--project` for `retry` and
`explain`; retry does not claim the native context changed before idle application.

Profiles can be shared without installation paths:

```sh
cq codex harness export review > review-profile.json
cq codex harness import --file review-profile.json --name imported-review
cq codex harness profile copy review project-review --project /path/to/project
cq codex harness bind project-review --scope project --project /path/to/project --model 'gpt-*'
```

`export` writes JSON with `version: 1`, `name`, and a `definition` containing only its description and changes. `profile save --file` accepts either the raw definition or the exported envelope, using the explicit save name; `import --file` accepts the exported envelope and uses its name unless `--name` is supplied. Neither operation binds or activates the profile. Skill decisions use stable inventory IDs such as `repo:review`, not absolute paths. User definitions live in CQ's private `harness.json`; an explicit `--project` saves definitions and rules in that project's `.cq/harness.json`. Project writes promote legacy policy without enabling it or changing its existing choices.

The legacy GLM shortcuts remain available:

```sh
cq codex harness enable
cq codex harness project /path/to/project minimal
cq codex harness chat CHAT_ID full
cq codex harness chat CHAT_ID auto
cq codex harness status --chat CHAT_ID --model glm-5.3 --project /path/to/project
cq codex harness disable
```

With legacy policy enabled, GLM defaults to `minimal`. A chat override wins over the deepest matching project directory; `auto` removes an override. These shortcuts keep their GLM-only meaning after promotion to the newer format. Saving a legacy override does not enable policy.

On Windows, quit Codex Desktop and run `cq codex harness launch` from PowerShell. Use the native Windows execution environment in Codex Desktop. This launcher starts the official installed app with CQ's profile controls. Start menu launches use the stock app-server. For `explain` on Windows, pass the chat's model with `--model`.

On macOS, a standard ChatGPT launch can apply per-chat plugin exclusions on a later eligible turn after CQ observes a native request. The CQ launchers for macOS and Windows also control standalone MCP servers and fresh skill catalogues before context assembly. CQ reloads existing chats only at idle boundaries and retains their ID and history. Another native subscriber can retain the previous configuration after a successful reload. CQ verifies runtime controls and records retained or unverified changes as `partial`. Core tools, project instructions and historical catalogue text remain available.

Codex Search is a core harness capability. CQ profiles, including Minimal and complete allowlists, retain the Search connector when native app settings allow it. CQ's third-party Codex model entries select this connector so the inference provider receives a function call and its result. Search requires Codex's normal account, workspace and app access.

Newer native SDKs can remove skills from the current catalogue without publishing a removal message. A model repeating an earlier catalogue is therefore not proof that those skills remain enabled. Removing capabilities also preserves tokens already published in history; a later normal compaction builds a fresh catalogue from the current selection.

Native subagents inherit their parent's capability configuration. A child of a minimal parent starts minimal. Internal native spawns do not cross the launcher's chat-start hook, so CQ cannot independently apply a different model-based profile before that child's first turn. Start a separately managed chat when that distinction is required. A fresh stock native process restores its normal global capabilities when resuming a chat previously run through the launcher.

CQ saves the original plugin exclusions privately, retains them across broker restarts, and requests restoration when the profile returns to `full`, the model changes, or policy is disabled. Restoration can remain `partial` while another subscriber retains the configuration. If user changes diverge from CQ's saved exclusions, CQ preserves them. Desktop lacks an atomic plugin-list comparison, so CQ checks fresh settings before updating and guards the current model and reasoning effort. `status --chat` reports the last recorded application scope and state, separately from a policy preview. `changes.reset: true` first clears inherited capability choices before applying that definition's changes. Use it only for an intentional fresh baseline. Profiles are disabled by default and stored in CQ's private `harness.json`; per-chat receipts share ownership between the standard controller and launcher.

## Connecting a client

Compatible clients include desktop applications as well as terminal clients. ChatGPT Desktop's Codex chats use a Codex app-server backend; that backend can send supported model requests through CQ. Claude Code and compatible API clients can also connect. This does not make every desktop app or every ChatGPT conversation a CQ client: the application must support the required API, endpoint and authentication configuration.

Install CQ with a complete installer, sign in to the relevant provider, and check `cq service status --json` first. A portable binary can instead run `cq proxy start` in a foreground terminal. The default endpoint is `http://127.0.0.1:19280`; substitute your configured port. Keep it on loopback.

### Claude Code

With a recognised signed-in Claude credential, start a fresh terminal client using the local endpoint:

```sh
ANTHROPIC_BASE_URL=http://127.0.0.1:19280 claude
```

For PowerShell, set `$env:ANTHROPIC_BASE_URL = 'http://127.0.0.1:19280'`, then start `claude`. The setting belongs to that shell/client process. Close the client and remove the variable to restore its ordinary endpoint. CQ accepts recognised Claude OAuth credentials or its generated local bearer; it does not forward that local bearer upstream. Anthropic model requests route to Claude; supported GPT/o-series Messages requests translate to Codex Responses.

### Codex CLI

CQ proxies the native OpenAI provider's Responses API. Keep the client's native
provider and existing recognised OpenAI sign-in, then point a fresh client at
CQ with `OPENAI_BASE_URL`. Install a compatible Codex client separately; its
endpoint configuration syntax is owned by that client. First obtain a model ID
from `cq models list --provider codex`, `--provider zai` or `--provider grok`
that your account can use. Grok requires an entitled Responses-backend model;
follow its [provider-specific limits](#grok-subscriptions).

Start the client with the endpoint scoped to that process:

```sh
OPENAI_BASE_URL=http://127.0.0.1:19280 codex
```

For PowerShell, set `$env:OPENAI_BASE_URL = 'http://127.0.0.1:19280'`, then start
`codex`. Close the client and remove the variable with
`Remove-Item Env:OPENAI_BASE_URL` to restore that shell's ordinary endpoint.

Choose a real model in the client. A prompt such as “Reply with PONG” sends an
actual model request and uses that provider's quota. Inspect the client result
and a matching CQ trace when diagnostics are enabled. CQ accepts recognised
native Codex credentials on its OAuth-compatible routes. Keep native account
credentials in their existing credential store. A model registry entry does
not itself connect a client to CQ.

### ChatGPT Desktop integrations

For **Codex chat account routing** through the [CQ launcher](dots.md), open
`ChatGPT via CQ` or run `cq codex dots start`. The launcher sets
`OPENAI_BASE_URL` to CQ's configured loopback Responses endpoint, normally
`http://127.0.0.1:19280`. The app and its child Codex app-server inherit that
endpoint while using the native OpenAI provider and existing sign-in. CQ acts
as that provider's proxy. Keep the native provider selected; endpoint routing
belongs to the launch environment. Preserve the client's existing configuration
and native account credentials.

The endpoint must reach the app-server process. Exporting a base URL in one
terminal does not configure an app launched from the Dock. Start through the
CQ launcher to supply its routing environment.

Check which provider/configuration the running app actually uses and coordinate
any reload or restart with the user. For launcher-managed sessions, check
`OPENAI_BASE_URL` in the app and child Codex app-server environments, then verify
a request from a real Desktop Codex chat against a matching CQ trace. Inspect
configured and effective HTTP and WebSocket routing modes before claiming
account load balancing. Ordinary model-request routing does not require a US
tunnel or CQ Network. It does not route cloud work that never reaches this
Mac's proxy.

Normal ChatGPT launches can use the optional [native network integration](configuration.md#native-chatgpt-network-routing). It requires the signed macOS companion, WireGuard and explicit activation. Usage response handling has an additional certificate-trust step. These are separate from account routing and from [multi-account Dots](dots.md), which requires launching through `ChatGPT via CQ` or `cq codex dots start`.

## Local proxy

`cq proxy` binds to loopback, routes Claude, Codex, Z.ai and supported Grok traffic, and publishes local model metadata. It supports Anthropic Messages clients plus native Codex Responses HTTP and WebSocket traffic, including compact, search, image, and realtime/live routes used by supported clients. Endpoint and capability support varies by provider: Grok models require Responses, not Anthropic Messages, and do not inherit every native Codex route. The retired `/app-server` compatibility endpoint returns `410 Gone` with guidance to run Codex app-server locally and route its outbound Responses traffic through cq.

### Service lifecycle and status

The complete lifecycle is `cq service install`, `upgrade`, `restart`, `status` and `uninstall`. Installation/removal normally belongs to the package manager. The explicit `upgrade` retained-runtime handoff is macOS Homebrew-specific; Linux/Windows still support ordinary package replacement and service reconciliation, but not that command's retained-runtime protocol. See [Homebrew upgrades](homebrew-upgrades.md). Platform jobs are macOS LaunchAgents, Windows tasks `\cq\Proxy` / `\cq\Refresh`, and Linux user units `cq-proxy.service`, `cq-refresh.service` / `cq-refresh.timer`.

macOS Homebrew upgrades retain the proxy listener, stop admitting new work, drain each current turn, and select verified runtime copies. Finished WebSocket chats reconnect while other turns finish. First adoption needs a maintenance window. See [Homebrew upgrades](homebrew-upgrades.md).

Complete installers own service installation and removal. Use `cq service` to
inspect or restart both package-owned components together:

```bash
cq service status --json
cq service restart
```

`cq service install` and `cq service uninstall` expose the same transaction for
development and repair work. Package hooks call them automatically; users do
not need them after a complete install.

Focused proxy commands remain available for foreground and compatibility work,
but do not form a complete installation:

```bash
cq proxy start
cq proxy start --port 19280
cq proxy start --migrate-legacy-managed
cq proxy install
cq proxy restart
cq proxy uninstall
```

`--migrate-legacy-managed` explicitly adds routing identity metadata to legacy CQ-managed Codex records. Ordinary startup does not perform this migration.

Bare `cq proxy status` performs a compatibility health probe. Inspection forms with flags reconcile desired configuration, service owner, listener, process, runtime health, and data-plane evidence:

```bash
cq proxy status                    # Compatibility /health JSON probe
cq proxy status --human            # Reconciled human summary
cq proxy status --json             # Reconciled stable JSON envelope
cq proxy status --strict --json    # Non-zero when reconciled state is unhealthy
cq proxy status --timeout 10s
cq proxy status --instance-state-root PATH
```

`GET /health` proves runtime reachability only; strict status checks broader ownership and runtime facts.

On Windows, the MSI asks a compatible proxy to stop admitting new requests
and finish active streams and WebSocket turns before replacing its executable.
If the drain fails, the installer leaves the predecessor running. A proxy
without drain support needs all clients to disconnect for the first upgrade.
The Windows listener closes during replacement, so new connections may need
to retry. Desktop adoption has its own idle checks.

On Windows, reconciled status checks the registered proxy task, its listener,
and local health. After a proxy restart, strict status stays degraded until
the running proxy observes a completed Codex HTTP or WebSocket response.
The process keeps only a count for this check. No synthetic request is sent.
A failed health check or a change of listener ownership still blocks a healthy verdict.

### Client routing

Point Claude Code-compatible traffic at `http://127.0.0.1:19280` with `ANTHROPIC_BASE_URL`. cq accepts its generated local bearer token and known Claude OAuth tokens, routes Anthropic models to Claude, and translates supported GPT/o-series Anthropic Messages requests to Codex Responses. Native Codex clients use Codex HTTP/WebSocket routes without Anthropic translation.

Core behaviour includes:

- model-registry-first provider selection with prefix fallback;
- Claude/Codex multi-account routing, plus separate Z.ai and Grok subscription selection contracts;
- quota/capacity-aware fair selection;
- account eligibility and explicit allowlists;
- hard continuity for bound Codex turns/sessions;
- HTTP per-turn routing and WebSocket connection-aware routing;
- bounded failover before response commitment;
- optional request headroom compression (`cache` or `token` mode);
- durable leases and retention for Codex continuity;
- automatic model-registry publication and drift repair.

### Pins, defaults, and priming

```bash
cq proxy pin                              # Show Claude and Codex pins
cq proxy pin claude EMAIL_OR_UUID
cq proxy pin claude --clear
cq proxy pin codex EMAIL_ALIAS_OR_KEY
cq proxy pin codex --clear

cq proxy default codex EMAIL_ALIAS_OR_KEY
cq proxy default codex --clear

cq proxy prime status
cq proxy prime enable
cq proxy prime disable
```

Claude pin changes hot-reload. Codex pin/default/priming changes require proxy restart. A Codex pin affects new and unbound work but does not break existing hard continuity.

### System account reserve

The running CQ service can protect a percentage of one Codex quota window for the current system account.
The reserve follows the system account when it changes. Other accounts remain available under their existing routing rules.

```bash
cq proxy reserve windows                     # List available window selectors
cq proxy reserve set --window 7d --percent 2   # Protect the final 2% of weekly quota
cq proxy reserve status
cq proxy reserve status --json
cq proxy reserve disable                     # Release the reserve until this window resets
cq proxy reserve enable                      # Re-enable the reserve policy
cq proxy reserve clear                       # Remove the configuration
```

Use the selectors from `reserve windows` for scoped limits, such as `7d:gpt-reserve` or `5h:gpt-5.3-codex-spark`.
The commands require the running service. Changes apply immediately and survive service restarts.

At or below the threshold, the system account becomes unavailable to routing. Pools can continue through their other eligible accounts.
Pinned work receives HTTP 429 or the equivalent WebSocket usage-limit error when its account reaches the reserve.
The reserve applies to the account, not to a pool or its aggregate percentage.

CQ makes reserve available for useful work when the next executable reset in
your enabled accepted schedule targets the system account. A reset for another
account keeps it protected. It also releases reserve before a natural reset when
the estimated time needed to consume it, plus five minutes, reaches that reset's
deadline. With no usable demand estimate, only the final five-minute margin
applies. `reserve status` reports `scheduled_reset` or `natural_reset` during
automatic release; the configured reserve remains enabled.

Adaptive reset planning excludes protected capacity from ordinary availability,
so it can reset an empty account without waiting for the system reserve to drain.
Stale or invalid plans, earlier blocked resets and unresolved reset attempts do
not authorise scheduled release. Fresh refill evidence restores protection.

`disable` requires fresh usage and reset evidence. A confirmed natural or forced reset restores protection automatically.
CQ never consumes a reset credit for this feature. A system account change also removes the previous account's temporary bypass.

The service consumes live response telemetry and refreshes usage in the background.
Polling follows Codex's 60/30/15/5-second cadence as usage approaches exhaustion; the reserve threshold can shorten that interval.
Concurrent refreshes share one request per account. Failed reads wait at least 30 seconds and honour longer `Retry-After` values.
If selected-window data exceeds its refresh interval plus 10 seconds, CQ temporarily excludes the protected account until fresh data arrives.
Already-running requests and usage outside CQ can cross the threshold before CQ receives an update.

### Capability policy and session pools

Initialise a private absolute state directory once, save its configuration, then restart the runtime at a suitable boundary so it opens that authority root. With the service running, prefer `pool set` and `session bind` over editing authenticated state files.

Advanced policy commands manage authenticated, capability-aware Codex account pools and privacy-safe session bindings:

```bash
cq proxy policy initialise --state-root DIR
cq proxy policy apply --file FILE
cq proxy policy status
cq proxy policy pool set NAME --account ACCOUNT --account ACCOUNT [--value VALUE]
cq proxy policy pool rename OLD_NAME NEW_NAME
cq proxy policy pool value NAME VALUE
cq proxy policy session bind --pool NAME --session-id ID
cq proxy policy session show --session-id ID
cq proxy policy session list
cq proxy policy session unbind --session-id ID
cq proxy policy session digest --session-id ID
```

For a synthetic two-account example, replace the addresses with unique entries from `cq codex accounts`, and use the actual native session ID/link where supported:

```sh
cq proxy policy pool set Research --account alice@example.test --account bob@example.test --value 10
cq proxy policy session bind --pool Research --session-id YOUR_SESSION_ID
cq proxy policy session show --session-id YOUR_SESSION_ID
cq proxy policy session unbind --session-id YOUR_SESSION_ID
```

`pool set` replaces that pool's member selection; omitted `--value` preserves an existing value. `pool rename` preserves pool identity and its session bindings. Values are unsigned 32-bit integers. Names are case-insensitive selectors with preserved display casing; quote names containing spaces. Inspect status before and after a change. `apply --file` is the full-document operator path; its schema and generation rules are in [configuration](configuration.md#routing-policy-documents).

Session selectors accept `--session-id`, `--session-id-stdin`, or a full keyed `--digest`. Live policy operations use authenticated loopback control; explicit `--state-root` supports offline state.

Pool names are case-insensitive selectors and retain their configured display casing. For unbound work, an adaptive weekly plan ranks eligible accounts by the next opportunity to spend quota before it is replaced. This includes actionable credit deadlines and natural weekly refills in their final 24 hours. CQ sends work to the first ranked account that can serve the request. At otherwise equal credit deadlines, draining a smaller balance first can secure a redemption sooner. Without an adaptive priority, the ordinary near-refill rule still applies. CQ uses fresh quota for the requested model and can switch away from soft affinity at a new turn.

When expiry priority ties or no account qualifies, ordinary routing preserves the current Codex system account for other clients and favours lower-value pools within each tier. Hard continuation bindings, explicit pins, session-pool restrictions, and the configured quota reserve still apply.

Bindings select one exact session at a time. To keep several related chats
within the same account group, bind each to the same pool. CQ does not provide
an automatic parent/child session-family or conversation-bundling command.

After a Codex WebSocket server overload, CQ remembers the affected account and
model across chats and prefers another eligible account with confirmed quota
when planning a new portable turn for that model.
If the ordinary alternatives lack confirmed quota, CQ can probe one compatible
account that previously reached its limit and now has confirmed included quota
for the model's required buckets. CQ also checks overload advice when every
eligible account has a prior quota-exhausted mark.
Account pins and bound continuations still apply. CQ does not replay an
admitted request after an overload.
Account pools are separate from harness profiles, which select tools, plugins,
MCP servers and skills rather than provider credentials.

### Cyber-aware routing

In Codex Remote, select a model labelled `· Daybreak Blue` or
`· Daybreak Red` to request that programme. CQ adds a separate entry for
each available programme on visible models in the signed-in account’s native
catalogue. The entries retain the original reasoning efforts. The local
Desktop picker keeps its own toggle.

CQ sends the original model ID and the native per-turn programme to Codex.
Selecting an ordinary model again clears the toggle and requests standard
routing. On resume, Codex supplies a saved toggle. If the account offers
both programmes for the same model, select the desired variant again because
the toggle alone does not distinguish them.

Use this when some Codex accounts have Cyber access and ordinary accounts do
not. With routing-policy authority configured, CQ reads each account's own
model catalogue and reconciles a generated `Cyber` pool from explicit access
programme evidence. Background discovery runs every five minutes. Inspect
`cq proxy policy status` for the current policy instead of manually declaring
unknown accounts eligible.

When a turn explicitly requests Daybreak and routes through the `Cyber` pool,
CQ binds the chat's session to that pool. While Daybreak remains enabled, later
turns and prewarms that omit `access_programs.cyber` use the pool binding.
During an active `/goal`,
CQ restores the programme on a turn only when Codex omitted the field and the
chat's saved Daybreak toggle is still enabled. CQ reads the toggle for each
continuation. Disabling the saved toggle selects ordinary routing for omitted
fields. A turn with `access_programs.cyber` set to `standard`
clears the automatic binding and uses the chat's existing ordinary routing
policy. Requests that specify an active programme still check the particular
account, model and programme. Failed/absent discovery is unknown rather
than an explicit denial, while a confirmed upstream access denial temporarily
excludes that exact combination. Do not fabricate capability evidence or imply
that binding an account to a pool enrols it in an upstream programme.

### Lease redistribution and invalidation

```bash
cq proxy leases redistribute
cq proxy leases invalidate
```

Redistribution schedules all existing Codex chats for fresh account selection at
the next safe request boundary. Active responses finish unchanged; confirmed
included quota is preferred over unknown or exhausted accounts within existing
pools, pins, model compatibility, and reserve rules. WebSocket account-owned
deltas use the existing reconnect/resync path before moving. HTTP continuations
with `previous_response_id` stay on their account until the client sends a
portable full-history request. Pending redistribution survives a worker restart.

Successful `cq codex resets use` and fresh detected quota resets schedule this
automatically. Redistribution itself never consumes a banked reset. Only an explicitly enabled reset schedule authorises automatic consumption. A failed reset
notification emits a warning without undoing or repeating reset consumption.

Lease invalidation clears reusable Codex account affinity across all sessions.
Active requests and required continuity remain unchanged. Each next eligible
request selects again using current pool membership and account capacity.

### Rescue mode

Rescue requires a configured `proxy_resilience_state_dir`. To set it up, run
`cq proxy policy initialise --state-root DIR` with an absolute directory and
restart the CQ proxy. For example, on Windows, use PowerShell to initialise
the state once under CQ’s local data directory. The standalone listener needs
a successful normal startup before it can accept rescue commands.

```powershell
cq proxy policy initialise --state-root (Join-Path $env:LOCALAPPDATA 'cq\state\resilience')
cq proxy restart
```

Rescue bypasses CQ account selection, reserve, and extra-credit checks without changing your saved settings. The upstream account may incur charges. Exit rescue to resume normal controls.

Rescue keeps the configured Codex egress route, including
WireGuard. If that route is unavailable, rescue traffic can stall too.

```bash
cq proxy rescue enter
cq proxy rescue status
cq proxy rescue exit
```

Rescue mode is durable, local-token authenticated, and loopback-only. It lets operators move traffic through a bounded recovery path without sending control credentials upstream.

## Codex validation and operational controls

These commands exist for controlled validation, rollout, and recovery. Use each command's help before mutation.

### Installed routing validation

```bash
cq codex validate capture --input FILE --output FILE --content-encoding ENCODING --metadata FILE
cq codex validate http --client-build BUILD [--state-dir DIR]
cq codex validate websocket --client-build BUILD [--client-executable PATH] [--state-dir DIR]
cq proxy validate-http --port CANDIDATE_PORT
```

Validation checks current installed-listener readiness against cq/client builds, request/response evidence, and process attestation. `proxy validate-http` refuses live port `19280` and does not change shared proxy configuration.

### Routing canary

```bash
cq codex canary start
cq codex canary status
cq codex canary stop
```

Canary start requires enforced HTTP routing and disabled payload diagnostics. Stop requests a drain; it does not discard active continuity.

### Isolated candidate lifecycle

The full candidate command grammar and retained evidence requirements are in [release operations](releases.md). Ellipses below mark operator-supplied arguments, not runnable commands.

```bash
cq proxy candidate prepare ...
cq proxy candidate status --instance-state-root PATH
cq proxy candidate client-bearer-barrier refresh ...
cq proxy candidate start ...
cq proxy candidate artifact switch ...
cq proxy candidate validate-release ...
cq proxy candidate receipt show ...
cq proxy candidate stop ...
cq proxy candidate remove ...
```

Candidate validation uses an isolated state root, explicit port, pinned source/release/client digests, explicit credential mode, bounded timeouts, authenticated runtime control, client-bearer barrier, and retained receipts. It never uses installed listener or ambient credentials. Read-only credentials and payload capture require explicit confirmation; removal requires explicit state-loss confirmation.

### Durable operations

```bash
cq operation status
cq operation status --operation-id ID --json
cq operation recover --operation-id ID --json
```

Durable operation inspection returns active, retained terminal, or idle state. Recovery reconciles exact operation identity instead of starting unrelated work.

### Legacy credential endpoint maintenance

See [release operations](releases.md) and command help for snapshot, ticket and confirmation requirements. The transition examples are an operation sequence; replace ellipses with that operation's exact inputs.

```bash
cq proxy endpoint inspect-legacy
cq proxy endpoint transition-legacy prepare ...
cq proxy endpoint transition-legacy resume ...
cq proxy endpoint transition-legacy activate ...
cq proxy endpoint transition-legacy finalise ...
cq proxy endpoint transition-legacy rollback ...
```

Ordinary cq/proxy startup never performs legacy endpoint maintenance. Inspection is read-only. Transition steps require explicit snapshots/tickets, stopped-and-drained or healthy-candidate confirmations, and retain rollback state.

### Codex Stop hook and efficiency receipt

```bash
cq proxy hook codex-stop
```

Configured as a Codex `Stop` hook through the client's own hook mechanism, this command reads hook JSON from stdin, performs an authenticated loopback lookup, and returns a privacy-safe `systemMessage`. The required input fields are `hook_event_name: "Stop"`, nonempty `session_id` and nonempty `turn_id`; a missing receipt produces `{}`. Configure the command in the installed client's supported hook format; CQ does not install the hook automatically. Receipt summarises recorded route state, transport, pool/account hint, model/effort, route reason, and observational no-affinity comparison. Recorded state can be planned, attempted, completed, failed, rejected, or indeterminate. Receipt does not include prompts, transcripts, raw IDs, or credentials and does not change routing.

## Model registry

```bash
cq models refresh
cq models list
cq models list --json
cq models list --provider codex
cq models list --provider anthropic
cq models list --provider zai
cq models list --provider grok
cq models list --provider opencode-go

cq models overlay add --provider codex --id NEW_MODEL_ID --clone-from NATIVE_MODEL_ID
cq models overlay remove --provider codex --id NEW_MODEL_ID
cq models overlay prune
```

The running proxy refreshes upstream models every five minutes. Each Codex fetch resolves the current installed client version, so Desktop upgrades take effect without restarting CQ. Failed fetches retain the last usable models. Use `cq models refresh` for an immediate refresh.

Registry refresh merges provider sources with local overlays, validates entries, and publishes:

- CQ-owned Codex, Z.ai, Grok and OpenCode Go registry metadata at `model-registry.json` beneath the CQ cache root;
- Claude Code capability cache at `~/.claude/cache/model-capabilities.json` when Anthropic entries are present;
- managed Claude Code picker entries in `~/.claude.json`.

CQ serves compatible Codex clients through its model-discovery routes; it does not replace their account-scoped `models_cache.json`. The native cache is a read-only listing fallback before CQ's own registry cache exists. Once a CQ cache exists, including an intentionally empty one, it takes precedence for CQ listings. Client-side fetch/cache rules determine when a picker changes. `CLAUDE_CONFIG_DIR` selects the listing fallback and compatibility capability-cache path, but does not redirect the registry pipeline's publication at `~/.claude/cache`.

Replace `NATIVE_MODEL_ID` with an existing native ID from `models list`; `NEW_MODEL_ID` must be a real upstream-supported ID you intend to expose. An overlay does not create upstream model access. Overlays expose not-yet-native model IDs and can clone metadata from an existing model. `prune` removes overlays now supplied natively. Overlay store: `models.json` in the [platform CQ configuration directory](configuration.md#important-paths).

Proxy endpoints also expose model metadata and authenticated registry refresh/snapshot APIs for local clients.


### OpenCode Go

Run `cq opencode login` and approve the browser sign-in for your OpenCode Go
workspace. CQ verifies the workspace's Go allowance before saving the login.
Run the command again for each additional account or workspace. CQ keeps each
verified member/workspace separately; signing in to an existing one updates
that login. CQ displays each registered email and renews each access token
independently for inference, allowance checks, and `cq refresh`.

For API-key auth, create a personal key in a
[workspace subscribed to Go](https://opencode.ai/docs/console/harnesses/#get-an-api-key).
Set `OPENCODE_API_KEY` in the CQ process environment for a foreground proxy.
For a managed background proxy, store the key in `opencode-go.key` in the
[platform CQ configuration directory](configuration.md#important-paths).
If a browser login is already saved, set `"auth": "api_key"` in
`opencode-go.json` and restart the proxy to select the key explicitly. A saved
browser login takes priority by default, including when it needs sign-in again.
Remove the auth override to switch back to browser sign-in.

On Unix, the key and settings files must be owner-only (`0600`) in a private
directory (`0700`). On Windows, set a protected ACL granting Full Control to
the current user, SYSTEM and Administrators with inherited entries removed.

Run `cq models refresh` to publish Go models, then start a fresh Codex session
through your existing CQ connection. The Codex model picker uses the same
Responses route for both Go and provider subscriptions. CQ lists the union of
Go models enabled for saved workspaces, with one picker row per model. Refresh
models after changing access in OpenCode Console.

A model offered by both Go and a first-party Responses subscription appears
once. CQ prefers the first-party route. Automatic fallback to Go is opt-in.
After a definite pre-generation rejection or known lack of an eligible
first-party account, CQ can retry with full input. Provider response IDs and
encrypted reasoning state prevent fallback. Within Go, CQ distributes new
sessions across accounts that offer the selected model and keeps the selected
account for later turns. After a definite 401 or 429 before generation, a
request with full readable input can retry another eligible Go account, even
on a WebSocket that already served earlier turns. Network errors and ambiguous
responses cannot be retried safely. Recognised OpenCode response IDs,
encrypted reasoning and encrypted tool outputs stay with their original
account. OAuth refresh keeps that binding. After a restart, workspace change or
API-key rotation, resume with full readable input.

Run `cq opencode switch <email>` to choose a preferred browser login. CQ tries
that account first for portable requests on the Go route when its catalogue
offers the selected model. This also applies to eligible requests on already
open WebSockets. A definite pre-generation rejection can still fail over.

Without a binding or eligible explicit choice, CQ uses fresh workspace quota
from checks to prefer the earlier weekly or monthly refill. A five-hour limit
can block that workspace. If it is the only window it supplies the deadline.
Equal priorities rotate by workspace. Memberships sharing one budget count
once in the aggregate. A pre-generation 429 skips that workspace for the
request, while a login rejection permits another membership.

Run `cq opencode remove <email>...` to forget one or more saved browser logins
in CQ, or use `cq opencode remove --all` to forget all saved browser logins.
For an email saved for several workspaces, remove it individually with
`--workspace <id>`. CQ checks every email in a batch before removing any
login. To remove a standalone API key, clear `OPENCODE_API_KEY` or remove the
locally configured `opencode-go.key` file, depending on how you supplied the key.

When a GLM parent turn falls back from Z.ai to Go, fresh Codex workers using
the same model inherit that Go account while CQ is running. CQ passes their
task messages as ordinary text through Go's Responses endpoint.

OpenCode's [model catalogue](https://opencode.ai/docs/console/api/models#model-api)
distinguishes native Responses models from models such as GLM-5.3 that Go
translates from another API. Translated models require full readable history
instead of an HTTP `previous_response_id`. CQ expands WebSocket continuations
from its local history. CQ omits Codex's standard access programme on Go
requests and rejects other programme selections before dispatch to Go.

CQ can carry its own compacted summaries across model switches on the same
local proxy. When switching providers on a chat containing unreadable compaction
or encrypted reasoning blobs from another provider, CQ omits the unreadable
foreign ciphertext with a brief notice and continues from the remaining readable
history.

Use `cq check opencode-go` to inspect each account's 5h, 7d and monthly
allowance windows. CQ shows the remaining percentages and reset times supplied
by OpenCode. Account rows use exhausted styling when any reported window reaches
zero. CQ includes a summary by default for every shared-budget provider
with at least two accounts reporting the same window. The summary gives their
mean usable remaining percentage: an account with any reported window at zero
contributes zero to every window's mean. Each window retains its own percentage
scale. The earliest upcoming reset still considers all accounts reporting that
window.
The terminal shows `—` when no upcoming reset is available. JSON includes the
summary in `shared_budget_aggregates`, keyed by provider ID, with the optional
`next_reset_at_unix` and the raw reported and non-zero account counts for each
window.
These windows have no pace or burn projections. If CQ cannot read the limits,
the report shows `Allowance unavailable`.

Put optional settings in `opencode-go.json` in the CQ configuration directory.
Use `extra_usage` to display the workspace's Extra Usage setting:

```json
{
  "email": "you@example.com",
  "workspace_id": "your-workspace-id",
  "extra_usage": false,
  "allow_fallback": false
}
```

All fields are optional. Under API-key auth, `email` supplies the account label
and `workspace_id` identifies the workspace when checking usage. Browser
login supplies both. Set `extra_usage` to match the OpenCode Console setting
and update it if the setting changes. CQ omits this provider-wide setting from
multi-account rows because each workspace may have a different value.

Set `allow_fallback` to `true` and restart the CQ proxy to authorise automatic
requests to Go when the preferred route is unavailable. Go's own
[Extra Usage setting](https://opencode.ai/docs/console/go/#usage-beyond-limits)
controls whether those requests, and requests for Go-only models, can spend
from the workspace balance. For included usage only, turn Extra Usage off in
OpenCode Console.

## Multi-account Dots

[The Dots guide](dots.md) covers setup, launch, account discovery and shared
board binding on macOS and Windows. Installation and initial discovery can
send a setup message. `prime`, `broadcast` and a new board binding also send
messages. Read the delivery and uncertain-outcome rules before running them.

## Command and operation reference

The [complete command index](../README.md#complete-command-index) is checked against the public command tree. Use leaf help, for example `cq zai resets use --help`, for argument selectors and confirmation flags. The [release guide](releases.md) covers advanced installed validation, canary, candidate lifecycle, operation recovery and legacy endpoint transitions. Current [routing-policy types and validation](../internal/proxy/routing_policy_store.go) define the implemented policy format.

## Grok subscriptions

```bash
cq grok login
cq grok login --label Personal --no-activate
cq grok accounts
cq grok switch ACCOUNT
cq grok remove ACCOUNT [ACCOUNT ...]
cq check grok
cq --json check grok
cq models list --provider grok
cq grok resets list
cq grok resets list ACCOUNT
cq grok prime status
cq grok prime enable
cq grok prime disable
cq grok prime now
```

Grok uses browser OAuth and the Grok Build subscription service. CQ stores its
own login in encrypted `grok-accounts.json` under the private CQ configuration
directory. Its adjacent private key file is required to read that store. Normal
refresh renews only CQ-owned sessions. Login, preference changes and removal do
not modify Grok Build or CodexBar state. An uncertain rotating-token exchange
requires reauthentication rather than replaying the consumed refresh token.

Browser login becomes CQ's preferred Grok account by default. `--no-activate`
preserves the existing preference; `switch` changes only CQ's preference and does
not sign Grok Build or another native client into a different account.

The provider reports included subscription usage and the actual reset period.
The credits service can omit a zero-valued usage percentage. With a valid
current period, CQ treats that omission as zero usage, matching Grok Build.
Explicit null, malformed usage and missing or stale periods remain errors.
Optional Grok priming observes actual five-hour windows. It requires two
unused-window observations whose reset moves with the clock before sending one
minimal request through that account's native Responses model. Scheduled weekly
and already-active windows are skipped. The dispatch journal suppresses repeated
consumption after a crash or uncertain outcome. Automatic priming is opt-in and
starts on the next CQ runtime launch after `cq grok prime enable`; `prime now`
waits for a second observation when a dormant window needs confirmation.
Current weekly-only plans are a
no-op. This supports the existing quota schema, not arbitrary future changes.
Purchased credit, top-ups, public xAI API keys and monetary reporting are outside
CQ's scope. Unknown plan capacity is excluded from weighted aggregates. New and
legacy plan names are retained rather than assigned guessed multipliers.
Reports use the account-scoped `subscription_tier_display` from Grok Build's
`/settings`, rather than internal `/user` identifiers such as `GrokPro`.
If display metadata is unavailable, CQ retains the saved plan label and still
reports usable quota. Current [X Subscription tiers](https://x.ai/pricing) are
Plus, Premium, Super and Ultra; existing SuperGrok subscriptions remain valid.

Percentages represent included allowance remaining, rounded upwards for display
while exact remaining percentage controls admission. A small positive allowance
is not treated as exhausted merely because of display rounding.

CodexBar's configured Grok bearer credentials are discovered dynamically and
verified against the subscription profile. A CQ-owned OAuth login takes priority
for the same verified user/principal type/principal/team, including when its saved
account ID predates the current identity scheme. Different users, seats and teams
remain separate even when their email or label matches. Borrowed credentials are never adopted,
renewed, switched or removed. Cookies, public API keys and unverified bearer
records are silently excluded from account lists and totals. A broken external
source does not hide healthy CQ-owned accounts.

Model routing currently requires an explicit native Responses backend and known
context in the authenticated catalogue. The adapter translates supported Codex
custom/namespaced tools to functions, restores their identities in results and
streams, and shares CQ's HTTP/SSE/WebSocket machinery. Function descriptions
retain custom grammar instructions; Grok does not thereby enforce that grammar.
Non-Responses models are not advertised as supported. CQ compacts through a
subscription Responses summary request and seals the result using the same CQ
state format as Z.ai. The subscription service does not expose the public API's
standalone compaction endpoint. No separately billed API fallback is used.

For unbound work, Grok checks earlier cached allowance deadlines first.
Ties and absent observations retain preference and source order. Each probe
checks the account's own model catalogue and live included quota. If a refill
moved the deadline later, CQ checks for an earlier eligible alternative. Unavailable or ineligible candidates can be
skipped before inference dispatch. After dispatch, CQ does not retry that
inference on another account. Native continuation and each WebSocket session
retain their producing account/model. Grok does not use Codex's fairness planner,
account pools, reserve or reset controls.

Native continuation response IDs and opaque state are bound to their producing
account and model in the current process. CQ retains the original native
reasoning container to undo client serialization changes; ciphertext stays
unchanged. This cache has an entry limit and a byte limit. After eviction or a
worker restart, unknown native opaque state
requires a fresh conversation with full readable input. CQ does not replay an
uncertain admitted inference request or fall back to separately billed API access.
CQ-owned summary state remains readable while its local proxy token is retained.
It reads included quota before dispatch and does not enable extra usage settings;
the provider still controls accounting between that read and the request.

`resets list` reads reward counts and expiry dates without exposing redemption
identifiers or consuming rewards. No reset redemption or scheduling is implemented.
Endpoint acceptance and entitlement are account-dependent; an unavailable read
is not reported as zero rewards.

Live qualification on 6 November 2026 verified browser login, rotating renewal,
included quota and the account-specific model catalogue on a GrokPro subscription.
With app-bundled Codex `0.167.0-alpha.3.2`, each model below completed local tools
before and after CQ compaction, two compactions in one conversation, and exact
recall of a marker and the changed file token on both transports.

| Model | HTTP | WebSocket |
| --- | --- | --- |
| `grok-4.7` | Passed | Passed |
| `grok-4.7-build-fast` | Passed | Passed |
| `grok-4.6` | Passed | Passed |
| `grok-4.5` | Passed | Passed |

Qualification covers these model IDs and client version on a personal GrokPro
subscription. Near-exhaustion and provider extra-usage behavior remain
unqualified.

The opt-in `TestGrokLiveSubscriptionLogin` check uses an isolated profile and performs
login/profile/quota/catalogue reads only. Set `CQ_GROK_LIVE_LOGIN=1` and an absolute
`CQ_GROK_LIVE_CONFIG`, then run it with `go test -race -count=1 -v ./cmd/cq -run
'^TestGrokLiveSubscriptionLogin$'`. It does not run inference or change billing.
`TestGrokLiveSavedSubscription` reuses a saved profile for read-only checks when
`CQ_GROK_LIVE_SAVED=1`. The separate
`TestGrokLiveInstalledToolsCompactionAndContinuation` proxy test requires
`CQ_GROK_LIVE_TEST=1` and spends subscription quota through an isolated listener.
`CQ_GROK_LIVE_MODEL` selects an entitled model; its default is the first eligible
catalogue entry. The installed client receives only a temporary loopback token.
