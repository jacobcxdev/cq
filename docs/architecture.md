# Architecture and ownership

CQ is a Go CLI with quota reporting, account management, a local API proxy and
platform services. The native macOS companion is a separate Swift/Xcode product.
User commands and configuration are documented in the [README](../README.md).
Development checks are in [CONTRIBUTING](../CONTRIBUTING.md); delivery gates are in
[the release guide](releases.md).

## Package map

| Owner | Responsibility |
| --- | --- |
| `cmd/cq` | Kong command tree, explicit command dispatch, dependency wiring, platform service adapters and installed validation |
| `cmd/cq-install`, `internal/installer`, `internal/installstate` | Official archive installation, verified downloads, ownership, transactional replacement and rollback |
| `internal/app` | Concurrent provider fetch, reports, account operations and reset orchestration |
| `internal/provider/{claude,codex,gemini,zai,grok}` | Provider-specific account, authentication and quota contracts |
| `internal/auth`, `internal/keyring` | Shared browser/OAuth helpers and legacy Claude credential backends |
| `internal/quota`, `internal/history`, `internal/aggregate` | Domain windows, observed burn estimates, aggregate pace/gauges and reset simulation |
| `internal/output` | TTY model/renderer and JSON output |
| `internal/proxy` | Supervisor/worker runtime, routing/continuity, policy, private control, transport and validation evidence |
| `internal/modelregistry` | Native catalogues, account-scoped discovery/cache, overlays and client projections |
| `internal/codexdesktop` | Desktop runtime, launcher, app-server adapter, model picker, and provider integration |
| `internal/dots` | Account-bound Dot identities, discovery, sidebar ordering, and event routing |
| `internal/harness` | Scoped capability policy, full inventory, native controller, application receipts and embedded curation skill |
| `internal/fsutil`, `internal/userdirs`, `internal/httputil`, `internal/cache` | Secure/testable filesystem operations, platform roots, bounded HTTP and quota cache |
| `internal/tools`, `.github/scripts`, `scripts` | Release, native package, installed-client and retained-authority verification |
| `native/macos-network` | Signed host/system extension, source admission and authenticated TCP/UDP transport |

## Quota reporting

The reporting path has two phases: fetch provider results, then build/render a
report. `Runner.BuildReport` starts selected providers concurrently and recovers
panics at the external-call boundary. Claude, Codex, Z.ai and Grok support multiple
accounts; Gemini uses one Antigravity account. Z.ai has account-specific quota
surfaces, while Grok reports included subscription quota over its actual period.
Each provider returns classified
`quota.Result` errors rather than exposing credential material or raw responses.
Independent account/profile/usage work can run concurrently, with recovery in
each goroutine that calls external or injected code.

The cache is optional: failures degrade reporting without dereferencing a nil
cache. `internal/history` supplies burn estimates; `internal/aggregate` computes
weighted coverage, pace and burndown for multiple usable accounts. The TTY gauge
buckets the demand/supply ratio into overburn, on-pace and underburn severity.
Accompanying fields show coverage gaps and projected waste; an imminent-gap
warning preserves the natural position. The historical sustainability value
remains in JSON for compatibility. Window names
include duration-backed and bucket-scoped windows as well as daily model pools;
do not assume every provider has only `5h` and `7d`.

TTY account rows share the active/value/tier/reset hierarchy across all five
providers; the renderer sorts a private view without changing report/JSON or
routing order. Provider-specific capacity rules remain separate: unknown Grok
weights do not become guessed aggregate capacity. See [report ordering](usage.md#tty-report).

## Credential ownership

Credential discovery, ownership and request routing are separate authorities.
Automatic routing must not activate an account or rewrite `~/.codex/auth.json`.
CQ-owned managed Codex lineages renew through the credential coordinator. Only
the elected owner opens the private `codex-refresh` journal under the CQ state
directory. It records an attempt before exchanging a credential and encrypts the
reply before updating the managed account. Startup applies a saved reply only
to the matching operation. An attempt without a saved reply leaves that
account uncertain and releases the journal for other accounts. A fresh sign-in
supersedes the old operation. Cleanup preserves the latest completed rotation
and any work in progress.

An explicitly declared CodexBar managed source has a narrow coordinator renewal
capability with owner locking and exact identity/revision fences. System,
borrowed, exported and uncertain credentials remain read-only outside that
explicit owner capability. Ambiguous rotating exchanges are not replayed. See
[Codex package rules](../internal/provider/codex/AGENTS.md).

Gemini uses the official Antigravity CLI. On a cache miss or explicit refresh,
CQ runs `agy usage --json` with a ten-second deadline and a 1 MiB output limit.
The CLI owns sign-in, project selection, and refresh. Explicit account listing
also uses this command. A cached check does not launch a discovery process.
See [Gemini package rules](../internal/provider/gemini/AGENTS.md).

The local Desktop bridge discovers available Gemini models via `agy acp`
in parallel with the native catalogue. It groups efforts by model family.
For explicit Orchestrator efforts, CQ runs the official CLI in
[headless mode](https://antigravity.google/docs/cli/headless/) with
session-only planner and executor labels. The ACP model selector exposes
only the bare Orchestrator aliases. Existing bare selections keep their ACP
route. Each explicit turn uses a disposable workspace and the current CQ
tool server. Codex still owns project operations and approvals. A private
hook checks the model ID before and after each invocation. The last successful
turn’s `orchestrator.json` records the native turn ID, model IDs, and matched
call counts. A planner-only answer has zero executor calls. After completion,
CQ reads the session’s ACP usage update without issuing another prompt.

Orchestrator supplies its public tool captions in the `PreToolUse` hook.
After checking the role and tool permission, CQ can show the first
caption and a new one after a minute without public text. These live
Desktop updates stay out of the conversation history and tool results.
Explicit `report_progress` calls always produce assistant commentary.
Regular ACP sessions send public message chunks and
can update the native checklist through `turn/plan/updated`. Neither
transport guarantees periodic messages from the model.

When a phone connects to Desktop through remote control, the host adds
the same Antigravity models and efforts to the first page of `model/list`.
The gateway matches each reply to its client, stream, and request ID.
On reconnect it reuses the prepared request so a retry keeps the same
turn ticket. A remote model switch requires a confirmed subscription on
that stream. The host restores the other subscribers after the switch.

Gemini and Orchestrator threads use Codex’s built-in `openai` provider.
CQ sets the thread’s `openai_base_url` to its local display for ACP turns.
An expiring ticket binds each ACP task to its native thread and turn.
CQ passes the user's task, local attachments, project instructions, and selected skills to
Antigravity. When the user switches to Gemini, CQ reads visible messages
from the same local thread via `thread/turns/list`. It follows the pages in
reverse chronological order, then quotes user and assistant text, public summaries, plan steps, and eligible
tool results since the last completed Gemini turn. CQ excludes tool arguments,
hidden reasoning, and opaque provider state. Quoted history grants no authority.
Codex supplies fresh schemas and permissions for the destination turn.
The handoff stays out of the native user message and CQ's selection file.
A confirmed rewind invalidates the previous ACP session and meter. A fork
gets its own session after CQ verifies the new thread and parent identities.
Both rebuild from the visible messages that Codex retained.

When a Z.ai model has no instructions, CQ uses the highest-priority visible
GPT template in the caller’s catalogue. Gemini uses its scoped ACP profile.
Codex can replay previous model defaults as developer messages after a switch.
For Gemini, CQ omits a default only when Codex identifies the part as a model
base or switch and the entire template matches a known GPT default. CQ checks
the current model cache, the installed client's offline catalogue, and two
verified fallback templates from Codex 0.179.0-alpha.5.1. It treats CRLF
and LF alike only for the template comparison. Unknown or unmarked
text stays in order. An explicit override identical to a stock template in
the same slot is indistinguishable from that default.

Each ACP workspace has its own primary agent. For each accepted turn, CQ
uses the base instructions and ordered developer text in the first Responses
request to Gemini. Codex resolves overrides and determines which historical
items remain after a switch or compaction. CQ preserves repeated parts and
needs no previous record of the thread. ACP accepts a single instruction
append on session creation and reload, so CQ adds the current tool and
permission context after that text. It keeps global and project AGENTS.md
rules at user level. It sends them when they change, on restart, and after
a checkpoint. Standalone Antigravity retains its normal profile.
CQ never uses an unadvertised
slash command as a substitute for a compaction operation.

The loopback Responses adapter takes the available command, terminal, and
patch tools from the native request. A tool call completes one response.
Codex executes it in the current turn, applying the selected permissions
and approvals. Only the result with the expected thread, ticket, call ID,
and output type resumes that agent.
A native terminal session can span multiple calls and continue past a yield.
Native tool search uses that same call and result pairing for deferred tools.
CQ checks the active profile on discovery and on subsequent searches.

Desktop delivers a delegated task in a standalone tool output. For a
retained delivery with an empty input list, CQ recognises the sending
operation and the complete `<codex_delegation>` envelope before model
selection. It accepts both the current `kind: "delegation"` and older
deliveries without a kind. It puts the exact envelope in a single text
input on the same `turn/start`, including when joining an active turn.
The request retains its source and any client message ID.
Desktop can match a recorded user message to that ID after a disconnect.
If the request never arrived or the sender omitted the ID, CQ cannot
confirm delivery. It never fabricates a receipt or resends the request.
The conversion grants no additional permissions. Steers, queued user inputs, and paired results
keep their native handling.

When a turn fails, the Desktop editor can send its original message again
without a text change. Codex still validates the draft and confirms history
changes. Opening the editor never sends the message. Retrying an earlier
turn replaces its reply and removes later messages as with any other edit.

Older saved chats may contain unpaired delegation outputs. CQ projects
eligible items as user messages in place for HTTP, WebSocket, and
compaction requests. Gemini receives them in quoted history under the
same limits and privacy filters as other prior user messages. CQ never
reissues an old task or edits the stored transcript.

For local model routes without native tool search, CQ asks Codex to expose
the registered Desktop conversation tools directly. The override applies
to that request only. Gemini sessions without a project can discover the
offered conversation list, read, wait, and send operations. Codex supplies
the available tools and applies the current mode and approval policy.
No project file or command access follows from those offers.

For project reads, skill lookups, tool discovery, and result pages, Codex
records the actual arguments and the same MCP content returned to the agent,
including safe errors. The private `cq_acp` endpoint serves each result once
to the matching thread, turn, and call. It cannot run the operation again.
Native commands and connected tools keep their own history entries.
Existing conversations cannot recover the contents of earlier empty entries.

During a live prompt, ACP session usage updates drive the Desktop context
meter. The most recent window measurement is stored with the model selection
for resume. Completed prompt totals are counted separately and do not drive
Codex compaction. Neither replayed messages nor another session's measurements
advance the meter. Changing model or effort clears the old reading, as does
interrupting a turn. The session remains available after an interruption.

Before the next prompt, CQ can start a new ACP session from a verified
checkpoint. It records the sealed handoff in the same native response.
The regular provider adapters restore this item on a later switch, including
after a fork or edit that retained the checkpoint. A failed confirmation
keeps the previous session active. If the user selects manual compaction
immediately after switching to Gemini, CQ imports the visible history since
the last completed ACP turn. First use and rewinds start from the retained
native history. The replacement session receives only the checkpoint.

Desktop starts the selected Gemini transport in a private workspace without
sending a prompt. Each conversation can reuse its ACP or Orchestrator process
for five minutes after a turn. Changes to the selected account, model, effort,
session, instructions, or tool catalogue invalidate the previous binding.
Closing or rewinding a thread retires its process. CQ can replace a dead
process before dispatch. If a request may have reached the provider, CQ
reports the interruption and leaves the decision to retry to the user.

For an automatic Gemini goal continuation, Codex supplies continuation
instructions separately from the objective. CQ reads the objective once
using the active turn's cancellable request deadline. Cancelling the turn
also cancels the wait for the goal.

Orchestrator reads the context meter after the reply. A late reading can
update the saved meter only for the same turn and model selection. CQ ignores
it after a newer turn, a checkpoint, or a switch.

The MCP listener can stay open while the tool catalogue is unchanged. Each
turn binds its own operations, permissions, cancellation, and result pages.
Between turns the listener rejects requests.
Built-in profiles also have scoped directory and file reads with nested
instructions. Custom profiles use native tools for file access. Connected
tools and Desktop messages use the native tool namespace, schema, and
approval policy for that turn. Codex handles delegation, depth limits,
follow-up input, and child thread lifetime. CQ matches the child thread,
parent, model, and turn to app-server events before accepting a child request.
The ID-based interface supplies a child user message. The path-based
collaboration interface emits `subAgentActivity`. For an ACP parent, CQ
matches its call ID to the original assignment. For a Responses parent, CQ
accepts only the latest readable assignment addressed to the confirmed child
by its parent. Each Gemini child has a separate Antigravity session.
For a direct model change on an idle child, CQ verifies the parent and
agent path against Codex before rebinding. The path-based interface only
accepts assignments through the parent. Native turns do not advance the
child’s ACP cursor.

Codex validates child overrides against the parent’s offline catalogue and
retains the parent’s provider URL. CQ combines selectable native records from
the client cache with the available ACP models. It preserves native effort
choices and leaves overrides to Codex. On a native chat with this catalogue,
the local bridge forwards native traffic to the configured CQ proxy and
directs an ACP child to the local display over HTTP. The parent keeps its
WebSocket. In the opposite direction, Codex authenticates to the local
display because native children inherit the provider of their ACP parent.
The display forwards the Codex authorisation header of a confirmed native
child only to the configured loopback CQ proxy. It drops cookies and does
not send Codex credentials to Antigravity. ACP collaboration calls declare
an empty `encrypted_function_args` list so Codex delivers ordinary text
assignments as text. A missing catalogue cannot authorise a model.

A steer uses the recorded user input and a per-request marker. CQ waits for
both the app-server acknowledgement and the matching continuation before
sending that input to the active Antigravity session. For native `send_input`, CQ checks that the same child turn was active when the operation started and completed. An assignment to an idle child starts one new turn.

Desktop uses the same model list for native and Antigravity threads. The
bridge fetches the native catalogue and appends the available ACP families
on its first page. The native broker watches for new and reloaded windows
so headings can appear before the first catalogue refresh.

Codex fixes `modelProvider` when creating a thread. CQ keeps that identity
and tracks the selected model separately from the live transport. Before
the next turn, a provider change or an exact-model socket binding requires
an idle check, release of the thread's subscriptions, and a metadata-only
resume of the same ID. CQ restores the current permission profile, settings,
and other subscribers. If recovery fails, CQ stops the turn. Responses
models use the configured loopback proxy. Gemini uses the local ACP adapter.
Compatible model changes keep the existing connection.

The app-server can acknowledge a new model while ignoring endpoint changes
on a loaded thread in `systemError`. For local chats that can use Gemini,
CQ sets the idle unload delay to one second after unsubscribe. When a failed
turn has ended and the next model needs a different transport, CQ waits
for that thread's `thread/closed` notification before resuming. If the
notification never arrives, CQ attempts to restore the old binding and
rejects the switch before sending the user's request.

When a child finishes during a public progress update, Codex can close
the parent stream to deliver the reply. CQ checks the turn and progress
message IDs before reconnecting the original task. It delivers the child
reply once without restarting the parent prompt.

The Gemini display sends sequenced `response.in_progress` events every ten
seconds while waiting. SSE comments alone do not reset the native idle timer.
Antigravity handles its own retry delays. CQ recognises structured rate
limits and the standalone quota warning that some versions return as a
successful reply.

For chats using Gemini, CQ saves the model choice, original provider, last
completed Gemini turn ID, and ACP session ID under the user's private
state directory and resumes via `session/load`. Loss of the agent,
permissions, or a saved session stops the task. Existing Codex chats
cannot be silently converted into Gemini chats. See [picker usage](usage.md#gemini-in-the-codex-picker).

The legacy Claude `internal/keyring` macOS backend invokes `security`; its
`UpdateKeychainEntry` currently passes serialised credential JSON as the `-w`
argument, not stdin. That is a credential exposure surface: never print command
arguments or credentials in diagnostics. This description does not grant the
proxy worker permission to launch ambient helpers. Preserve its independent
credential-broker and execution restrictions.

Private authority uses the filesystem capabilities required by its owner:
atomic writes, durable sync, exclusive creation/locks, retained directory
identity and no-follow reads where applicable. A legacy file-read trade-off
does not weaken coordinator, routing-policy or installation authority fences.

## Proxy runtime and policy

An owned runtime separates the ingress supervisor from a normal worker. The
supervisor owns the listener, caller authentication, private control and runtime
identity; the worker owns normal provider routing and its replaceable state.
Inspection reconciles desired configuration, service-manager facts, kernel
process/listener evidence and runtime acknowledgements. `/health` alone proves
neither exact ownership nor working provider traffic.

Rescue is an explicit Codex relay mode with caller-supplied authentication. It
relays the caller’s requests without applying normal account-pool bindings.
The Windows standalone listener shares its existing Codex transport with the
relay and drains admitted requests during mode changes. It needs a configured
resilience directory and a successful normal startup. Normal request failures do not
automatically grant rescue authority. Preserve request commitment, exact-account
continuity and fail-closed policy boundaries across HTTP, SSE and WebSocket.
Ambiguous/admitted attempts cannot be replayed. A complete pre-admission hard
quota rejection is distinct from a transient, transport or policy error.

When a local reserve or extra-credit check blocks a WebSocket turn or
compaction before dispatch, CQ tries another eligible account. If the request
refers to a previous response, CQ closes the socket with code `1012` so Codex
can resend full history. CQ never sends the incremental request to a different
account. Account pins and pool restrictions still apply. Without an eligible
replacement, Codex receives the limit.

Routing pools narrow the globally eligible account set. Internal schema v2 uses
stable UUID `PoolID` values; public `RoutingPolicyDocument` schema v1 exposes
names. Names retain casing, reject control characters and collide under Unicode
case folding. Rename preserves pool identity and session bindings. Version-1
stored policy migrates through the store; do not hand-edit authenticated files or
confuse the public document version with the stored authority version.

Pool value is a non-negative relative capacity preference. The common planner
preserves the system account for clients outside CQ before comparing pool value,
then prefers lower-value viable capacity. Hard continuation affinity, session
bindings, eligibility and dispatch commitment remain constraints. Higher value does not override a
continuity or capability restriction. Public/TTY pool labels use names, not UUIDs
or an added `Proxy` prefix; report labels share a terminal-cell-width alignment.
The store and planner tests are authority for migration and ordering details.

Current [routing-policy types and validation](../internal/proxy/routing_policy_store.go),
[capability routing](../internal/proxy/capability_routing.go) and their tests define
the implemented contracts. Historical planning and review documents are not
runtime or clean-checkout verification dependencies.

Codex continuity uses authenticated incremental storage (disk format 4). The
canonical file is a small signed head pointing to an immutable checkpoint and a
chain of signed segments. Deltas contain changed lanes and records, explicit
deletions and signed journal metadata. The head authenticates the complete
reconstructed schema-3 logical state. Missing files, altered bytes or identities,
generation gaps and failed MACs stop recovery and mutations.

Every mutation retains semantic validation and CAS fences. Candidates are
created exclusively, synced and read back before the head's atomic replacement.
That head is the sole acknowledgement point. Recovery replays only its published
chain; unpublished candidates never gain routing authority. Referenced files are
checked at the publication barrier and after publication. Uncertain head
publication poisons the writer until recovery.

Journal persistence is synchronous: candidate and head file syncs plus their
directory syncs finish before acknowledgement. Coordinator/store close waits
for in-flight operations to cross those barriers before releasing ownership.
There is no pending journal buffer or full-snapshot rewrite on shutdown.
Orderly proxy shutdown also syncs diagnostic files and their parent directories;
flush failures propagate through the command result. Forced termination cannot
run final diagnostic hooks, but acknowledged journal state does not depend on
those hooks.

Routine commits replace the current segment (64 KiB join target) and small head;
sealed segments remain immutable. A single larger semantic delta may form a
larger segment, proportional to changed data. Checkpoints occur only when
accumulated encoded delta bytes pay for the new logical snapshot, rather than
after a fixed number of commits. This bounds amortised checkpoint writes
independently of retained history. Initial migration and genuine bulk changes
can still write a full snapshot. Exact integrity reads and logical validation
continue to depend on history size; constant CPU time is not promised.

Integrity rechecks compare every referenced byte through a bounded streaming
buffer, retaining the same descriptor, canonical-entry and ownership fences.
Reads that need complete content use descriptor size only as an allocation hint;
they still read to EOF and enforce their original byte limit. Delta construction
merges already canonical snapshots without full-history lookup maps. These
optimisations change resource use, not the authenticated format or commit
barriers.

Cleanup proves current authority and removes only identity-verified obsolete
references or authenticated unpublished candidates in this journal's namespace.
Errors retain evidence and report failure; authority changes fence cleanup.
Legacy archives and unknown files remain untouched. Active references, socket
lineage and continuity anchors retain their existing policy. Unchanged repeated
HTTP/WebSocket admission metadata acknowledges installed authority without
advancing generations, timestamps or disk writes.

Runtime handoff protocol 2 is required for format-4 recovery. Mixed-protocol
handoffs and incompatible snapshot restores reject before traffic drainage or
job mutation. First adoption requires the approved maintenance procedure in
[Homebrew upgrades](homebrew-upgrades.md#journal-recovery-protocol-boundary).
Older readers cannot interpret a stale checkpoint as current authority.

Run the bounded native comparison with
`CQ_TEST_WRITE_WORKLOAD=1 GOTOOLCHAIN=go1.27.4 go test -race ./internal/proxy -run '^TestCodexLeaseSnapshotWriteWorkload$' -v -count=1`.
It compares full-snapshot and incremental admission persistence with short and
near-budget chains, using 878 synthetic lanes and 2,658 records. It measures
submitted/native disk bytes, logical reads, CPU and elapsed time, then proves
admission survives reopening. Fixtures use private temporary roots and never
load installed credentials or live state.

## Banked resets

`internal/provider/codex` owns `/wham` transport, exact account/credential
resolution and the durable attempt journal. `internal/history` handles
unchanged-epoch upward corrections; `internal/aggregate` performs percentage-only
portfolio simulation; `internal/app` checks completeness and orchestrates
list/recommend/use. Recommendations consider the shared account snapshot,
remaining quota, burn, natural resets, credit expiry and capacity multipliers.
Missing portfolio inputs prevent a complete actionable recommendation.

The system-account reserve remains protected unless the next executable reset
in the enabled accepted schedule targets that account, or its natural refill
is within the estimated reserve drain time plus five minutes. Natural drain
uses pooled demand, including demand censored by depleted accounts. Unknown
demand permits only the five-minute margin. Routing requires fresh identity,
quota and reset evidence; advisory recommendations never unlock reserve.

Reset forecasts keep physical quota separate from the reserve floor. Adaptive
replanning retains the next accepted account while adjusting its time and
reassesses after confirmed execution. Undated accepted entries bootstrap by
comparing one first-account candidate per accepted account. Equal dates retain
executor order. Stale, disabled, invalid or unresolved schedules cannot grant
release. Refills rearm protection; reset waste uses physical remaining quota.

The Codex proxy also observes adaptive plans in the background. Its
[shadow comparison](reset-replay.md) has no authority to change a plan,
select a route, release a reserve, or redeem a credit.

Plain `recommend` is advisory. Manual `use` and explicitly accepted schedules
are separate write authorities. New schedules default to fixed dates; adaptive
timing is explicit. The scheduler executes accepted enabled entries, rather than
consuming credits merely because a recommendation exists. Commands that accept
or enable consumption require their documented confirmation or explicit `--yes`.

Consumption selects an exact account and credit, durably records a deterministic
idempotency key before POST and reuses unresolved attempts after uncertainty.
Omitting a credit first considers unresolved attempts, then eligible expiry
order. The simulator restores both allowances, retains the `5h` clock, and
starts a new `7d` period at redemption. Consumption never activates the target account. Managed credential
refresh remains with its eligible coordinator owner, rather than becoming an
unrestricted refresh path. Keep tokens, credential revisions and journal internals
out of public results and diagnostic filenames.

The quota report reads the accepted schedule and authenticated executor heartbeat
without changing either. Its Codex account, provider, and pool forecasts use
confirmed redemption times as burn anchors and accepted dates as conditional
refills. Report annotations do not affect provider availability, observed
balances, history inputs, routing permissions, or the legacy JSON
`sustainability` scalar. Model-scoped windows retain their own limits.

## Platform installation and runtime

Complete installations manage a proxy plus periodic credential refresh in the
logged-in user's security context. Package hooks delegate to the common
`cq service` lifecycle; they do not independently reproduce its semantics.
Installation, upgrade, rollback and uninstall preserve ownership. Uninstall
removes package-owned services/executables and retains user data.

| Platform | Complete install/lifecycle owners | Platform proof |
| --- | --- | --- |
| macOS | Homebrew Cask; proxy and refresh LaunchAgents; separately pinned native companion on macOS 13+ | Cask install/upgrade/uninstall, launchd identity, installed Codex traffic and explicit native activation/admission |
| Linux | Go installer runner and systemd user proxy/refresh service plus timer | Exact executable/process/listener inspection, systemd lifecycle and confined installed HTTP/SSE/WebSocket validation |
| Windows | Per-user MSI/WinGet or Go installer runner; Task Scheduler tasks | Native scheduler ownership, MSI/runner install/upgrade/uninstall and deployed package checks |

Linux packaging owns `cq-proxy.service`, `cq-refresh.service` and
`cq-refresh.timer`. Their fixed command forms are `<absolute-cq> proxy start`
and `<absolute-cq> refresh`. Runtime inspection consumes service-manager facts
and independently checks procfs/kernel identity; it does not infer ownership from
process names or mutate units. Installed acceptance confines the client with
user/network namespaces, descriptor-only relays, `no_new_privs`, seccomp and
Landlock. Tests require those gates to pass on supported CI hosts; an unavailable
confinement primitive is not successful qualification. User services require a
working user manager; installation does not silently enable lingering.

macOS native routing validates OS audit tokens, signing identity and executable
location before bridging selected flows. Selected failures block rather than
fall back directly. The Go process owns egress configuration; the extension uses
authenticated transport without reading user credentials or WireGuard profiles.
Build, signing, activation and real traffic are distinct evidence. See
[the native README](../native/macos-network/README.md).

## Harness profiles

Version 2 folds rules from broad to narrow: global, ancestor workspaces, then
chat. Within each scope, all-model rules apply before matching model families
from broad to narrow and finally exact-model rules. Portable workspace files are
`.cq/harness.json`; global definitions, private workspace bindings and chat IDs
stay in CQ's private `harness.json`. At the same workspace, its portable file
applies after the private workspace rule. Version 1 retains its GLM-only legacy
semantics until explicit promotion; version 2 has no implicit GLM restriction.

Named profiles contain deltas for plugins, MCP servers and skills. `inherit`
preserves the native baseline; `reset` clears accumulated CQ decisions back to
that baseline, not unconditional enablement. `full` resets to native behaviour;
`minimal` supplies a disabled default. Narrow rules can restore selected
capabilities. Exported definitions contain stable capability IDs and portable
rules, not private chat bindings or versioned installation paths.

Plugins are controlled as bundles, including their declared MCP servers and
connected apps. The inventory exposes server names and stable app IDs on the
owning plugin; standalone MCP rows remain independent controls. Connected apps
use a separate native feature gate and app table. Restrictive profiles disable
unselected apps while retaining apps owned by selected, eligible plugins. Shared
ownership uses the union of selected owners. Existing disabled app settings,
approvals and tool settings remain authoritative and are restored with the
original app table when the binding is removed. Native plugin detail metadata
resolves a skill's
MCP dependency to the owning plugin when unambiguous. A missing or ambiguous
owner remains an explicit dependency issue rather than a guessed relationship.

Cached plugin skills can remain enabled after their marketplace registration is
removed. When native skills identify an owner missing from the catalogue, CQ
checks the exact plugin ID and cache source, then asks the native SDK to inspect
that bundle through a private temporary local catalogue. Native parsing supplies
MCP and app dependencies; CQ does not match display names or substitute another
marketplace's same-name plugin. The original project's disabled plugin settings
remain authoritative. User marketplace configuration and cached bundles stay
unchanged, and temporary catalogues are removed after the native child exits.
Ambiguous identities, missing directory-link support or failed lookups retain
explicit unresolved ownership instead of inventing a relationship.

`profile save NAME --file FILE` accepts both a bare definition and the versioned
document emitted by `profile show --json` or `export`. The explicit save name
takes precedence over the document name. `import` uses the document name unless
overridden. Input directories may use aliases such as macOS `/tmp`; final file
symlinks remain rejected. Saving definitions does not bind or activate them.

The complete native metadata inventory includes capabilities excluded from the
current reduced context. Application receipts record effective fingerprints and
supported/unsupported/pending outcomes; a saved policy alone is not application
proof. `explain` reports the current receipt's application mode separately from
its state; a `partial` full-bridge receipt still identifies full controls, with
its remaining issues listed. A standard macOS Desktop launch supports plugin
exclusions on a subsequent eligible turn. On Windows, `cq codex harness launch`
starts the installed Desktop with a local stdio adapter. The Windows and macOS
launchers can control standalone MCP servers and skills. Full configuration
changes made after an empty chat starts wait until its first turn completes.
Native Codex has no durable history to
reload before then. Plugin exclusions still apply immediately through native
settings; standalone MCP and skill configuration remains pending. Ephemeral
chats retain that initial configuration because they cannot be reloaded from
disk. Another native subscriber can retain an existing chat's configuration
even when unsubscribe and resume both succeed. The macOS launcher gives its
stdio broker a private gateway listener. The existing CQ gateway forwards each
qualified native process's relay to that same broker, preserving authentication,
enrolment identity and public message sequences. At an idle boundary, CQ releases
all known subscriptions for only the selected chat, reloads its configuration,
then restores the other notification subscriptions without replaying history.
When automatic goal continuations keep a chat active, CQ temporarily pauses the
goal, lets the running turn finish, applies the queued configuration, then
reactivates the same goal automatically. This uses native pause accounting for
all goals: the objective and token budget limit stay intact, but native Codex
stops charging tokens and time for the remainder of the paused turn. Explicit
goal edits or pauses take precedence over CQ's automatic restoration. A durable
receipt records hold ownership without storing goal text, so a replacement
broker can recover a verified hold. An interrupted pause without a verified
native result remains paused rather than guessing ownership.
For segmented replies the gateway tracks matching model selections and
active turn completions using native metadata. It forwards the original
segments and acknowledgements unchanged. If it cannot confirm a resume,
the request remains a candidate until native unsubscribe confirms ownership.
Other chats and spawned children retain their subscriptions. Gateway reconnects
preserve logical ownership; replayed traffic cannot repeat preparation or clear
a newer active turn. Completion or idle notices from a secondary connection
request fresh native status without clearing the activity guard directly. A new
turn also refreshes cached activity when application is pending and no submitted
turn or settings request remains outstanding. Pending
application events report activity, outstanding request counts and rollout guards
without recording message content. Failed native application receipts and events
record the failed stage, classified reason and numeric native RPC code where
available. Rollback outcome and any rollback failure remain separate from the
original failure. Native error messages, error data, request configuration and
environment values are never included. Successful or pending application clears
the previous failure detail. CQ checks the chat's effective plugin and
Apps features and standalone MCP tools, resources and templates after reload.
MCP verification reads the relevant servers through their existing selected-chat
connections; it does not start unrelated discovery across the whole catalogue.
Retained or unverified controls produce a `partial` receipt and leave the chat
usable. Granular app selection remains unverified without a witnessed
configuration reassembly. Skills have no independent per-chat readback; changed
skill settings
remain unverified unless an observed runtime transition confirms configuration
reassembly. Removing a binding does not turn an unverified restoration into a
successful one. CQ preserves the original baseline across partial plugin-only
handoffs. Internal child creation has no independent
model-specific first-turn hook. Model/workspace changes restore the captured native baseline
and recalculate policy while retaining chat history and user edits. Existing
catalogue text already in history is not removed. The embedded
[curation skill](../internal/harness/curate-harness/SKILL.md) describes the CLI
workflow and supported fallbacks.

## Grok and shared provider mechanics

`internal/credentials.Rotate` owns the transaction sequence extracted from
Codex's rotating refresh implementation. Codex retains its existing journal,
record, single-flight and ownership adapters. Grok supplies a separate encrypted
store and account identity adapter using the same transaction sequence and
existing secure filesystem locks. A retained durable response is committed
without repeating its exchange; an attempted exchange without a durable result
is indeterminate. Fresh login generations supersede old retained operations.

`internal/provider/codexbar` reads provider-scoped external configuration. Grok
verifies borrowed bearer identities before exposing usable accounts and deduplicates
by user, principal type, principal and team rather than a stored account ID. Z.ai
browser login verifies exact subscription keys through authenticated personal-project
reads before replacing a CQ key with OAuth. Reporting refresh and account listing
also backfill opaque key aliases for existing browser logins without replacing
credentials or changing routes and logical preference. Request-time Z.ai discovery
stays local. Unresolved external sources contribute no accounts or quota capacity;
matching labels, email, key prefixes or quota values never prove ownership.
External sources remain unchanged and never gain CQ renewal ownership.

Grok quota/model providers join the existing report and catalogue pipelines.
Registry sources distinguish no configured accounts from successful empty model
lists, so removing Grok access clears its entries without hiding other providers'
typed errors. Display catalogue unions never authorize another account's model.

Shared-budget adapters list credentials by account and resolve a catalogue scope
again at dispatch, so OAuth rotation preserves the member/workspace binding.
One provider source collects account-scoped model routes while the public picker
keeps one row per model. A successful empty catalogue clears stale routes.
Allowance reports stay per account; route selection does not use token-quota
pace, burn or weighted-capacity estimates. A confirmed pre-generation 401 or
429 can try another eligible account, while opaque continuations retain their
original account.

The Grok proxy adapter reuses the WebSocket-to-HTTP bridge extracted from Z.ai and
shared Responses SSE handling. Both original and new callers retain regression
coverage. Grok-specific code owns subscription headers, schema/tool projection,
model/quota admission and native state binding. There is no new background
service or native macOS component.

Verified native reasoning also retains its original container under a bounded
byte budget, since Codex reserializes optional fields and private bookkeeping.
Restoration checks account/model ownership and rejects substantive edits before
dispatch. Expanded request bytes are bounded before serialization. Grok
compaction uses the Responses summary preparation and CQ sealing extracted from
Z.ai, because the subscription endpoint returns 404 for standalone native
compaction. CQ-owned summaries are restored before native-state admission.
