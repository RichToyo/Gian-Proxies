# @gian/grok-proxy

Proxy 0.4.2 targets the managed Grok CLI **1.0.98**,
pinned to the official raw macOS arm64 bytes from
`https://x.ai/cli/grok-1.0.98-macos-aarch64` (192034928 bytes, sha256
`24f2280ab78d679b0cee09d3714845ca466034f8a8ec95b061f33ba12b7c3351`; xAI
publishes no digest, so it was computed and re-verified independently).
Proxy 0.4.1 (Catalog 79) moved to 1.0.98; Proxy 0.4.2 gives bots their Gian
tools on it and turns off user-configured MCP in every Gian session (see
"Host Streamable HTTP MCP injection").
Credential-free ACP `initialize` and `session/new` were checked against 1.0.98;
real Provider turns remain a separate acceptance check.

Shared structured-runtime adapter for Grok Build's ACP server.

The process bridges two newline-delimited JSON protocols:

- stdin/stdout facing Gian Host: `gian.proxy/2.1`-`2.3`, served by
  `@gian/proxy-kit`. Requests are serialized per session; approval answers,
  interrupt, steer and shutdown overtake a busy session; `initialize` is a
  barrier; customization and quota reads run beside the sessions. A
  notification waits only for in-flight requests of its own session, and
  outbound lines are capped at the 16 MiB frame limit.
- a session-scoped child `grok [--deny <rules>...] [--disallowed-tools search_tool,use_tool] agent --no-leader stdio`:
  official ACP v1 via `@agentclientprotocol/sdk`. The Proxy process starts only
  after the Gian session cwd and sandbox profile are known. The default profile
  is `workspace`. Grok 1.0.98 `agent stdio` does not apply the top-level
  `--deny` and `--disallowed-tools` flags; they stay only as defense in depth.
  MCP isolation comes from the session `mcpServers` list (see below).

## Native x.ai extension surface

The stdio `grok agent` registers administrative operations as `x.ai/*`
extension methods. On the wire those names are `_x.ai/*`. The Proxy does not
treat `grokShell` or `agentVersion` as proof that a method exists. A
prefixed-wire `-32601` refutes it. `turn.steer` is advertised only after
`_x.ai/interject` answers `-32602` with `session not found` for a session
that was never created. Unsupported methods are
`CAPABILITY_NOT_SUPPORTED` instead of a fake success:

- `x.ai/interject` — mid-turn steer (`turn.steer`).
- `x.ai/session/fork` — native fork with head and exact-turn anchors
  (`targetPromptIndex`, 0-based inclusive); backs `session.fork` and Side
  Chat.
- `x.ai/session/rename` — native rename; method-not-found surfaces honestly.
- `x.ai/session/delete` — native delete, guarded: attached or
  Side-Chat-backed sessions and sessions missing from the native directory
  listing are never deleted.
- `x.ai/mcp/list`, `x.ai/skills/list`, `x.ai/hooks/list` — read-only
  inventory backing `customization.list`/`customization.detail`. Nothing is
  executed and no MCP server is contacted by the inventory paths.

Reverse requests from the agent (`x.ai/ask_user_question`,
`x.ai/exit_plan_mode`, `x.ai/mcp/elicit`) map to Gian `interaction.requested`
events; answers, partial answers, cancellations, and turn-end expiry all
settle the blocked agent request honestly. Interrupt, close, runtime exit,
and the MCP boundary settle a parked permission or question exactly once with
a cancelled outcome before the native cancel. Plan bodies travel as
`context.subject` so the Host renders them; MCP elicitation schemas become
protocol form inputs (string, string enum, boolean, required) and the
response is the MCP `ElicitResult` envelope (`{ action, content? }`) with
typed content rebuilt from the flat protocol values. A schema that uses
anything else (numbers, arrays, nested objects) is declined natively instead
of being faked. Answered interactions accept an identical retried
`responseId` without re-executing natively; a reused `responseId` with a
different payload conflicts, even after the turn has ended.

Plan cancellation carries optional feedback back to `x.ai/exit_plan_mode`.
ACP permission selections return the exact advertised option id; its response
has no defined feedback field. A native rejection can end the prompt, with
revised instructions sent in the next user turn. The Proxy does not fabricate
an acknowledgement or inject an undocumented native feedback payload.

Known model/config bookkeeping notifications stay session-scoped. Sparse tool
updates and turn-end closure retain the original tool title and presentation;
Question cancellation resolves as cancelled on the Host wire.

Model and reasoning effort are per-session state. Grok 1.0.98 returns a
typed `configOptions` list (`model`, and `reasoning_effort` when the model
takes one) from `session/new`, `session/load` and `session/resume`; the Proxy
adopts it as the session's evidence and changes it with the standard
`session/set_config_option`. `config_option_update` and
`current_model_update` are tracked outside a turn too, so a model Grok
switches on its own (for example when it leaves the list) is republished as
the session's turn options. Fork children inherit the parent's values at fork
time. A BYOK model without an effort option refuses a thinking level.

Turn usage comes from the standard `PromptResponse.usage` (Grok's `_meta`
token fields are only a fallback) and is reported as a per-turn conversation
delta. Context occupancy comes only from `usage_update` (`used`/`size`).

## Process lifecycle and errors

One Grok child serves the session (and its Side Chats). It is stopped after
10 idle minutes (`GIAN_GROK_IDLE_TIMEOUT_MS`, `0` disables); the next turn
resumes the native session with `session/resume` in a new child and
re-applies the selected model and effort. The same path recovers a session
after the child exits unexpectedly: the session is reported `stale` with the
exit and the child's stderr, and the next turn resumes it instead of
prompting a child that never loaded it. `turn.interrupt` sends
`session/cancel`; a prompt that has not settled 10 s later ends as
interrupted and the child is stopped, so the session can take a new turn.

The Proxy keeps a bounded, redacted tail of the child's stderr and attaches
it to startup failures and to turns that die with the child. Sign-in is
decided by the ACP auth code `-32000` (what 1.0.98 sends for `session/new`
without a credential) and surfaces as `RUNTIME_AUTH_REQUIRED` with the CLI's
own text; any other error keeps its message and its native JSON-RPC code in
`details.nativeCode`. The MCP disk scan and the child process resolve the same Provider Home
(`GIAN_AGENT_HOME`, then legacy `GROK_HOME`, then the default directory).

Native fork is never probed speculatively (a probe could create session
files): the first user-requested head fork doubles as the confirming call,
and exact-turn forks open only after that confirmation. Exact-turn forks use
the proven absolute native prompt index — imported history counts first, so a
turn after ten replayed prompts forks at index 10, and a `history:none`
resume whose positions cannot be proven refuses exact-turn forks with
`FORK_BOUNDARY_UNAVAILABLE`. Replay turn identity is positional
(`nativeSessionId` + absolute prompt ordinal); input hashes only verify a
binding, so repeated identical prompts never steal each other's identity, and
a history changed by compact/rewind invalidates the old bindings.

## Host Streamable HTTP MCP injection

`session.create` accepts `hostServices` descriptors
(`{ id, protocol: 'mcp', transport: { type: 'streamable-http', url, headers } }`).
Only Streamable HTTP is admitted (stdio/SSE injection is rejected). Admitted
servers go to `session/new`, `session/load` and `session/resume` as
`{ type: 'http', name, url, headers }`.

Before each session the Proxy reads `x.ai/mcp/list` without a session id. It
names every MCP server Grok would load: `config.toml`, project config,
`.mcp.json`, imported Claude/Cursor/Codex config and plugins. The disk scan
adds the names it finds. Every name the Host did not admit is sent as a
same-name client server at `http://127.0.0.1:0/gian-mcp-turned-off`. A
client server replaces the configured server of the same name for that
session, and nothing can listen on port 0, so Grok never contacts the
configured server. This applies with and without Host MCP, so a plain session
does not open user-configured MCP either.

With Host MCP, the session is inserted only after the session's
`x.ai/mcp/list` is resolved and shows the admitted servers executable, the
turned-off servers without tools, and nothing else executable. Grok 1.0.98
lists a client server as `type: "stdio"` with an empty command and keeps the
configured type and URL for a replaced name, so those fields are not
compared. A later `x.ai/mcp/servers_updated` notification is the
process-local and plugin catalog: it has no session id and does not include
Host MCP injected into a session. The proxy ignores that body and reads
`x.ai/mcp/list` again for each attached session. An empty local catalog does
not by itself remove Host MCP. A real mismatch blocks later turns. The active
turn is cancelled; if that cancel does not finish, the child process is
terminated before the turn is failed. Host services are fixed for the
process: the Grok Proxy is session-scoped, so a new credential comes with a
new Proxy process.

The child receives `GROK_DISABLE_AUTOUPDATER=1` and `GROK_SANDBOX` set to the
requested profile (`workspace` by default, or `read-only`, `strict`, or an
explicit `off`). An inherited `GROK_SANDBOX` does not win. The profile is
fixed for that process. `off` widens filesystem and network access relative
to the sandboxed profiles and does not change approval mode. Enterprise
managed requirements can still override the process, so Gian reports the
requested profile rather than a confirmed effective sandbox.
`workspace.roots` must include the session cwd. The Host may also list the
session attachment directory; that path is not added to the sandbox.

The entry point requires an absolute managed binary path:

```sh
node dist/src/cli/spawn.js --grok-bin /absolute/path/to/grok
```

Implemented host-facing methods are listed by `initialize`. Grok native
session IDs are routed to per-Gian proxy session IDs. `session.replay` imports
native load history when `nativeSession.history` is `replay`, then records
later live turn events with stable `eventId`s. Standard ACP v1 diff content
(`path`/`oldText`/`newText`) is rendered into the unified diffs Host displays;
a pre-rendered runtime `diff`/`unifiedDiff` payload is kept verbatim. Native
`refusal` and `max_turn_requests` stop reasons map to `refused` and
`limit_reached`; unknown reasons stay `other`.

```sh
pnpm -F @gian/grok-proxy typecheck
pnpm -F @gian/grok-proxy test
```
