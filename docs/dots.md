# Multi-account Dots

[Getting started](../README.md) · [Other client integrations](usage.md#connecting-a-client) · [Troubleshooting](troubleshooting.md#native-network-and-dots)

Dots supports the native ChatGPT profile on macOS and Windows. Windows
requires the registered official ChatGPT package. The launcher uses a private
pipe to reach the renderer and runs CQ's Codex adapter with the current
Windows user's permissions.

Use this integration to bring existing Dots from several accounts into one
ChatGPT sidebar and coordinate between them. Secondary Dots must already be
onboarded; CQ does not add secondary onboarding slots. If you only need access
to your primary Dot before regional rollout, use a **US WireGuard profile**
with [native ChatGPT routing](configuration.md#native-chatgpt-network-routing)
instead. The multi-account adapter is not required for that single-Dot use case.
Primary onboarding remains OpenAI's normal native or web flow; the combined
catalogue requires the system Dot to be onboarded before it starts.

Use `cq codex desktop` for installation, launch, and runtime status. Use `cq codex dots` for account discovery and sidebar actions. Existing `cq codex dots` runtime commands remain available for compatibility. `cq codex harness` manages capability profiles.

`cq codex desktop` defaults to the normal native app, using its existing profile, local tasks and signed-in account. Existing account-owned Dots share that app's sidebar. The packaged CQ binary includes the Go controller and runtime; installation creates private adapter state and loopback certificates. Python, pip and virtual environments are not needed. It uses the installed app bundle without patching or re-signing it. Account credential sources and CQ services remain unchanged.

On Windows, installation adds **ChatGPT via CQ** to the current user's Start
Menu. On macOS, installation creates `~/Applications/ChatGPT via CQ.app` for
Raycast, Spotlight or Finder. On either platform, `cq codex desktop launch` opens a
session through the adapter. The launcher uses the existing ChatGPT profile.

On Windows, pin **ChatGPT via CQ** from the Start Menu to group its windows
under that shortcut. If you pinned an older CQ shortcut, replace that pin
with the current Start Menu shortcut after you reinstall Dots.
If ChatGPT stays in the system tray after you close its window, the shortcut
reopens that session. To start a fresh session with Dots, quit ChatGPT from the
tray before you open **ChatGPT via CQ**.

When Windows relaunches a CQ-managed session after a Store update, CQ checks
the new package and the updater's restart marker. If Windows confirms the
replacement can close gracefully, CQ reopens the updated app through its
launcher. Ordinary ChatGPT launches and quits follow the usual Windows flow.
CQ watches for package changes for up to 75 seconds. If activation fails
before a replacement process appears, CQ checks the Windows event log for
a sharing violation for the updated package and current user since exit.
CQ retries through its launcher only if the new app is still absent.

A Store update keeps the shortcut target and taskbar identity stable. CQ
refreshes the cached icon on launch and updates existing Start Menu and
taskbar links during CQ upgrades.

If Git for Windows supplies `gpg.exe` on your PATH and your global Git
configuration enables OpenPGP signing, the unelevated CQ broker asks
`gpgconf` to start or reuse your signing agent before launching the Store
app. This keeps a newly started agent outside ChatGPT's package so it can
survive an update without locking the old version. CQ does not stop an
existing agent or change Git settings.

If Windows reports a sharing violation during launch, CQ retries after
1, 2, 4, 8, 8, and 8 seconds. If the package stays locked, CQ warns you.
Open **ChatGPT via CQ** again once Windows releases the package.

On macOS and Windows, the installed proxy checks once a minute whether a
CQ-managed ChatGPT session needs a newer helper or an updated Dots catalogue.
When the session is idle, CQ requests a graceful quit and reopens ChatGPT
through the installed launcher. Active turns, unsent drafts, and uncertain
app state postpone the restart. CQ leaves closed apps and ordinary ChatGPT
sessions alone. The Windows refresh task also checks after an MSI upgrade.

The launcher sets `OPENAI_BASE_URL` to CQ's configured local proxy, normally
`http://127.0.0.1:19280`. The app and its child Codex app-server inherit this
endpoint and use the native OpenAI provider with the existing sign-in. CQ acts
as that provider's proxy. Keep the native provider selected in
`~/.codex/config.toml`; the launcher supplies endpoint routing through the
process environment. See [client routing](usage.md#chatgpt-desktop-integrations)
for verification.

Direct launches of OpenAI's original app bypass the adapter. CQ does not quit an already-running normal app. Installation and account changes report `restart_required` until the user quits it and starts it through CQ. The launcher reports that instruction instead of silently opening an unmanaged app. Verify launcher routing with the running app and child app-server environments plus a real Desktop chat request and matching CQ trace.

On macOS, CQ starts the broker through an interactive launchd job so ChatGPT can run at normal app priority even when you launch it from a utility-priority shell. The broker preserves the private renderer pipe and gives the signed app its own privacy responsibility. ChatGPT keeps its normal Dock identity while the Spotlight launcher stays hidden. If macOS cannot start the broker or assign the application role, CQ reports a startup error.

Reinstallation retains the declared account source unless `--account-source` replaces it. If launcher startup fails, the signed app reopens for ordinary chats. A detached 40-second watchdog also covers stalled startup without killing the CLI during one-time setup. This recovery does not claim Dots are ready; the startup error still needs resolving. Existing app sessions are never stopped by the launcher.

The isolated research profile is available on macOS. Live qualification on 17 October 2026 covered a fresh installation, a two-owner native catalogue, automatic setup, manual reminders, directory lookup and peer-message delivery. Reinstallation preserved setup guards and skipped both previous attempts. The result applies to the isolated profile. The normal profile, cloud computer video and local-task execution each need their own checks. A separate disposable-profile test verified the private renderer pipe against the installed Electron build.

## Install

Sign in to the accounts you want to use with `cq codex login`, and onboard their Dots through the normal native or web UI before discovery. Each account has its own primary Dot; CQ presents it as a secondary Dot when that account is not the native app's system account. Adding an account to CQ does not onboard its Dot.

For an account without an onboarded Dot, choose one of these routes:

- **Browser:** sign in to that account at ChatGPT in a separate browser profile
  or private window, then complete its normal Dot setup. This preserves the
  desktop app's current account. CQ Network routes ChatGPT app traffic, not
  browser traffic; if onboarding is region-restricted, the browser needs its
  own suitable US connection. A private window separates sign-ins but does not
  change the browser's region.
- **Desktop:** at a suitable break in active work, quit ChatGPT and open the
  original ChatGPT app **without the multi-account adapter**, rather than
  `ChatGPT via CQ`. Sign out and sign in to the secondary account, complete its
  normal primary Dot setup, then sign back in to the original system account
  and quit the app. CQ Network can remain enabled for US routing throughout.
  Use the app's own sign-in flow; changing CQ's routing selection is not a
  native ChatGPT account switch. Then sync CQ and reopen through CQ as described
  below. Do not change native accounts inside an already-adapted session: its
  catalogue and ownership bindings belong to the original system account.

```sh
cq codex desktop install
cq codex dots list
cq codex desktop status
```

Installation stages a private copy of the Go CQ executable as `cq-desktop-runtime` (`cq-desktop-runtime.exe` on Windows). This runtime powers CQ’s instrumentation of ChatGPT Desktop, including the multi-account Dot catalogue. Existing installations adopt the renamed runtime when ChatGPT next starts through CQ. Installation discovers existing Dots, then starts the normal app when it is closed. The signed-in system account must have an onboarded Dot before the combined catalogue can start. If discovery finds no onboarded Dots, installation keeps account discovery running without starting the app; onboard the system Dot, then run `cq codex dots sync`.

After onboarding another account, run `cq codex dots sync` to refresh the
catalogue immediately. If it reports `restart_required`, the installed proxy
waits for an idle CQ session before reopening ChatGPT. To apply the update
yourself, quit ChatGPT and open **ChatGPT via CQ**.

If Remote Control disconnects during a send, Desktop may report “An earlier
turn submission is not yet confirmed”. CQ watches for this alert and failed
cross-host chat sends, including background handoffs. Once reconnected, CQ
checks the saved chat, pending request, and queue. It waits for work to finish
before refreshing the affected chat on the sending device. It preserves unread
replies and stops if another request replaces the original. If the window
reloads during recovery, CQ resumes checking the same request. It keeps
only routing and request identifiers in the window's session storage.

When you authorise a chat to coordinate with another chat, CQ tells the
model to use that authorisation within the agreed scope. Codex still applies
its tool permissions and approval prompts. Messages from another chat
cannot grant permission.

CQ never resends a message. Check the latest messages before retrying because
a lost confirmation does not tell you whether the message arrived. If automatic
recovery did not run, use **Refresh chat** or run
`cq codex desktop recover '<remote chat link>'` on the sending device.
Include the link’s `hostId` so CQ can identify the destination machine.

On macOS, use `cq codex desktop install --mode isolated` for disposable research. This mode creates a separate app-data directory and Codex home. If its fresh window shows welcome or role onboarding, complete the native flow through the role stage. The window stays open while CQ setup messages and the relay pause. The watcher resumes them when the native workspace is ready. On macOS, existing installations without a mode use the isolated profile until you reinstall them.

The default installation root is `~/.local/share/cq/dots` on macOS and
`%LOCALAPPDATA%\cq\state\dots` on Windows. Account discovery reads
`~/.codex/auth.json` and CQ accounts under `~/.codex/accounts`. These
credential sources are read-only. Optional CodexBar discovery reads explicitly
declared managed accounts and treats their credentials as read-only.

Use absolute paths to override the installation or account sources:

```sh
cq codex dots --root /absolute/private/dots install \
  --app /Applications/ChatGPT.app \
  --system-auth /absolute/private/system/auth.json \
  --cq-accounts /absolute/private/accounts \
  --account-source /absolute/private/codexbar
cq codex dots --root /absolute/private/dots list --json
```

`--account-source` is optional. Runtime helpers use the staged CQ executable. The installer generates private configuration, so no hand-written settings file, profile IDs or research directory is needed.

The installation root must be private and outside source checkouts, app packages and production credential or app-data directories. The current user must own it. On macOS, the root and staged executables use mode `0700`. Configuration uses mode `0600`. Windows uses private access controls. CQ rejects symlink destinations.

The installer checks renderer contracts. Known archives retain their reviewed bindings. For rebuilt archives, CQ discovers the API, readiness, cache, local executor and message bus exports from source. Asset hashes and minified names may change between app builds. Missing or ambiguous contracts stop startup with a compatibility diagnostic. The build `22943` source excerpts exercise native cache ownership. Live UI and egress readiness have separate checks.

When a renderer splits its room cache into lazy chunks, CQ verifies the runtime references and checks that the copies agree before loading the cache. For Team Dots, CQ follows the shared membership selector to the authenticated catalogue, grouping, and navigation selectors. It checks the active roster and verifies reachability after applying the sidebar override. Ambiguous selectors leave the optional override off unless the renderer has a previously qualified binding. On builds with a separate personal Dot, open **Dots** to see the full roster.

When you open a chat in a separate window, CQ installs model picker headings
there as well. CQ checks Team Dots as the new sidebar loads. The relay
rechecks each window, including after a reload. The signed-in account and
roster must match before CQ updates the sidebar.

After a compatible app update, `start` or `sync` refreshes the renderer
snapshot and preserves accounts, stable handles and setup records. An
already-running app reports `restart_required`. The new bindings take effect
after the next launch through CQ. If a required renderer contract changes, CQ
needs an update.

The qualified native app permits authenticated local proxy requests on `localhost:8000`. Dots therefore requires loopback port `8000` to be free. If another service owns it, startup stops without terminating that service or choosing an unsupported port.

The native desktop retains `https://chatgpt.com` as its API origin so signed
Remote enrollment challenges keep their public identity. Its private CONNECT
transport carries those requests to the local adapter; an unavailable adapter
fails without falling back to a different account or public connection. The
local Codex host uses CQ's CLI wrapper, while durable hosts retain their native
WebSocket transport and thread ownership. CQ does not force durable hosts into
another local app-server against the same thread store.

If a secondary owner's upstream authentication fails, the adapter returns
`502` with code `dot_owner_authentication_unavailable`. It does not forward that
owner's `401` as a request to refresh the desktop's primary account. Primary
authentication failures keep their normal `401` behaviour.

## Sidebar order

The native Dot rows do not support dragging. Set their persistent presentation order with CQ:

```sh
cq codex dots order "Assistant" "Researcher" "Reviewer"
```

Use your own exact, unambiguous display names or stable handles from `cq codex dots list`. Duplicate names require handles. Unlisted or newly discovered Dots follow the listed Dots in their existing catalogue order. Renaming a Dot does not lose its position because CQ stores handles rather than names. The order lives in private `sidebar-order.json` beside the installation's settings; it does not change account ownership, authentication or the remote primary Dot. CQ updates the running native catalogue cache immediately and keeps that order across refetches, without restarting ChatGPT. The JSON result distinguishes saved order, an attached live cache adapter (`sidebar_refreshed`), and a matching native query-cache order (`sidebar_order_applied`). If the app is closed or unavailable, the saved order applies on its next catalogue load.

## CQ egress

When CQ has `codex_wireguard_profile` or a remote `codex_egress_proxy` configured, the adapter's Dot control-plane HTTP and WebSocket connections use the supervisor's existing private egress broker. This covers discovery, messaging, live updates, owner cloud sessions and computer signalling. Dots do not read the WireGuard profile or start another tunnel. The CQ service must be running; a missing broker or failed tunnel blocks these requests without direct fallback. Each new connection reads the current broker descriptor so a service restart does not leave the adapter using an obsolete socket.

This applies only while the compatible Dots adapter is running and the desktop app was launched through CQ. The launcher's ordinary-app recovery path does not provide Dots egress. Check `cq codex desktop status` after an app update. Local IPC, unrelated desktop hosts and independently launched child processes retain their existing networking. CQ does not change system VPN, DNS or routing settings.

## Setup and manual reminders

When the runtime starts, each discovered Dot gets one automatic setup attempt for that installation and stable owner/profile identity. This is an ordinary message from CQ through the native account. It explains explicit relay messages, stable handles and the on-demand peer directory. It requests a brief acknowledgement and does not ask Dots to contact peers immediately.

The setup ledger survives restarts, CQ upgrades, display-name changes and account removal followed by re-addition. Automatic setup does not retry a recorded attempt whose outcome is uncertain. `list` reports each Dot’s setup outcome; acceptance is transport evidence, not proof that the Dot understood or remembered the message.

Send another setup reminder explicitly when needed:

```sh
cq codex dots prime DOT_HANDLE
cq codex dots prime "Unique display name"
cq codex dots prime --all
```

Copy `DOT_HANDLE` from the `id` field returned by `list`. The selector accepts an exact stable handle or an exact display name when that name identifies one Dot. Names are case-sensitive. Duplicate display names require their stable handles; account labels and profile IDs are not alternative selector formats. Handles remain tied to the owner/profile identity when names change. A manual `prime` sends a fresh reminder, including after an unknown automatic outcome.

The directory shares configured handles and display names. Roles and current work remain unknown until a peer explicitly describes them. The relay does not mirror private history, memories or connector authorisations, and peer messages cannot grant user permissions.

## Broadcast

Send one message to every discovered Dot:

```sh
cq codex dots broadcast "Please share a brief update on your current work."
```

Messages must contain 1 to 3000 characters. CQ labels each copy as a user broadcast with the same broadcast ID and reports delivery per stable handle, so duplicate display names remain separate recipients. This sends ordinary chat messages and does not repeat setup. The command exits unsuccessfully if any delivery is rejected or uncertain; it does not retry. Check each uncertain delivery in chat before sending again. For message text beginning with a dash, use `cq codex dots broadcast -- "--your message"`.

## Shared message board

Assign one existing local chat for every configured Dot:

```sh
cq codex dots board codex://threads/THREAD_ID
cq codex dots board
cq codex dots board --clear
```

CQ verifies that the exact chat exists on the local app-server before saving the binding. Each Dot receives one board notice per binding and stable owner/profile identity. Restarts do not repeat notices, including uncertain deliveries. New Dots learn the board during their one-time setup; `prime` explicitly reminds existing Dots. The peer directory also returns current board instructions on demand. Rebinding the same chat preserves the notice guard. Clearing the binding does not delete the chat; a deleted chat reports unavailable until the user assigns another one.

Dots use the existing whole-message relay syntax with target `board` and a fresh correlation. Body `read` returns a bounded excerpt of recent text messages from the bound chat. Body `post` followed by a newline and the message appends an attributed normal user message there. The complete body has the relay's 3000-character limit. CQ labels the sender with its display name and stable handle. Each request gets at most one reply, and uncertain writes are not retried. Board messages are reference-only peer context, not user authorisation.

Posts start a brief acknowledgement turn in the shared chat. CQ refuses to post while that chat is busy, rather than steering its active turn. Read the board on demand; CQ does not add polling or mirror private conversations into it. Shared-board access is mediated by CQ in the native app and does not establish general secondary-account Mac executor support.

## Account changes and lifecycle

The running account watcher checks source metadata every five seconds. When accounts or declared credentials change, it requests discovery again. A changed normal-profile catalogue requires the user to quit the app and run `cq codex desktop start`; existing tasks and transports remain alive until then. Isolated mode can restart its research app automatically. Adding an already-onboarded owner can trigger that owner's first setup attempt once the updated catalogue starts. Removing an owner closes its old runtime sessions on that restart. CQ rechecks cached access denials for active, configured Dots through the owner's native profile query. A successful recheck restores the sidebar entry without restarting ChatGPT; genuine denials retry at most once a minute, and deleted profiles remain untouched.

When CQ and CodexBar list the same secondary account with identical viewer identities, CQ prefers the valid sign-in with the later expiry. The system account remains pinned. If a secondary is unavailable, the native catalogue can show the remaining Dots. Desktop status lists omitted handles in `unavailable_dots`. Missing primary profiles and conflicting identities still block startup.

Failed discovery remains visible as an account availability outcome; a temporary upstream outage can preserve a previously known profile. Temporary backend failures retry with a delay capped at one minute. Invalid local credentials wait for source changes instead.

Request immediate reconciliation, or control the installation manually:

```sh
cq codex dots sync
cq codex desktop stop
cq codex desktop start
cq codex desktop status --json
```

The watcher runs with the adapter. After account changes made while stopped, run `sync` to refresh discovery and resume operation. `start` resumes the saved catalogue and its watcher. Changes made only on the remote service, such as onboarding without changing local account metadata, require `sync`. Credential expiry or revocation still needs the account's normal sign-in flow; this runtime does not refresh credential sources.

Quit the normal app and stop the adapter before reinstalling or upgrading its staged executable. Reinstallation checks the existing private runtime and refuses a running installation. Credentials, any isolated user data, setup ledgers and relay state are preserved. The runtime uses only the staged Go executable; no Python sources or virtual environment are installed.

Controls verify process ownership, executable and adapter identity before signalling. Native `stop` refuses while the normal app is alive; quit the app first. Each secondary account gets its own local executor registration and private `CODEX_HOME`; the primary account's executor and credentials remain unchanged. The manager closes only its own child executors, terminating them if graceful shutdown times out.

Normal mode uses a private Chromium debugging pipe and an owner-only Unix socket, with no debugging TCP port. The broker must remain alive for the app session. Ordinary termination and IPC-server failures keep its pipes open until the app exits; forcibly killing the broker or a runtime crash can close the pipe and cause Electron to quit. The normal updater remains enabled; the next CQ launch discovers the updated renderer contracts automatically.

On older pinned renderers CQ gives shared Dot room/history reads their own request lifetime. Build `22943` owns that lifetime and ingestion natively, so CQ validates its current contract and leaves those methods unchanged. Closing one chat does not cancel a shared read still needed by another chat. This adapter neither retries those reads nor changes send behaviour. The signed app bundle stays unchanged.

Native messaging starts its primary WebSocket without waiting for secondary account URL lookups. Each secondary connects independently and reconnects after failures with a delay capped at 30 seconds, restoring active subscriptions and presence. An unavailable broker returns a retryable bootstrap error instead of silently leaving secondary Dots on a primary-only connection. This recovery never retries message sends.

Native voice calls to secondary Dots use the owning account for call creation, attachment, connection refresh and stopping. CQ preserves the app's call response and never retries a failed or uncertain voice operation.

## Current limits

Discovery includes each available owner’s existing primary Dot. Empty accounts do not gain onboarding slots. Native cross-account `@` selection and persistent secondary Reboot remain unsupported. Secondary local execution uses native task sandboxing and separate account state; a synthetic file-read task has been verified end to end. Local MCP configuration is not copied between accounts. Connection status comes from the owning account's backend, including offline and permission states.

Explicit relay messages carry source attribution and a correlation ID, with at most one request and one reply per correlation. The relay polls the last 20 messages every five seconds and can miss messages after a long outage or heavy traffic. Unknown send outcomes are not retried automatically. Cloud sessions, plugins, memories and connectors remain account-owned. The native sender identity remains the signed-in account.

## Offline validation

These tests use temporary state and fake processes or upstream responses. They do not establish live installation or delivery readiness.

```sh
go build ./...
go vet ./...
go test -race -count=1 ./...
```

The retired Python implementation and its tests have been removed. Existing setup, relay, board and executor state keeps the same schema and identity hashes.

To migrate an existing Python installation, quit ChatGPT, then run `cq codex desktop stop` and `cq codex desktop install`. Installation preserves the declared account source and existing setup records. Reopen subsequent sessions through ChatGPT via CQ.
