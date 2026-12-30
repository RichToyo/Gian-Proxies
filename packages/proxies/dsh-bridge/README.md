# @gian/dsh-bridge

Gian-managed Cordis bundle that speaks `gian.dsh.bridge/1.0` inside a
binding-scoped DSH profile. The bundle is a patch layer applied **after**
`@deepseek-ai/dsh-base`; it does not mount DSH Web, Browser UI, or the headless
one-shot runner, and it keeps stdout exclusively for bridge JSON-RPC. It mounts
the official `standard`, `ptc`, `minimal`, and `cordis` Agent presets, disables
the base global tools, and preserves native preset activation diagnostics.

## Runtime baseline

Bridge 0.1.16 requires exactly `@deepseek-ai/dsh@0.3.0-rc.5` and a matching
`@deepseek-ai/dsh-mcp-client` for per-Agent host services. Session format
remains 4. Use Bridge 0.1.15 for 0.3.0-rc.4, 0.1.14 for 0.3.0-rc.3 and
0.1.13 for 0.2.2-rc.5. The presets depend on Office
Kit, tool-document, the base preset registry and tool-registry-ptc. The old
tool-office and tool-executor-ptc packages are not interchangeable. Upgrade
the runtime lock and Proxy manifest together before packaging this candidate.

Do not widen the peer to 0.4.0-rc.1 or 0.4.0-rc.2. Both skip Bridge 0.1.16.
Changing only the peer still leaves the standard and cordis presets broken:
`@deepseek-ai/dsh-workflow-ptc` and `@deepseek-ai/dsh-tool-workflow` no
longer ship. Requalify the preset composition and per-Agent MCP integration
before moving to the 0.4 line.

PTC exposes only `run_code` in both the root registry and the model tool
list. Nested SDK bindings are not root tools. In particular, web tools can
be absent when the chat route cannot authenticate. An offline preset check
must not require a direct `web_search` tool.

Handshake reads the Bridge version from package metadata.
The real Cordis host probes the mounted services at `initialize` and reports
only what is present.

## Contract

- Schema: `src/schema.ts` (method/notification tables, JSON-RPC envelope).
- Transport: `src/jsonrpc.ts` (UTF-8 NDJSON stdio, no batch, ≤16 MiB lines).
- Server: `src/server.ts` (bridge/1.0 request routing and correlation).
- Real runtime seam: `src/cordis-host.ts`; deterministic fake: `src/fake-host.ts`.

## Scheduling and lifecycle

`runBridgeInput` runs one lane per Gian session; process-level reads run
concurrently, `turn.interrupt` / `interaction.respond` / `shutdown` overtake,
and `initialize` is a barrier. A request whose envelope `deadlineAt` has passed
is refused without running; `turn.start` re-checks it before the native turn is
admitted and `session.create` / `resume` / `fork` dispose an Agent created after
it. Stdin EOF leaves DSH through `appExit` (SIGTERM as fallback). The catalog
revision is derived from the catalog content, and `catalog.changed` is
announced only when that revision changes. The host patch disables
`session-log-deepseek` and mounts `skill-office` for the presets' `tool-document`.

## Native capabilities

- **Structured input** — `turn.start` admits `localImage` / `localFile` /
  `skill` items through the native boundaries *before* any turn ordinal is
  consumed: images and files are committed via `ctx.attachments.saveImages` /
  `saveFile` into durable `ImageAttachmentRef` / `FileAttachmentRef` content
  blocks (`@deepseek-ai/dsh-attachment`); skills resolve through
  `ctx.skills.get` and inject the runtime's own `renderSkillContent` body as
  instructions-form context with the native `skill-invocation` source.
  Path, existence, media-type, and byte-limit failures reject the turn
  without appending an event.
- **Steer** — `turn.steer` calls `agent.steer` (consumed at the nearest step
  boundary of the open turn) and refuses with `TURN_NOT_FOUND` when no native
  turn is open; queueing for a later turn is never substituted.
- **Fork** — `session.fork` uses the native fork path
  (`agents.create` with `parentSession` / `isSeeded` / verified seed prefix /
  `inheritedEventCount`): head forks anchor on the verified last closed turn,
  turn forks cut exactly at the source turn's durable `turn/end` seq, and any
  unverifiable boundary returns `FORK_BOUNDARY_UNAVAILABLE` instead of a
  guessed sequence number. Parents are only read.
- **Native history** — `session.native.list` projects
  `ctx.sessionPersistence.list()` metadata (subagent-origin children stay out);
  `session.events.read` pages the live durable log for replay. Adoption of
  unattested native sessions still fails closed (the storage contract exposes
  no ownership identity); Gian-owned sessions resume through
  `AgentRegistry.resume` behind the per-process Host binding proof.
- **Interactions** — tool approvals ride the `approval/request` waterfall and
  structured user questions (single/multi select, free text, plan-review
  intent) ride `user-questions/request`; both are anchored on the durable ask
  audit seq, settle every pending entry on session close or runtime exit, and
  a dismissed question fails the native ask rather than fabricating an answer.
- **Plan / diff facts** — `todo/write`, `plan/mode`, `approval/*` audit, and
  `tool/result` fs-diff meta (`FsDiffMeta`) are forwarded verbatim as durable
  session events for the proxy to project.
- **Subagents** — `subagent/start` / `subagent/end` runtime events and
  attributed child tool activity are bridged with the parent Gian session and
  the native runId; unattributable children are dropped rather than guessed.
- **Host services** — `session.create` and `session.fork` may carry
  Streamable HTTP MCP descriptors for that session only. The bridge loads
  `@deepseek-ai/dsh-mcp-client` from the running DSH install (exact version
  match, qualified DSH releases only) and mounts one client per descriptor in
  the Agent `setup` scope, the same way DSH's own ACP bridge mounts
  per-session MCP servers. Tools appear as `mcp__<server>__<tool>`, headers
  stay inside that Agent scope and are never echoed, and a resumed session
  mounts only the descriptor sent with the resume. A descriptor that cannot
  connect or list tools within 15 seconds fails the request with
  `RUNTIME_UNAVAILABLE` and the Agent is rolled back. `initialize` advertises
  `integration.mcp.streamableHttp` only when that client is available.
- **Customization inventory** — read-only `customization.list` / `detail`
  over `ctx.skills` (`provider_api`); MCP servers are static profile plugin
  instances and hooks have no enumeration registry in this build, so those
  kinds answer `provider_unsupported` with evidence.
- **Model selection** — provider/model/effort stay per-Agent via the
  `system-prompt/assemble` + `agent/request` waterfalls; an effort the
  selected model does not advertise is cleared instead of guessed. Catalog
  input descriptors advertise exactly the attachment/skill surfaces the
  runtime exposes.
- **Unsupported with evidence** — `session.rename` (`SessionHeader` still has
  no title; `SessionTitleService.rename` exists and is not connected in this
  migration) and native history deletion (no delete in the
  `SessionPersistence` contract: `create/open/flush/stat/list`) remain
  unsupported; the bridge never writes user-global config or storage directly.
  Durable logs are read with `snapshotEvents()`. DSH imports
  `$DSH_HOME/settings.yaml` once and renames it `settings.yaml.imported`;
  the Gian profile installer does not write that file.

## Test

```sh
pnpm -F @gian/dsh-bridge test
```

The suite drives two root sessions and an in-process child through the bridge
server with a fake host: event, config, interaction (approvals and structured
questions), cancellation, independent close, structured attachments, skills,
steering, fork boundaries, native list, subagent lifecycle, and
customization inventory — zero model calls.

Real-runtime acceptance (booting the installed DSH package with an isolated
Gian profile for preset, settings, stdout-purity, and process-cleanup canaries,
and any real Provider Turn) is a separately authorized action outside `test:all`;
no-cost protocol handshakes and metadata canaries are scheduled by the coordinator.
