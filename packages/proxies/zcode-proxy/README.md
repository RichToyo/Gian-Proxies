# com.zhipu.zcode — ZCode Proxy (Gian Plugin)

Shared-scope Gian Proxy speaking **`gian.proxy/2.1–2.3`** outward and **ZCode
Protocol v1 / v4 commands** (the NDJSON protocol of the open-source ZCode CLI
`zcode.cjs app-server --stdio --surface desktop`) inward. Owner of all
ZCode-specific vocabulary: no ZCode method names, permission words, or bundle
types leak into Host/Web.

## Runtime candidate: open-source ZCode CLI 0.18.4 (App-source v4.2.0)

- The only accepted source is `https://github.com/zai-org/ZCode` commit
  `82a618d43999f50b22115cfba5d602ec2c6b9e8b`. Both proxies require the source
  and integration manifests matching the lock and entrypoint digests in
  `src/runtime/source.json`.
- App tag v4.0.0 contains CLI 0.18.0, not 0.18.4. Both use ZCode Protocol
  **1** and v4 commands. The newer command schema adds optional
  `replacementKind` and `contextAttachmentCount` fields, not a new handshake.
  Do not admit v4.0.0 as a certified substitute. Source checks and local
  fixture tests do not qualify a hosted archive or live provider login.
- The runtime no longer comes from ZCode.app. Hosted qualification builds the
  complete CLI from the pinned Git commit and publishes a certified archive.
  `provider/zcode-builtin.json` must remain next to `zcode.cjs`; provenance,
  archive contents and the extracted app-server are checked before publication.
- Inner app-servers are pooled per canonical workspace cwd
  (`app-server --stdio --surface desktop`). A crash in one workspace does not
  terminate another.
- 0.16.9 protocol facts this rebase absorbs:
  - `workspace/readState` is gone; the side-effect-free read is
    `workspace/readPresentation` (`packages/shared/src/zcode-protocol/index.ts:1998`).
  - The versioned `gian/modelCatalog` integration exposes allowlisted Registry
    metadata without credentials or session creation. Session snapshots may
    narrow model facts to the current selection.
  - Turns are driven by the v4 `sendText` command
    (`packages/shared/src/zcode-protocol-v4/command.ts:81`); legacy
    `session/send` is deprecated upstream and is never sent by this proxy.
  - The legacy `session/event` stream keeps flowing for v4-driven turns while
    a `desktop-continuous` subscription exists
    (`server-operations.ts` `onSessionEvent`), so live/replay identity is
    unchanged.

## Prerequisites the user must satisfy themselves

- Configure a Provider. `zcode login` signs in Z.ai or BigModel accounts
  only; API-key Providers (the `openai`, `anthropic`, `deepseek`, … templates
  of the built-in config, or a custom OpenAI-compatible endpoint) are added
  in the ZCode TUI/Desktop or written to `<HOME>/.zcode/v2/provider_config.json`.
  The CLI can import legacy `~/.zcode/cli/config.json`. The Proxy never
  writes Provider credentials.

## Credentials and the macOS Keychain (3.18)

- 3.18 encrypts `credentials.json` values as `enc:v2:<source>:<fingerprint>:…`
  with an AES-256-GCM key held in the system key store (service
  "ZCode Credential Encryption", account = SHA-256 of the credentials path),
  through `@napi-rs/keyring`. `enc:v1` values are migrated on first read.
  The pinned 3.16 Runtime passed `enc:v2` ciphertext through as the token
  (its legacy cipher returns non-`enc:v1` values unchanged); 3.18 decrypts it.
- `build:zcode` does not ship the native binding; the Gian builder stages
  `@napi-rs/keyring` and `@napi-rs/keyring-darwin-arm64` next to `zcode.cjs`,
  as upstream does for the Desktop agent bundle, and fails without it.
- In app-server mode upstream sends `interaction/requestCredentialCipher` to
  its Host (Desktop main owns the key). Gian has no such owner. The
  integration uses the standalone in-process cipher for the MCP OAuth store
  too, exactly like the Prompt CLI/TUI and like the standalone Provider
  registry in the same process. If the request still arrives, the Proxy
  answers like an upstream Host without a cipher provider (`-32602` for
  malformed params, otherwise a typed `CREDENTIAL_SECURE_STORAGE_UNAVAILABLE`
  result); it never reads the Keychain or invents a key, so nothing can be
  re-encrypted under a wrong key.
- Keychain prompts: the Runtime process is Gian's Node binary. Reading a
  sign-in whose key was created by ZCode Desktop or the CLI (default HOME)
  prompts once per Runtime process until the user chooses Always Allow; a
  denial is cached for that process and surfaces as RUNTIME_AUTH_REQUIRED.
  Keys created under a Gian-managed HOME belong to Gian's Node and do not
  prompt. API-key Providers never touch the Keychain.

## Built-in Provider refresh (kept)

The standalone lifecycle refreshes the built-in Provider config from
`https://zcode.z.ai/api/v1/client/configs` (keyed by `app_version` and
platform; with the ZCode JWT when signed in) about once an hour, coordinated
across processes by `<HOME>/.zcode/v2/…/zcode-builtin-refresh.json`. Gian keeps
it: it is the upstream CLI behaviour, the server answers per client version,
and it keeps Coding Plan models and endpoints current. Consequently the
built-in model list can change without a new pin; `catalog.list` reads it
live and its revision changes with it. Failures keep the bundled config.
With the idle stop, no refresh runs while no Runtime is up.

## Capability map

### Supported

| Capability | Upstream mechanism (0.16.9 evidence) |
|---|---|
| `catalog.list` / `catalog.resolve` | `workspace/readPresentation` (mode + slash commands) merged with the pinned `gian/modelCatalog` Registry projection (full configured marketplace and per-model reasoning levels). No session or model request is made, and no credentials cross the boundary. Model values use the reversible `zmodel:v1` encoding; switching provider/model drops stale Thinking values. |
| `input.text` | `v4/command` `sendText` payload `text` (`command.ts:81`). |
| `input.localImage` / `input.localFile` | Desktop "local zero-copy": the attachment ref IS the absolute local path — `{ref, fileName, mime, bytes}` (`useComposerAttachments.ts:643`, `attachment-refs.ts:3-12`); ref → core `TurnAttachment {path, type: image\|video\|pdf\|file by mime}` (`attachment-refs.ts:61-101`). The proxy validates existence, regular-file, MIME kind, and the upstream 20 MiB cap (`zcode-protocol-v4/core.ts:84`) BEFORE sending; there is nothing staged, so validation failure leaves no rollback work. Upstream caps: 20 MiB/file. |
| `input.skill` | The upstream `/skill` canonical prompt (`slash-commands.ts:229` `buildManualSkillPrompt`): "Use the skill named \`X\` … First call the \`Skill\` tool with name \`X\`…". The proxy rewrites the outer skill item to exactly that text; no fake API. |
| `turn.start` | v4 `sendText` with `requestedDelivery: "startNow"`, deterministic `commandId` (CLI command-inbox dedup, `command-inbox.ts`), complete model/reasoning selection applied atomically via `session/setModel`, then approval via `session/setMode`, with restore-on-failure. |
| `turn.steer` | v4 `sendText` with `requestedDelivery: "guide"` — supplementary guidance inlined into the CURRENT turn at the next model-step boundary; the same turn continues (`contracts/src/interfaces/session.port.ts:272-278`, `turn-guide-drain.ts:13-66`). No active turn → explicit `TURN_NOT_FOUND` (upstream would silently degrade a guide to a new send — the proxy refuses instead). Attachments in steer → `INVALID_PARAMS` (upstream `guide.attachmentsUnsupported`, `session-flow.ts:259`). Idempotency: identical text ⇒ identical `commandId` ⇒ CLI `duplicate` ack; different text ⇒ a new steer on the same turn. Native `turn.steerQueued` / `turn.steerDrained` events project as notice activities on the same outer turn. After a runtime restart upstream DISCARDS queued guides (`resume.ts:233` `discardPersistedPendingSteerInputs`); the proxy mirrors this by not surviving steers across restarts. |
| `turn.interrupt` | v4 `stop` command with `expectedForegroundExecutionId` guard; terminal mapping only when the native terminal agrees. |
| `interaction` (permissions) | `interaction/requestPermission` reverse request; the EXACT native response payload round-trips (`interaction-broker.ts:59-134`), subagent `origin` preserved. |
| `interaction` (structured questions) | `interaction/requestUserInput` — AskUserQuestion surfaces with question/header/options/multiSelect intact (`interaction-broker.ts:195-248`); accept maps to `{action:"accept", content:{answers:{questionText: value}}}` (arrays join ", " per upstream `normalizeAnswerValue`); decline → `{action:"decline"}`. Nothing is flattened to plain text. |
| `interaction` (plan approval) | ExitPlanMode uses the same reverse request with `schema.interaction = "plan_approval"` (`interaction-broker.ts:295-345`); the plan text, the canonical question ("Review this implementation plan."), and approve/feedback/decline actions are preserved; feedback maps to upstream `plan_approval_feedback`. |
| `interaction` lifecycle | `interaction.requested` / `interaction.respond` / `interaction.resolved` with responseId idempotency + CONFLICT on reuse with different content; turn end/cancel resolves pending interactions as `turn_ended`, runtime exit/failure as `runtime_ended` and answers the open server requests so ZCode never hangs. |
| `session.rename` | v4 `renameSession` command → `runtime.setCustomSessionTitle` (`session-mgmt.ts:140-152`); title stickiness (`titleSource=custom`) enforced by core. 1–200 code points enforced. |
| `session.fork` (head) / `session.fork.atTurn` | v4 `forkAssistant` — the stable CONVERSATION-ONLY fork ("conversation-only copy; the running parent and its workspace stay put", `fork-edit-retry.ts:6`, `v4-bridge.ts:1162`). The proxy resolves the fork target from the conversation projection: last assistant segment of a successfully completed turn with `actions.canFork` (`product-projection.ts:895-932`), addressed by `{rowId, entityId}` with the `rowsRange` CAS watermark (`baseRevision`/`baseLogEpoch`; one stale-retry). The child is a durable persisted session (`sessionKind: "fork"`, `parentSessionId`) and is adopted via the standard resume+subscribe path. The legacy checkpoint fork (`session/fork`, which restores workspace files) is NEVER called. |
| `session.native.list` | `session/list` (workspace-scoped, `limit`, no native cursor). Interactive and fork sessions that are not already owned are listed; running/waiting ones are not adoptable. |
| Adoption + history recovery | `session/resume` (re-injecting session-scoped Host MCP) + `session/read` + `session/messages`; `nativeSession.history: "replay"` projects the complete persisted transcript — user inputs, assistant text/reasoning, tool calls, usage, terminal state, native `anchorTurnId` identities — onto the fresh stream with eventIds IDENTICAL to a later `session.replay`. |
| `session.replay` | `session/messages` projected to canonical replay events with stable ids; `replayStreamId` revision-pinned. |
| `event.plan` | Native todo facts: the `TodoWrite`/`UpdatePlan` tool (`contracts/src/tools/todo.ts:26`) → `plan.updated` `{content, status: pending\|in_progress\|completed}` steps; identical re-emits collapse. Never guessed from prose. |
| `event.diff` | Edit/Write tool results carry jsdiff `structuredPatch` hunks (`core/src/tool/handlers/edit.ts:530`, `write.ts:154`) → `diff.updated` with real path, added/modified status, and a unified diff (bounded). |
| Subagent activity | `subagent_spawned` / `subagent_stopped` internal events (default-arm `session.updated`, `core/src/subagent/runner.ts:231,351`) → `activity.updated` with `presentation.type: "agent"`, stable identity = `childSessionId`, state running/completed/failed/interrupted, `parentToolCallId` in the presentation data. `session/subagents` remains available as the runtime's query surface. |
| `session.close` | Detach only: drop adapter state, release ownership. The inner close/delete is never called. |
| `customization.list` / `customization.detail` (2.3) | `skill`: `skills/referenceCatalog` (`skill-reference-catalog.ts:16-36`, fresh workspace scan, never executes anything) → `ci1_`-id items with scope/origin/discovery. `mcp`: `mcp/list` with `mode:"status"` — the read-only surface that never connects (`mcp.ts:78-87`) — with transport, toolCount, and status→activation mapping. `hook` / `rule`: `proxy_unsupported` (see below). No credentials exist on these result shapes; inbound Host header values are redacted from logs. |
| Host MCP injection | Declared as `integration.mcp.streamableHttp`. Outer `hostServices` (streamable-http only) become `session/create` / `session/resume` `mcpServers` entries `{name, type:"http", url, headers, isolation:"session"}` — a per-session runtime override (`protocol-mcp-config.ts:4-42`); the user's global config is never modified. ZCode reads the list only when it builds a session runtime and the list replaces the config-file MCP servers for that runtime (plugin and builtin servers stay). When a re-attach brings a new credential, an idle loaded runtime is stopped and resumed so the new headers apply; a busy one is refused. Re-injected on resume from the persisted ownership record. |

### Unsupported (with upstream evidence)

| Capability | Reason |
|---|---|
| `sidechat.create` / `sidechat.resume` / `sidechat.close` | Upstream has only "selection side chats" (`createSelectionSideSession`, `session-fork.ts:804-831`): the child always INHERITS the parent's committed context with the transcript rewritten to model-only/hidden (`session-fork.ts:677-693`) and restricts edit/retry/fork/goal commands inside (`commands/executor.ts:10-16`). There is no empty-context side chat and no anchor parameter. Not semantically equal to a Gian Side Chat, so it is refused with `SIDECHAT_UNAVAILABLE` instead of being faked on conversation forks. |
| `session.native.delete` | CLI 0.17.0 persists soft deletion before closing the runtime. This Proxy does not expose native deletion; `session.close` remains detach-only and preserves history. |
| MCP UI/resource/sampling surfaces | The pinned upstream adds MCP UI, resource and sampling methods. Gian does not advertise these new surfaces. Form elicitation is supported separately through the existing native user-input channel (see below). |
| Hooks inventory | No hook enumeration method exists on the app-server (the only hook method is `workspace/hooks/trustGrant`, `shared/zp/index.ts:3601`; greps for `listHooks|hooks/list` return zero hits). `customization.list kind:"hook"` therefore reports `proxy_unsupported` with `SOURCE_NOT_ENUMERABLE`. Hook RUNS still surface as transcript activities. The proxy never executes a hook. |
| MCP tool-level detail | `mcp/list` returns statuses + `toolCount` only; no protocol method returns a server's tool list (`McpPort.listTools` is in-process only, `mcp.port.ts:308`). |
| `session.create.forkBoundaries` (capability) | Fork boundaries are resolved live from the conversation projection at fork time; the create-time boundary list has no upstream source. |
| Model marketplace beyond observed snapshots | 0.16.9 deliberately keeps the provider registry out of read/setModel snapshots (`session-mapper.ts:215` comment); `catalog.list` before any session therefore shows only the presentation-backed approval mode, and model choices grow from real runtime snapshots. The proxy does not parse `~/.zcode/cli/config.json` to invent a marketplace. |

## Changes in Proxy 0.5.1

- Declare `integration.mcp.streamableHttp`, so bots and their Workers get
  the Gian tools. Only streamable-http descriptors with an http(s) URL, a
  safe unique id and string headers are accepted; headers are always an
  array.
- A re-attach with a new credential stops an idle loaded runtime and resumes
  it so the new headers apply; a busy runtime is refused. A restored session
  resumes with the new `hostServices`, and forks take their own.
- `forkAssistant` command ids include the new session id, and
  `createSession` command ids are unique per attempt, so a second fork at
  the same anchor or a fallback create is never answered with the first
  one's session. A missing native session maps to
  `NATIVE_SESSION_NOT_FOUND`; a replayed create with another credential is
  a CONFLICT.
- Behavior change: a session with Gian tools does not load config-file MCP
  servers (plugin and built-in servers stay).
- Runtime unchanged: App-source v3.18.2 (`fec9759`, CLI 0.17.1). The v4.0.0
  upgrade stays deferred.

## Changes in Proxy 0.5.0

- Pin App-source v3.18.2 (`fec9759`, CLI 0.17.1): new lock and entrypoint
  digests; the three existing integration anchors still match once each, a
  fourth keeps the MCP OAuth credential store on the standalone cipher, and
  `gian/modelCatalog` errors carry the Registry's own (masked) reason.
- Failed turns end: 3.18's `session/event` `turn.failed` (`{error,
  turnPhase}`) is a terminal; sign-in, API-key and Keychain failures are
  RUNTIME_AUTH_REQUIRED with actionable text, other errors keep the native
  type/code/provider code in details.
- Usage: per-call usage is context occupancy against the call's
  `contextWindow`; the turn total is one `delta`; session replay uses one
  delta per turn, attach replay one context sample per turn.
- Interrupt checks the stop ack (unguarded retry after a stale foreground
  guard) and ends the turn locally 10 s after a confirmed stop without a
  native terminal. A stderr ProviderBusinessError is only a hint for the
  runtime's single active turn.
- Runtime exits and startup failures carry a bounded stderr tail;
  initialize probes the app-server once.
- The app-server inherits the Proxy environment minus Gian internals.
- Idle app-servers stop after 10 min (`GIAN_ZCODE_IDLE_TIMEOUT_MS`, 0 off)
  and restart transparently on the same streams.
- Wire loop on `@gian/proxy-kit`: per-session lanes, overtaking
  interaction.respond/turn.interrupt/shutdown, initialize barrier.

## Changes in Proxy 0.4.6

- Pin reviewed App-source 3.16.2 at `3c5b227`; upstream CLI remains 0.17.0.
  The dependency lock, protocol entrypoint, and migration source are unchanged.
- Review temporary Bash output preparation/fallback/cancellation, nonblocking
  plugin metadata reads, workflow quota handling and read-only workflow children.
  Gian continues to offer only interactive/fork history for adoption.
- Keep the strict history-list request fix and all existing capability boundaries.
  Selected native transport and Bash lifecycle source regressions pass; exact
  hosted artifact qualification remains required before publication.

## Changes in Proxy 0.4.5

- Pin App-source 3.16.1 / CLI 0.17.0 at `0a1fc56`; retain the exact
  protocol-entrypoint hash guard and standalone authentication/model integration.
- Review additive history-first, initialization and reconciliation fields; this
  Proxy retains its existing subscription mode and does not adopt new capabilities.
- Remove the obsolete `includeArchived` request field from `session/list`;
  CLI 0.17.0 rejects unknown fields. A strict native-schema fixture covers
  history listing, and hosted qualification probes the actual list response.
- Correct native-delete explanations for upstream soft deletion; detach never
  calls the native close/delete methods.
- Isolated source checks preserve historical migration checksums and synthetic
  session/message/part rows through upgrade, table restore and re-upgrade.
  Upstream restore retains additive schema; unavailable backups emit a notice
  and do not prevent upstream migration. Real Provider turns were not run.
- Exact Runtime publication still requires hosted artifact qualification.

## Changes in Proxy 0.4.4

- Pin the reviewed ZCode `v3.15.1` source at `aac4755`; upstream still reports
  CLI `0.16.9`, so the source/lock/integration digests distinguish this Runtime.
- Preserve the standalone authentication overlay, including upstream credential
  invalidation and project-token cleanup, endpoint routing, and native MCP wiring.
- Relay native `mcp_elicitation` form questions through `interaction/requestUserInput`.
  Free-text sentinel options become text inputs; optional schema fields remain
  optional; indexed native answers preserve fields with repeated descriptions.
  Upstream retains ownership of boolean/number conversion and MCP validation.
- The native entrypoint fixture must pass the hash-bound production integration.
  Hosted qualification still checks the built, extracted Runtime before publication.

## Session close semantics (0.17.0)

Upstream v4 `deleteSession` now persists soft deletion and closes the runtime.
Gian does not call that method. Gian `session.close` is detach only: unsubscribe, drop adapter
state, release ownership — provider history stays visible via
`session.native.list` + `session/resume` adoption.

## Known limitations

- Configuration now uses complete `ModelSelection` values, including
  `options.reasoningLevel`, in both `session/setModel` and `session/send`.
  The supported modes are build/edit/plan/yolo; the old `auto` choice is not
  advertised. Failed updates restore the previous complete selection.
- The extracted Runtime protocol probe must pass both model metadata and
  presentation requests before publication. Historical real-provider evidence
  is not a qualification of this source-built candidate.
- Official MCP auth (`interaction/requestOfficialMcpAuthHeaders`) is answered
  with a structured `official_auth_unavailable`; ZCode degrades gracefully.
  3.18's official-plugin command endpoint uses the same headers and is
  equally unavailable.
- `interaction/requestProviderRuntimeHeaders` and the browser-control reverse
  requests (`interaction/browserList` / `browserExecute`) fail closed: Gian
  does not supply provider headers or drive a browser over this surface.
- Steer text is limited by the upstream 200 KB guide input cap
  (`core/src/runtime/helpers/steering.ts:11`).
- After an app-server restart, upstream discards queued steer inputs by
  design (`fault.command.inputDiscardedOnRestart`); the proxy surfaces the
  interrupted turn honestly rather than replaying lost guides.
- Streaming delta batching at the protocol edge reuses the first delta's
  identity (`server-operations.ts` delta batching); replay identity is stable
  for tool/message facts, not for individual delta chunk boundaries.
- Desktop authorization is not imported. Users configure the ZCode provider
  account; Gian never reads Desktop private OAuth services.

## Verification

- `pnpm -F @gian/zcode-proxy build && pnpm -F @gian/zcode-proxy test` —
  deterministic suite against the scriptable fake app-server, covering every
  row of the capability map above, live/replay identity, Registry catalog
  safety, restart recovery, and response-barrier ordering.
- `pnpm -F @gian/zcode-proxy test:real-app-server` — EXPLICIT canary against a
  real standalone runtime (synthetic config, no model traffic). It skips with
  an explicit note when only the installed ZCode.app bundle is present
  (missing `provider/zcode-builtin.json`; the bundle is never modified).
