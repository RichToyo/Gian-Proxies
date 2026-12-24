# @gian/antigravity-proxy

Gian adapter for Google's official Antigravity ACP Server. Sessions use ACP,
not `agy --print`.

The Proxy uses `gian.proxy/2.2` or `2.3` toward Host and ACP 1 toward the
official server. One Proxy serves one Agent/Runtime binding, with one agy
ACP process per permission profile (see Permission options); upstream owns a
separate local harness for each native session. Bound agy offers the account's Gemini and Claude models. Unsupported capabilities are not advertised.

## Runtime

The recommended Runtime is the `agy` CLI, version 1.5.9 or later, launched as
`agy acp` (its built-in ACP server; see the
[official ACP guide](https://antigravity.google/docs/ide/extensions/acp/)).
The official installer puts it at `~/.local/bin/agy`:

```sh
curl -fsSL https://antigravity.google/cli/install.sh | bash
node dist/src/cli/spawn.js --antigravity-bin /absolute/path/to/agy
```

The binary's file name decides how it starts: `agy` (`agy.exe` on Windows)
runs as `agy acp` with no harness file. Any other name is the legacy
standalone server: keep `agy_acp_server.par` and `localharness_external` from
the same official archive together, and the Proxy verifies that companion and
passes it as `ANTIGRAVITY_HARNESS_PATH`.

```sh
node dist/src/cli/spawn.js --antigravity-bin /absolute/runtime/agy_acp_server.par
```

Discovery offers `agy` from `~/.local/bin` and `PATH` first, then extracted
server pairs. The probe sends one ACP `initialize`: `agy acp` must report
`Antigravity ACP Server` at 1.5.9 or later (older CLIs are rejected with an
update hint), and the legacy server must report `antigravity-acp`.

The standard `GIAN_RUNTIME_BIN` exact launch binding is also accepted.

`agy acp` uses the credentials cached by an interactive `agy` session, so the
CLI login is the session login. The agy CLI has no Gemini home override: it
always reads the OS account's `~/.gemini` and Keychain sign-in. For an `agy`
Runtime the Proxy therefore does not map `GIAN_AGENT_HOME` or `GEMINI_HOME`
onto the child (it removes `GEMINI_HOME`), and the probe reports `~/.gemini`
as the config home, whatever Agent HOME the Host bound. Every `agy` the Proxy
starts gets `AGY_CLI_DISABLE_AUTO_UPDATE=true`, so the CLI never replaces its
own binary under a running Proxy; a user's terminal `agy` keeps updating.

For the legacy `.par` server, an explicit `GIAN_AGENT_HOME` maps to the
Gemini root, otherwise `GEMINI_HOME` and then the official `~/.gemini` default
apply. Do not use the nested `antigravity-acp` directory as the Gemini root.
The legacy server keeps its own ACP credential namespace; CLI credentials are
never copied into it. On macOS, Keychain credentials are not isolated merely
by changing the filesystem HOME.

The installed `agy --output-format json models` query supplies the cold
catalog only when `HOME` is the OS account home. When the Runtime is
`agy`, that same binary answers the query, so it always describes the
session's account and an Agent HOME does not block it. For a legacy `.par`
Runtime the helper is `~/.local/bin/agy`, then `/opt/homebrew/bin/agy`, then
`/usr/local/bin/agy`, and the effective Gemini root must also be the user's
default `~/.gemini`: a managed `GIAN_AGENT_HOME` or `GEMINI_HOME` is rejected
before the CLI starts, because that server may hold a different login. The
Proxy does not point the CLI at another account and does not read CLI
credential files. A missing CLI is an unavailable catalog, not an empty one.
The query does not create an ACP session or send a prompt.

For a model switch on a bound `agy` Runtime, the CLI's advertised variants
provide the target Thinking levels before send without reconfiguring the
live ACP session. The Proxy prefers Medium when advertised, otherwise the
first supported level, instead of copying the previous model's Thinking.
Explicit choices must match the target and are checked again against ACP
after selecting the model, before the prompt is sent.

## Account quota

On `gian.proxy/2.3`, `account.quota.read` reads the separately signed-in
official CLI account with `agy -p /usage --output-format json`. This is a
native read-only command, not a model turn or the session Runtime. It uses
the same default-HOME and helper-discovery boundaries as the cold catalog.
With an `agy` Runtime the helper is that binary; a legacy `.par` Runtime
alone does not supply the separate `agy` helper.

Metadata preflight rejects unknown versions and CLI releases older than
1.1.11 before sending a print command. The supported family is 1.x. Queries
force slash-command handling on, close stdin, use an isolated working directory,
cap output and execution time, and stop the owned helper on sign-in requests.
They never answer a login prompt, copy credentials or alter account settings.

Responses carry `source: "cli"` and no invented account identity. The menu says
`CLI account`, because a legacy `.par` Runtime may be signed into a different
account than the CLI.
Failed refreshes discard old CLI values; account changes are not monitored
continuously. Missing fractions stay unknown, and G1 credits are not presented
as money. This query does not contribute to Gian's local Token statistics.

[Official read-only print-mode release notes](https://www.antigravity.google/docs/changelog/#v1111).

## Authentication

With the `agy` Runtime, sign in with the CLI once, in a terminal:

```sh
agy              # interactive session; sign in, then exit
agy acp --login  # or: sign in with Google by pasting a code, then exit
```

Without cached credentials, ACP requests fail with `Authentication required`
(code `-32000`). The Proxy reports that as `RUNTIME_AUTH_REQUIRED` with the
sign-in hint above, and does not resend the prompt.

The legacy `.par` server does not see the CLI login. Explicit personal
login through ACP `authenticate` (`oauth-personal`) works with either binary:

```sh
node dist/src/cli/spawn.js --antigravity-bin /absolute/path/to/agy --authenticate
node dist/src/cli/spawn.js --antigravity-bin /absolute/runtime/agy_acp_server.par --authenticate
```

This command invokes the official OAuth flow and may open the system browser.
It is never run by discovery, catalog inspection or the bootstrap probe.
Those checks establish executable/protocol readiness, not successful login.

## Session-scoped Gian tools

The legacy standalone server can accept native HTTP MCP. A bound agy CLI
never receives the Host HTTP descriptor, even when it advertises HTTP. Only
the exact macOS arm64 builds in `src/runtime/qualified-agy.json` qualify:
both the ACP version and executable SHA-256 must match.

The fixed helper is part of the Proxy entrypoint, including the single-file
distribution. The Proxy holds the Host bearer in memory and forwards bounded
messages only to its numeric loopback `/internal/mcp` endpoint. The helper gets
a private, revocable session channel, not a Host credential. New or reattached
sessions get distinct channels; closing or losing the session retires the
channel. This does not install global MCP configuration, grant standing
Provider approvals (each Gian tool call is allowed once, see below), or enable
arbitrary MCP commands. Unqualified runtimes without native HTTP support
remain unsupported.

For 1.5.27, 1.5.28, 1.5.29, 1.5.30, and 1.6.1 the Proxy uses agy's per-session workers and private Gemini
configuration for MCP discovery, while preserving account sign-in, native
history and permission profiles. agy uses bare MCP names and writes schemas
by server name. Each attachment has a distinct cache key. The relay lists
namespaced tools, maps calls back to the names actually listed by the Host,
and checks the live conversation and turn before forwarding. Long names
are shortened to fit agy's tool-name limit. A regular fork gets no channel;
a Side Chat gets a revocable branch and must obtain owner approval for each
call, including after resume and when agy does not ask. This isolates MCP
registration and calls; it is not an OS filesystem sandbox.

How agy 1.5.24 handles those channels (checked with real sessions):

- agy starts a session's helper when the session is created, resumed or loaded,
  and offers its tools as `mcp_gian_<tool>` to that session only; other
  sessions on the same agy, and forks of them, have none.
- A fork shares its source's live MCP connections, whatever servers the fork
  itself names. A session with Gian tools therefore cannot be forked (Fork is
  disabled with the reason and `session.fork` is refused), and a fork is never
  given relayed tools of its own.
- A Side Chat is such a fork: it keeps the parent's tools, on the parent's
  channel, until that channel closes. After a restart, a resumed Side Chat gets
  a branch of the parent's channel (agy may then list the parent's tools twice,
  both on the parent's endpoint); closing the parent closes the branch.
- A session closed and attached again in the same agy keeps a stale entry for
  its old helper, which has no channel behind it. A second server with the
  same name would get a suffix (`mcp_gian_<hash>_<tool>`), so the Proxy
  registers each later channel of that session under a numbered name
  (`gian_2`, tools `mcp_gian_2_<tool>`).
- agy does not offer a tool whose name has a dot, so a bot reaches
  `pa.delegate` and the other dotted Gian tools only through `gian_call`,
  without their parameter schemas. The relay does not rename them: Gemini
  refuses a whole request when one tool schema does not suit it (the Host's
  `session.send` has arrays without `items`).
- agy has no Full access mode and asks before every MCP tool call, in every
  mode. Gian runs a bot's conversation and its Workers without approval
  prompts, so the Proxy answers allow once itself for one request only: in
  the session the Host admitted Gian tools to, a call whose agy name is
  exactly `mcp_<server>_<tool>` for the server name the Proxy registered for
  that session's current channel and a tool that channel listed from the Host
  (agy's title `Run <name>`, kind `other`). agy sends that name as a
  non-standard `toolCall.name`, which the ACP SDK drops, so the transport
  keeps it under the Proxy's own `_meta` key. A title alone never counts: a
  shell command's title is the command itself. Side Chats, forks, a closed
  channel's names and every other request (commands, edits, files, other MCP
  servers) still ask. Since 0.1.7 a bot's sessions run in an agy that never
  asks (see Permission options), so this answer is needed only where that agy
  is not used (the subscription-only evaluation below).

Qualify a new agy before adding it to the list (the Runtime recipe's test
fails while the pinned agy is missing from it):

```sh
node scripts/real-smoke.mjs dist/src/cli/spawn.js /absolute/path/to/agy gianTools
```

It serves a one-tool MCP endpoint on loopback and checks, with real turns, that
only admitted sessions reach it, with their own bearer, across load, resume
after a Proxy restart and Side Chats; that the admitted sessions' calls need no
card while a Side Chat's still ask; that forks are refused; that every
request carries only an admitted bearer on the Host path; and that closing
retires every channel.

For a deliberately fenced local evaluation, `GIAN_AGY_SUBSCRIPTION_ONLY=1`
requires an exact billing-qualified binary (1.5.20 archive, 1.5.27, 1.5.28, 1.5.29, or 1.5.30) and
launches ACP with its transient
`useG1Credits: false` setting. Alternate API/Vertex credentials are rejected;
the existing global billing setting is not changed.

## Permission options

For an `agy` CLI Runtime the catalog offers three session-binding select
options, shown with the Agent's options and when a chat starts. Each maps to
one key of agy's `settings.json`:

| Option | Choices | agy setting |
| --- | --- | --- |
| Terminal sandbox (`agy_terminal_sandbox`) | On, Off | `enableTerminalSandbox` |
| Tool permission (`agy_tool_permission`) | Ask, Run sandboxed without asking, Never ask | `toolPermission`: `request-review`, `proceed-in-sandbox`, `always-proceed` |
| Files outside the project (`agy_outside_files`) | Ask, Allow | `allowNonWorkspaceAccess` |

Every option defaults to `agy-settings` ("Use my agy settings"): nothing is
passed for that key, so the user's own agy setting applies; a cleared value
means the same. Only an explicit choice is passed, and the user's agy settings
file is never written. The values are refused on `turn.start`, and Mode stays
agy's own control. agy's `strict` permission (which also asks before reading
files in the project) is not offered: Gian shows a card for each request, so
it mostly adds cards for reads; someone who wants it sets it in agy and keeps
"Use my agy settings".

How they reach agy 1.5.24 (checked against the real binary in a throwaway
HOME, with a scripted model gateway):

- agy reads these settings once, when the process starts, and `agy acp`
  ignores `--settings`. It reads `settings.json` from the directory that
  `--cli_dir_name` names, relative to `~/.gemini/antigravity-cli`, and keeps
  conversations in `~/.gemini/antigravity-cli` whatever that flag says.
- So each combination of explicit values runs in its own `agy acp
  --cli_dir_name <relative path>` (`src/runtime/agy-launch.ts`). Its directory
  is `agy-lanes/lane-<hash>` in the Proxy's data directory (mode 0700) and
  holds the user's own `settings.json` with those keys replaced (mode 0600,
  written atomically), a link to agy's `cache`, and agy's logs (the newest 10
  kept). The settings copy is removed when that agy exits. The Proxy confirms
  that agy wrote its log in that directory within 3 seconds; an agy that did
  not take the directory fails the chat with a plain error instead of
  running it on other settings.
- A session the Host gives `hostServices` (a bot or one of its Workers) runs
  in an agy started with `--dangerously-skip-permissions`, which approves
  every request agy would ask about, with the user's own settings otherwise.
  The three options do not apply to it.
- `src/core/lanes.ts` routes each session to the agy of its launch profile:
  plain (the user's settings), bot, or one per combination. A chat keeps the
  agy it was created in; changed options apply to chats created after, and no
  running agy is restarted. A re-attach uses the stored values. A fork or
  Side Chat runs in its parent's agy, because agy forks and shares MCP
  connections only within one process, so a bot's Side Chat never asks. Each
  agy stops when its last session closes. When one exits, only its sessions
  get `runtime.error`; the others keep running. Native session listing uses
  the plain agy. Since conversations are shared, a session resumes in any of
  them.
- agy counts its own working directory as part of the workspace. The Host
  starts the Proxy in `/`, so agy never asked before reading files outside a
  session's folder. The Proxy now runs every agy in an empty `agy-cwd`
  directory of its own data directory, so only the session's folder counts.
- Measured with agy 1.5.24: Never ask runs a command outside the sandbox
  (`BypassSandbox`) and file changes with no request, and does not keep
  commands in the sandbox; Ask asks before every command and file change;
  Run sandboxed without asking runs sandboxed commands without asking, asks
  before a command that leaves the sandbox and before file changes, and with
  the sandbox off asks before every command; Files outside the project Allow
  reads outside files without a request and leaves commands to Tool
  permission. `BypassSandbox` exists only while the sandbox is on.
- The cold catalog's `agy --output-format json models` query makes agy
  rewrite its own `settings.json` (sorted keys, values equal to agy's defaults
  dropped, mode 0600). That is agy's behaviour, older than these options, and
  keeps the user's values.
- The legacy `.par` server and `GIAN_AGY_SUBSCRIPTION_ONLY=1` get no options
  and a single agy, as before.

## Approvals, modes and recovery

- An approval card stays open until it is answered: there is no expiry (an
  expiry used to cancel the permission after two minutes, which failed the
  tool and ended the turn while the person was away). Interrupting the turn,
  closing the session or a runtime exit closes the card.
- Steering (`turn.steer`): agy takes a new prompt into a running one by
  ending that prompt at once and continuing its work with the message. The
  steering prompt then owns the turn, so the superseded prompt's early
  `end_turn` does not end it and the turn ends once. agy refuses a new prompt
  while it waits for an approval answer; the steer is then refused as
  retryable (`SESSION_BUSY`) and Gian keeps the message queued.
- agy offers Allow (`allow_once`) and Deny (`reject_once`); each action
  carries its ACP kind in `context.permissionOptionKinds`.
- The Mode control lists agy's own modes before a session exists: Default,
  Accept edits, Auto and Plan (agy 1.5.16 and 1.5.22), then the modes the most recent
  live session reported. New sessions start in Default.
- File tool titles name the file relative to the session's workspace
  (absolute outside it). agy titles them relative to its own process
  directory, which a shared runtime has in common with no session.
- What a closing session emits (its stopped turn, cancelled cards, closed
  state) reaches the Host before the close response; nothing follows it.
- Gian re-creating a session it stopped following (Force recover) with the
  session's native id takes the live session over: the old stream goes
  silent, its turn is stopped and its cards cancelled, and the session
  continues on a new stream. When agy does not confirm the stop, the create
  fails with a retryable `SESSION_BUSY` instead of a lasting `CONFLICT`.
- `scripts/real-smoke.mjs` drives the Proxy like the Host against a real agy
  with this account's agy sign-in (it creates real agy conversations) and
  checks every frame with the Host's protocol validator. Its `gianTools`
  scenario is the relay qualification above.

## Boundaries

- Same-session turns are serialized; separate sessions and pending approvals
  do not block each other.
- Cancellation uses ACP `session/cancel`; uncertain interrupted/crashed turns
  are never blindly resubmitted.
- Local session close sends ACP `session/close` (bounded, best effort) so agy
  stops that session's subagents and background work, then detaches. It does
  not delete native history. The shared server can be stopped once no live
  session depends on it.
- Host HTTP MCP descriptors are passed per session. The official server also
  merges user-global MCP settings; this is not a host-only customization claim.
- Input: text, local files (sent as ACP `resource_link`, which agy reads) and,
  when agy advertises `promptCapabilities.image`, local images inline (up to
  20 MB each). Steering accepts the same input. Skills and other items are
  refused, never dropped.
- Fork: with agy 1.5.23+ (`sessionCapabilities.fork`) and `loadSession`, an
  idle session with a finished turn can be forked from its head through ACP
  `session/fork`; the child starts with the parent's history (replayed from
  the Proxy's log) and the parent's native mode. Fork at an earlier turn is
  refused: ACP forks have no turn boundary.
- Side Chat: with the same support, an idle session opens a private Side Chat
  as an agy fork (anchored at its latest finished turn, or empty). Its turns
  never enter the parent's history. The native session id is sealed in the
  opaque resumeRef (key kept in the plugin data directory), so a restarted
  Proxy resumes it; closing it closes agy's session and keeps its history.
- History: when agy advertises `loadSession`, opening a native session with
  history loads it; agy streams the conversation back and it is served as
  `session.replay` pages (newest whole turns, up to about 49,000 events).
  Reattaching without history uses resume, which replays nothing.
- File edits from a tool's ACP `diff` content become `diff.updated` once that
  tool succeeds; proposed, denied or failed edits are not reported as changes.
- Initial configuration exposes advertised string selects only; typed boolean
  ACP setters are not coerced into strings or offered as working controls.
- ACP 1.3.0 reports context occupancy through `usage_update.used/size`;
  conversation billing-token totals are unavailable and are not synthesized.
- Proxy 0.0.1 with upstream ACP Runtime 1.3.0 is published (Catalog 29);
  Proxy 0.0.5 with Runtime 1.4.3 is published (Catalog 41);
  Proxy 0.0.6 with Runtime 1.4.4 is published (Catalog 47).
  Proxy 0.0.8 (2026-11-13) and 0.0.9 (2026-11-17) are published with the ACP
  registry Runtime 1.5.0 pair.
  Proxy 0.1.0 with the official Antigravity CLI 1.5.14 as its managed Runtime
  is published (Catalog 73); Proxy 0.1.1 with agy 1.5.16 is published
  (Catalog 75). Proxy 0.1.2 adds steering, approval cards without expiry,
  agy's own modes before the first turn and Force recover (Catalog 78);
  Proxy 0.1.3 upgrades to agy 1.5.22 (Catalog 79). Proxy 0.1.4 upgrades to
  agy 1.5.24 and adds attachments, diffs, history, fork, Side Chat, native
  session close and the quota label fix (Catalog 80). Proxy 0.1.5 keeps agy
  1.5.24 and gives bots and their Workers the Gian tools (agy 1.5.24 on the
  relay qualification list, allow once for their own Gian tool calls, no
  fork of a session with Gian tools) (Catalog 81). Proxy 0.1.7 keeps agy
  1.5.24 and adds the permission options, an agy process per launch profile
  (bots never ask) and agy's own working directory; publication requires
  successful independent hosted qualification and an exact signed Catalog
  combination.
  Proxy 0.1.8 uses 1.5.28 (Catalog 86), adds the bound CLI's Claude models,
  releases native session slots on confirmed `session/close` and failed attach
  cleanup, and hibernates idle sessions at capacity when the runtime supports
  both `session/close` and `session/resume`. Candidate 0.1.9 upgrades the
  managed Runtime to agy 1.5.29 (`1.5.29-4984632496750592`), guards cold-start
  `configOptions` hydration and live `config_option_update` self-healing, and
  passes an absolute `--gemini-dir` path for isolated workers. Proxy 0.1.10
  (Catalog 89) bounds `session.create`, prevents orphan `CONFLICT` wedges, and
  hardens cold catalog queries on agy 1.5.29. Proxy 0.1.11 upgrades the managed
  Runtime to agy 1.5.30 (`1.5.30-6546581994995712`). The
  1.5.27/1.5.28/1.5.29/1.5.30 subscription-only evaluation retains its audited launch
  and does not advertise the worker-only Gian tool relay.
  `scripts/build-antigravity-runtime.mjs` pins Google's darwin-arm64 release
  archive (the one the official installer's release manifest names) by size,
  SHA-256 and SHA-512, checks that it holds exactly the pinned `antigravity`
  binary, and repacks those bytes as `agy` in a deterministic tar.gz; Dev
  preparation bundles the verified asset for offline installation. Formal
  standalone qualification stages those actual bytes with their computed
  digest at the immutable RichToyo/Gian-Proxies Proxy release coordinate. No
  fabricated asset hash, certificate or published history is stored in the
  source Catalog. Other Runtime product platforms are not part of this
  recipe.
- Dev coordinates select the generic Proxy bootstrap version probe, using the
  exact branch/bundled Proxy entry and an isolated configuration directory.
  The upstream version comes from ACP initialize, never an assumed
  `--version` flag. This does not establish authenticated model readiness.

Architecture: `docs/proposals/0.6.7-antigravity-proxy.md` in GianDev.
Task: <https://github.com/RichLogic/Gian-Dev/issues/179>.

## Branding

`assets/logo.png` is the unmodified Antigravity site favicon retrieved from
Google's favicon service on 2026-10-12. It identifies the upstream product;
the Proxy itself is maintained by Gian, not Google.
