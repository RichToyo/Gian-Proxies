# Gian Agent Proxies — Go Rewrite Audit & Architecture (`packages/proxies-go/`)

- **Status**: Phase 1 (Audit + Shared Go Proxy SDK + `codex-proxy` v0.4.5 & `antigravity-proxy` v0.1.10)
- **Baseline Authority**: `RichToyo/Gian-Dev` `origin/release/0.7.9` (`3ed699fe9b`), plus shipping hardening deltas from `fix/antigravity-proxy-0.1.10` (`a6d3a11`) and `codex-proxy` `0.4.4`/`0.4.5` (`b77dc48` / `bdd6d22`)
- **Wire Protocol**: `gian.proxy/2.0-2.3` targeting wire parity with both the TypeScript Host and Go 0.8 Host (verified via automated Go protocol & fake-CLI integration suites; live Host + live provider CLI qualification is tracked separately below)

---

## 1. Executive Summary & Inventory Findings

Auditing `packages/proxies/` on `origin/release/0.7.9` establishes the exact inventory of all **7 shipping Gian Agent Proxies**:

1. `codex-proxy` (`codex`) — **Wave 1 (implemented in Phase 1)**
2. `antigravity-proxy` (`io.gian.antigravity`) — **Wave 1 (implemented in Phase 1)**
3. `cc-proxy` (`claude`) — **Wave 2**
4. `kimi-proxy` (`kimi`) — **Wave 2**
5. `grok-proxy` (`grok`) — **Wave 2**
6. `dsh-proxy` + `dsh-bridge` (`ai.deepseek.harness`) — **Wave 2** (`dsh-proxy` in Go; `dsh-bridge` remains JS/TS)
7. `zcode-proxy` (`com.zhipu.zcode`) — **Wave 2**

> **Inventory Note (`opencode`)**: There is no `opencode-proxy` package anywhere in `Gian-Dev`. References to `opencode-go` in the repository exist only as mock LLM provider fixture names in DSH and Web UI tests. The 7th shipping proxy is `grok-proxy` (`grok`).

---

## 2. Full 7-Proxy Protocol & Implementation Audit

### 2.1 Overview Matrix

| # | TS Package | `pluginId` | Display Name | Scope | Protocol Versions | Runtime Kind & Binary | Wire Protocol to Runtime | TS `src/` LOC | External Runtime Deps |
|---|---|---|---|---|---|---|---|---:|---|
| 1 | `codex-proxy` | `codex` | Codex | `shared` | `2.3`, `2.2`, `2.1` | External `codex` (v0.173.0 / 0.177.1) | Stdio JSONL RPC (`codex -c check_for_update_on_startup=false app-server --listen stdio://`) | ~5,500 | None (`@gian/*` only) |
| 2 | `antigravity-proxy` | `io.gian.antigravity` | Antigravity | `shared` | `2.3`, `2.2` | External `agy` CLI (v1.5.24–1.5.29) or legacy `agy_acp_server` | ACP v1 NDJSON JSON-RPC 2.0 over stdio (`agy acp`), plus `agy models` / `/usage` print helpers | ~6,200 | `@agentclientprotocol/sdk` |
| 3 | `cc-proxy` | `claude` | Claude Code | `session` | `2.3`, `2.2`, `2.1` | External `claude` (v2.1.334) | Direct `claude -p --input-format stream-json --output-format stream-json` + bidirectional `control_request`/`control_response` (does **not** use `@anthropic-ai/claude-agent-sdk`) | 9,200 | None (`@gian/*` only) |
| 4 | `kimi-proxy` | `kimi` | Kimi Code | `shared` | `2.3`, `2.2`, `2.1` | External `kimi` (v2.7.1–2.10.0) | Dual-lane: `kimi web` loopback HTTP REST + RFC 6455 WS (default) AND `kimi acp` stdio JSON-RPC (when `hostServices` MCP is present) | 8,764 | None (`@gian/*` only) |
| 5 | `grok-proxy` | `grok` | Grok Build | `session` | `2.3`, `2.2`, `2.1` | External `grok` (v1.0.98) | ACP v1 NDJSON JSON-RPC 2.0 over stdio (`grok agent --no-leader stdio`) + `_x.ai/*` extensions | 9,529 | `@agentclientprotocol/sdk` |
| 6 | `dsh-proxy` + `dsh-bridge` | `ai.deepseek.harness` | DeepSeek Harness | `shared` | `2.3`, `2.2`, `2.1` | External Node `@deepseek-ai/dsh` (`bin.js`, v0.2.2-rc.5) | `gian.dsh.bridge/1.0` NDJSON JSON-RPC 2.0 over stdio to in-process Cordis plugin `@gian/dsh-bridge` | 4,585 + 5,001 | `dsh-bridge`: Cordis peer `@deepseek-ai/dsh` |
| 7 | `zcode-proxy` | `com.zhipu.zcode` | ZCode | `shared` | `2.3`, `2.2`, `2.1` | External Node `zcode.cjs` (v0.17.1) | Per-workspace `node zcode.cjs app-server --stdio --surface desktop` using ZCode Protocol v1 (JSONL without `jsonrpc` key + server reverse requests) | 6,952 | None (`@gian/*` only) |

### 2.2 Detailed Provider Specifications

#### 1. `codex-proxy` (`codex`, Wave 1)
- **Capabilities**:
  - `2.1+`: `input.localImage`, `input.skill`, `session.rename`, `session.native.list`, `session.replay`, `session.create.forkBoundaries`, `sidechat`, `session.fork`, `session.fork.atTurn`, `integration.mcp.streamableHttp`, `turn.steer`, `interaction`, `event.reasoning`, `event.plan`, `event.diff`, `event.usage`.
  - `2.2+`: `runtime.discover`, `runtime.probe` (and `runtime.install.plan` in bootstrap mode).
  - `2.3`: `customization.list`, `account.quota.read`.
  - Explicitly unsupported: `catalog.resolve`, `session.native.delete`, `input.localFile`.
- **Environment & HOME Isolation**: `GIAN_AGENT_HOME` (absolute) sets `CODEX_HOME`; falls back to `CODEX_HOME` then `~/.codex`. Auto-update disabled via `-c check_for_update_on_startup=false`. In Go, `GIAN_PLUGIN_DATA_DIR` persists `sidechat-resume.key` and `sidechat-closed.json` (while replay paging uses immutable in-memory cursor pages backed by fresh `thread/read` calls on `cursor: null`, rather than disk `codex-replay-cache/`).
- **Underlying CLI Protocol**: Spawns `codex -c check_for_update_on_startup=false app-server --listen stdio://`. Outbound JSONL omits `"jsonrpc"` and writes through a bounded, context-cancellable writer goroutine. Handshake sends `initialize` (`clientInfo`, `capabilities: { experimentalApi: true, requestAttestation: false }`) then `initialized` notification. RPCs: `thread/start`, `thread/resume`, `thread/fork`, `thread/read`, `thread/list`, `thread/archive`, `thread/unsubscribe`, `thread/name/set`, `thread/compact/start`, `thread/inject_items`, `turn/start`, `turn/interrupt`, `turn/steer`, `model/list`, `skills/list`, `hooks/list`, `config/read`, `account/read`, `account/rateLimits/read`.
- **MCP & Translation Isolation**: Passes `config: { mcp_servers: { <id>: { url, http_headers } } }` in `thread/start`, `thread/resume`, `thread/fork`, and `/clear` or `/new` rotations. When `gian.translation === true`, native resume and `hostServices` are rejected (`CONFIG_VALUE_INVALID`), effective config is inspected via `config/read`, inherited `features` (+ 13 explicit tool/feature keys), `mcp_servers`, `plugins`, and `apps` (+ `_default`) are disabled, and `thread/start` fails closed unless the response confirms `approvalPolicy: "never"`, `sandbox.type: "readOnly"`, and `sandbox.networkAccess: false`.
- **Quota Probing**: Checks `hasBoundQuotaHome(CODEX_HOME)` and `GIAN_RUNTIME_BIN`, fails closed if `config/read` lacks a valid `config` object or uses a non-OpenAI provider / custom base URL, calls `account/read` (requires `chatgpt` account type, reads `account.email ?? auth.userId`, refuses empty identities, caches identity/quota per app-server generation with timeout fallback), and strictly validates `account/rateLimits/read` windows without silent clamping.
- **Customization**: `skill` (`skills/list`), `hook` (`hooks/list` parsing `data[].hooks[]` with shell command redaction), `mcp` (`codex mcp list --json`, canonical locator `mcp:<name>`, `origin: {kind: "unknown"}`), `rule` (symlink-safe walk of `<CODEX_HOME>` and workspace `AGENTS.override.md` / `AGENTS.md` / `config.toml` `project_doc_fallback_filenames`, using canonical `nativeType` values `agents.override.md` / `agents.md` / `claude.md` / `other-discovered`, distinguishing unset vs declared-empty `[]` vs unreadable `config.toml`, emitting `EFFECTIVE_STATE_UNRESOLVED` on invalid/unreadable configs and `INVENTORY_TRUNCATED` at 500 items).
- **Special Quirks**:
  - Oversized `thread/started` notifications (>2 MiB / >16 MiB) are matched whitespace-tolerantly and dropped rather than killing the shared app-server.
  - Non-startup RPC timeouts trigger an asynchronous, deduplicated `thread/list` liveness probe and retire the app-server generation only if the probe itself times out.
  - Approval modes (`ask`, `auto`, `full-access`, `custom`) map explicitly to `sandboxPolicy`, `approvalPolicy`, and `approvalsReviewer` (`user` vs `auto_review`).
  - Slash intercepts for `/compact`, `/clear`, and `/new` (with or without trailing arguments) run before `turn/start` and preserve MCP `hostServices`.

#### 2. `antigravity-proxy` (`io.gian.antigravity`, Wave 1)
- **Capabilities**:
  - Always (`2.2+`): `catalog.resolve`, `catalog.modeSemantics`, `interaction`, `event.reasoning`, `event.plan`, `event.diff`, `event.usage`, `turn.steer`, `runtime.discover`, `runtime.probe`, `runtime.install.plan`, `input.localFile`.
  - Conditional (derived from ACP `initialize.agentCapabilities` + binary qualification): `integration.mcp.streamableHttp`, `session.native.list`, `session.replay`, `session.fork`, `sidechat`, `input.localImage`.
  - `2.3`: `account.quota.read`.
  - Unsupported: `customization.list`, `session.fork.atTurn`, `session.rename`, `session.native.delete`, `input.skill`.
- **Environment & HOME Isolation**: `agy` CLI always ignores `GEMINI_HOME` and uses the OS account `~/.gemini` and Keychain; proxy deletes `GEMINI_HOME` and sets `AGY_CLI_DISABLE_AUTO_UPDATE=true`. Runs inside private `<GIAN_PLUGIN_DATA_DIR>/agy-cwd` (`0700`) so `agy` does not treat `/` or the plugin data dir as a workspace root. Each permission profile runs in its own lane process: sessions of a bot or of one of its Workers launch with `--dangerously-skip-permissions` (Gian gives its tools to every session, so the greeting of its tool server tells them apart, see `host_greeting.go`), custom permission profiles materialize merged `settings.json` in `<GIAN_PLUGIN_DATA_DIR>/agy-lanes/lane-<hash>`, pass `--cli_dir_name`, verify adoption via PID log (`*-<pid>.log`) before accepting sessions, and clean up only the generation-owned settings file (by `dev`/`ino`/`modTime`). Isolated-worker qualified builds pass `--process-per-session --gemini-dir <abs> --app-data-dir <rel>`, and `GIAN_AGY_SUBSCRIPTION_ONLY=1` enforces exact binary qualification, `SubscriptionOnlyArgs`, and rejection of alternate billing env vars.
- **Underlying CLI Protocol**: ACP v1 NDJSON JSON-RPC 2.0 over stdio (`agy acp`) with a non-blocking bounded writer goroutine and notification-only `session/cancel` (no `id`, no reply awaited), plus short-lived CLI commands (`agy --output-format json models`, `agy --help`, `agy changelog`, `agy --output-format json --print /usage --print-timeout 20s --disable-slash-commands=false`). `runtime.probe` performs a real ACP `initialize` handshake (never `--version`), requiring `agentInfo.name == "Antigravity ACP Server"` and SemVer `>= 1.5.9`.
- **MCP Integration**: Bound `agy` CLI NEVER receives Host MCP `Authorization` bearer headers directly, even when `agentCapabilities.mcpCapabilities.http: true` is advertised. Instead, `hostServices` requires exact SHA-256 + `acpVersion` relay qualification and routes strictly through a Unix-domain-socket stdio relay (`--gian-mcp-stdio`) with loopback-only `/internal/mcp` validation, `gian_mcp_v1` bearer format check, redirect rejection, 1 MiB request / 4 MiB reply caps, active-session tool policy, forcible socket teardown on `Close()`, and `tools/list`-only membership tracking. Direct ACP HTTP MCP is permitted only for non-CLI standalone ACP servers.
- **Quota Probing**: `source: "cli"`, `authRevision: null`. Enforces the default OS `HOME` guard (`unsupported` when overridden), runs the 3-step preflight (`--help` -> `changelog` >= `1.1.11` -> `/usage`) with `dev`/`ino`/`size`/`mtime` helper revalidation before and after every step, strictly validates response fields against control characters and range bounds, and bounds total work to 24s.
- **Special Quirks (incorporating v0.1.8–0.1.10 hardening)**:
  - **Bounded `session.create` (26s cap)**: Starts the 26s deadline BEFORE takeover and atomic capacity admission; rejects unhydrated/empty `configOptions` by recycling the lane once and failing closed if still unhydrated; reaps late-settling native sessions cleanly.
  - **Orphan `CONFLICT` wedge prevention**: Serializes concurrent in-flight `session.create` calls for the same `sessionId` and cleanly takes over an idle never-used attachment when only the ephemeral `hostServices` `Authorization` bearer token rotated, while keeping strict `CONFLICT` checks for real parameter changes or post-turn reuses.
  - **Cold catalog timeout hardening & revision parity**: Caps `agy models` at 22s, isolates `account.quota.read` (`__quota__`) and sessionless `catalog.*` (`__catalog__`) dispatch lanes, hashes identical permission-option catalog projections between session snapshots and `catalog.resolve`, accepts both live and cold catalog revisions, projects target-model thinking options preferring `"medium"`, and falls back to a verified warm catalog on transient timeouts only.
  - **Atomic 32-session capacity & LRU idle hibernation**: Reserves native slots atomically under lock across `session.create`, `session.fork`, `sidechat.create`, `sidechat.resume`, and hibernation wakes (preventing concurrent overshoot past 32); rolls back without marking a victim hibernated if native `session/close` fails.
  - **Model family + Thinking projection**: Splits `*-{low,medium,high,xhigh,max}` model variants into a base `model` family selector plus a synthetic `thinking` selector, and annotates native `mode` with `modeKind: "provider-native"` (`catalog.modeSemantics`).

#### 3. `cc-proxy` (`claude`, Wave 2)
- **Capabilities**: `2.1+` `input.localFile`, `input.localImage`, `catalog.resolve`, `session.rename`, `session.native.list`, `session.replay`, `sidechat`, `session.fork`, `session.fork.atTurn`, `integration.mcp.streamableHttp`, `interaction`, `turn.steer`, `event.reasoning`, `event.usage`; `2.2+` `runtime.discover`, `runtime.probe`; `2.3` `customization.list`, `account.quota.read`.
- **CLI & Wire Protocol**: Does **not** depend on `@anthropic-ai/claude-agent-sdk`. Directly spawns `claude -p --input-format stream-json --output-format stream-json --verbose --include-partial-messages --replay-user-messages --strict-mcp-config ...` with bidirectional `control_request`/`control_response` (`initialize`, `interrupt`, `set_model`, `set_permission_mode`, `can_use_tool`, `get_usage`).
- **Environment & HOME**: Honors `CLAUDE_CONFIG_DIR` only when distinct from default `~/.claude` (preserving native macOS Keychain credential selection for the default home); sets `DISABLE_AUTOUPDATER=1`, `DISABLE_UPDATES=1`. Optional `ENABLE_PROMPT_CACHING_1H=1` for direct API keys.
- **MCP Integration**: Writes mode `0600` temp file with `{ mcpServers: { [name]: { type: "http", url, headers } } }` and passes `--strict-mcp-config --mcp-config <tmpfile>` (unlinked on exit).
- **Quota & Customization**: Ephemeral `--print --input-format stream-json` process running `initialize` + `get_usage` control requests; full 4-kind (`skill`, `mcp`, `hook`, `rule`) symlink-safe disk scanner.
- **Quirks**: Direct manipulation of Claude's `~/.claude/projects/...` JSONL transcript DAG (`parentUuid`, compact boundaries) for `session.replay`, `session.fork`, `session.fork.atTurn`, and `sidechat`.

#### 4. `kimi-proxy` (`kimi`, Wave 2)
- **Capabilities**: `2.1+` `input.localFile`, `input.localImage`, `input.skill`, `catalog.resolve`, `session.native.list`, `session.native.delete`, `session.replay`, `session.rename`, `sidechat`, `session.fork`, `session.fork.atTurn`, `turn.steer`, `interaction`, `event.reasoning`, `event.plan`, `event.diff`, `event.usage`, `integration.mcp.streamableHttp`; `2.2+` `runtime.discover`, `runtime.probe`; `2.3` `customization.list`, `account.quota.read`.
- **CLI & Wire Protocol**: Dual-lane architecture:
  - Default lane (no `hostServices`): supervises `kimi web --json --no-open --port 0 --host 127.0.0.1 --log-level silent`, communicating via loopback HTTP REST (`/api/v1/*`) + RFC 6455 WebSocket (`/api/v1/ws`), guarded by an orphan server watchdog/reclaimer.
  - MCP lane (`hostServices` present): spawns `kimi acp` over stdio NDJSON JSON-RPC 2.0, verifies MCP readiness via `/mcp` command (15s cap).
- **Environment & HOME**: `GIAN_AGENT_HOME` -> `KIMI_CODE_HOME` (default `~/.kimi-code`) + `KIMI_CODE_NO_AUTO_UPDATE=1`.
- **Quota & Customization**: Quota via `kimi web` `/api/v1/oauth/usage` (5h/7d/monthly windows + wallet balance); full 4-kind disk customization scanner.
- **Quirks**: Strict runtime version allowlist; fork/replay/sidechat are available on the `kimi web` lane and explicitly refused on the `kimi acp` lane.

#### 5. `grok-proxy` (`grok`, Wave 2)
- **Capabilities**: `2.1+` `input.localFile`, `input.localImage`, `session.native.list`, `session.replay`, `catalog.resolve`, `integration.mcp.streamableHttp`, `interaction`, `event.reasoning`, `event.plan`, `event.diff`, `event.usage`, `sidechat`, `session.fork`, `session.fork.atTurn`, plus dynamic `turn.steer` (probed via `_x.ai/interject`); `2.2+` `runtime.discover`, `runtime.probe`; `2.3` `customization.list`, `account.quota.read`.
- **CLI & Wire Protocol**: Spawns `grok [--deny MCPTool(*)] [--disallowed-tools search_tool,use_tool] agent --no-leader stdio` speaking ACP v1 + `_x.ai/*` extension RPCs (`auth/info`, `billing`, `interject`, `session/fork`, `mcp/list`, `skills/list`, `hooks/list`).
- **Environment & HOME**: `GIAN_AGENT_HOME` -> `GROK_HOME` (default `~/.grok`), `GROK_DISABLE_AUTOUPDATER=1`, `GROK_SANDBOX`.
- **MCP Integration**: 3-layer isolation boundary (admit HTTP MCPs -> shadow all pre-existing configured MCP names to `http://127.0.0.1:0/gian-mcp-turned-off` -> verify via `x.ai/mcp/list` and fail closed).
- **Quota & Customization**: Quota via `x.ai/auth/info` + `x.ai/billing`; customization via `x.ai/{skills,mcp,hooks}/list` (`rule` returns `provider_unsupported`).

#### 6. `dsh-proxy` + `dsh-bridge` (`ai.deepseek.harness`, Wave 2)
- **Capabilities**: Base `catalog.resolve`, `session.replay`, `session.create.hostBindingProof`, `event.reasoning`, `event.usage`, `event.step`, `event.request`, plus bridge-negotiated capabilities (`turn.steer`, `input.localFile`, `input.localImage`, `input.skill`, `session.fork`, `session.fork.atTurn`, `sidechat`, `session.native.list`, `integration.mcp.streamableHttp`, `interaction`, `event.plan`, `event.diff`, `account.quota.read`), plus `2.2+` `runtime.discover`, `runtime.probe`, and `2.3` `customization.list`.
- **CLI & Wire Protocol**: `dsh-proxy` spawns `<node> --expose-internals <bin.js> --profile gian-<hash> --patch <gian-launch.patch.yml>` and speaks `gian.dsh.bridge/1.0` NDJSON JSON-RPC 2.0 over stdio to `dsh-bridge` (which runs in-process inside DSH's Cordis container).
- **Critical Boundary**: `dsh-bridge` MUST remain compiled JS/TS bundled in `bridge/` because it directly accesses internal Cordis services (`ctx.agents`, `ctx.credentials`, `ctx.llm`, `@deepseek-ai/dsh-mcp-client`). Only `dsh-proxy` (4,585 LOC) is ported to Go, and it must resolve a Node binary (`GIAN_NODE_BIN` or `PATH`) to execute `bin.js`.
- **Environment & HOME**: `GIAN_AGENT_HOME` -> `DSH_HOME` (default `~/.dsh`), `DSH_TELEMETRY_DISABLED=1`, `GIAN_HOST_BINDING_KEY` enforced for native reattach.

#### 7. `zcode-proxy` (`com.zhipu.zcode`, Wave 2)
- **Capabilities**: `2.1+` `input.localFile`, `input.localImage`, `input.skill`, `catalog.resolve`, `session.native.list`, `session.replay`, `session.rename`, `session.fork`, `session.fork.atTurn`, `turn.steer`, `event.reasoning`, `event.plan`, `event.diff`, `event.usage`, `integration.mcp.streamableHttp`, `interaction` (unless `GIAN_ZCODE_DISABLE_INTERACTION=1`); `2.2+` `runtime.discover`, `runtime.probe`; `2.3` `customization.list`. Unsupported: `account.quota.read`, `sidechat`, `session.native.delete`.
- **CLI & Wire Protocol**: Per-workspace pool of `<node> <zcode.cjs> app-server --stdio --surface desktop` processes (plus one catalog app-server) with 10-minute idle parking. Speaks ZCode Protocol v1 (JSONL without `jsonrpc` field + server reverse requests for approvals/questions).
- **Environment & HOME**: Host sets `HOME = dirname(agentHome)` so `$HOME/.zcode` is the isolated root; strips `GIAN_*` (except `GIAN_PLUGIN_ID`/`GIAN_PLUGIN_DATA_DIR`) and Node/Electron loader vars. Requires a Node binary (`GIAN_NODE_BIN` or `PATH`) to run `zcode.cjs`.

---

## 3. Catalog Manifest v4 & Native Go Binary Packaging Impact

Auditing `packages/proxy-catalog-contract/`, `packages/proxy-protocol/src/schemas.ts`, `packages/host/src/plugin-store/`, `packages/host/src/proxy/`, and `scripts/build-proxy-artifacts.mjs` identified **5 concrete packaging requirements** for shipping native Go proxy binaries alongside (or replacing) Node `.mjs` bundles:

1. **Direct Execution vs Node Invocation**:
   - The current TS Host (`protocol-v2-client.ts`, `protected-handshake.ts`, `agents/manager.ts`) and `build-proxy-artifacts.mjs` unconditionally invoke `spawn(nodeBin, [entry, ...])`.
   - **Required Host Adaptation (Go Host & TS Host compat)**: Dispatch by entry extension/metadata (or magic bytes/manifest runtime hint): `.mjs`/`.cjs`/`.js` entries invoke `nodeBin`, while native binary entries (extensionless on POSIX, `.exe` on Windows) execute `entry` directly with `args` (`--self-test` etc.).
2. **Executable Permissions on Safe Extraction**:
   - `packages/host/src/plugin-store/safe-extract.ts` (`extractGzipUstar`) currently writes all extracted files with fixed mode `0o600`.
   - **Required Host Adaptation**: Preserve the execute bit (`0o700`) specifically for the validated `manifest.entry` file (or allow `0o700` when tar header has `mode & 0o111` on `manifest.entry` only, keeping all other assets `0o600`).
3. **Windows `.exe` Extension in `DANGEROUS_PATH`**:
   - `package-validate.ts` rejects `[.](?:node|dylib|so|dll|exe)$/i`. On macOS/Linux an extensionless `manifest.entry` (e.g. `codex-proxy`) already passes both `manifestV4Schema` and `DANGEROUS_PATH`. On Windows (`win32-x64`), `validateCatalogPackage` must allow `manifest.entry` itself to end with `.exe` while continuing to block stray `.exe`/`.dll`/`.so`/`.dylib`/`.node` files.
4. **Archive Size Caps**:
   - `extractGzipUstar` enforces `MAX_ARCHIVE_BYTES = 64 MiB`, `MAX_SINGLE_FILE_BYTES = 16 MiB`. Stripped Go binaries (`-ldflags="-s -w"`, zero external deps) for `codex-proxy` and `antigravity-proxy` compile to ~7–10 MiB uncompressed (~3–4 MiB `.tar.gz`), fitting comfortably inside the existing 16 MiB single-file and 64 MiB archive budgets!
5. **Node Launcher Env for `dsh-proxy` and `zcode-proxy`**:
   - Unlike `codex`, `antigravity`, `claude`, `kimi`, and `grok` (all native executables), `dsh-proxy` and `zcode-proxy` spawn Node.js CLI runtimes (`bin.js` and `zcode.cjs`). Once those two proxies are Go binaries, `os.Executable()` is no longer Node; the Go Host should pass `GIAN_NODE_BIN` (with fallback to `PATH` lookup for `node`) when spawning them.

---

## 4. Shared Go Proxy SDK Architecture (`pkg/proxysdk`)

`packages/proxies-go` is a standalone Go 1.26 module using **only the Go standard library** (zero third-party dependencies). `pkg/proxysdk` provides the reusable server foundation for all 7 proxies:

- **Transport & Framing (`framing.go`)**:
  - `FrameReader` backed by `bufio.Reader` (unbounded pre-newline reading with strict enforcement of `MaxNDJSONLineBytes = 16 MiB`, `+1` allowance only for trailing `\r`, strict `utf8.Valid` check failing closed with `PARSE_ERROR`).
  - `FrameWriter` protected by a `sync.Mutex` ensuring concurrent responses and notifications **never interleave mid-line**, enforcing outbound 16 MiB frame caps and `SetEscapeHTML(false)` JSON encoding.
- **Protocol Constants, Types & Errors (`constants.go`, `types.go`, `errors.go`)**:
  - Exact definitions for protocol versions `2.0–2.3`, all 28 capabilities, all 25 RPC methods, all 19 notifications, all 6 JSON-RPC error codes, and all 24 domain error codes with fault classes (`connection`, `session`, `request`).
- **Response-before-Notification Ordering & Typed Emitters (`notify.go`, `server.go`)**:
  - Per-stream atomic sequence allocation + sink enqueue (`1, 2, 3, ...`) and typed emitters for all 19 notifications (`TurnStarted`, `InputRecorded`, `ContentDelta`, `ContentCompleted`, `SessionUpdated`, `TurnCompleted`, `TurnFailed`, `SessionRuntimeError`, `ProcessRuntimeError`, `ActivityUpdated`, `StepUpdated`, `RequestUpdated`, `InteractionRequested`, `InteractionResolved`, `PlanUpdated`, `DiffUpdated`, `UsageUpdated`, `CatalogChanged`, `HistoryChanged`), enforcing the 1 MiB cap on activity detail payloads with bounded truncation metadata.
  - Per-session notification gating (`notificationGate`) preserving strict FIFO flush ordering without stalling unrelated sessions during slow quota/create requests, plus an unconditional `flushForce` for `sidechat.close` regardless of concurrent holders on the same key.
  - Concurrency scheduler matching `@gian/proxy-kit`: `BarrierMethods` (waits for all earlier active & pipelined tasks), `PipelinedMethods`, `OvertakeMethods`, and per-session serialized lanes via `LaneKey`, classifying valid non-object JSON (e.g. arrays) as `-32600` (`INVALID_REQUEST`).
  - Clean teardown on `shutdown`, stdin EOF, `SIGINT`, and `SIGTERM`, including context-cancellable reader exit.
- **Security, Supervision & Bootstrap (`host_binding.go`, `redact.go`, `supervisor.go`, `supervisor_unix.go`, `bootstrap.go`, `sidechat_store.go`)**:
  - Exact HMAC-SHA256 `SignHostBinding` / `VerifyHostBinding` and `QuotaIdentity` using `MarshalJSJSON` (matching JS `JSON.stringify` byte-for-byte, including literal UTF-8 `U+2028`/`U+2029` and unescaped `<>&`) and constant-time comparison.
  - Secret redaction (`RedactSensitiveText`, `RedactShellCommandText`, `RedactValue`, `RedactCustomizationTarget`) and `StableCustomizationID` (`ci1_<sha256[:32]>`).
  - POSIX process-group supervisor isolated behind `//go:build unix` (`Setpgid: true`, explicit `os.Pipe()` draining before `cmd.Wait()`, `SIGTERM -> grace -> SIGKILL -> ESRCH` group reap, and propagated reap errors).
  - Built-in `--self-test`, `GIAN_RUNTIME_BOOTSTRAP=1` 2.2-only server (`"candidates":[]` always present on managed install plans), `RuntimeInstallPlanner`, and fail-closed AES-256-GCM `OpaqueSidechatResumeStore` with strict canonical base64url token validation.

---

## 4.5 Verification Status (Fake-Runtime Unit/Integration Coverage vs Pending Live Qualification)

> **Important Scope Boundary**: All Go test suites below run against in-process fake CLI helpers (`TestHelperProcess` subprocesses emulating `codex` and `agy`) in fully isolated environments (`env HOME=$(mktemp -d) GOCACHE=$(mktemp -d) GOWORK=off GOFLAGS=-mod=readonly`). Positive Antigravity quota unit tests inject a synthetic matching `OSUserHome` + fixture `HOME` while retaining a mismatched-home negative test to keep the production default-account-home guard intact. Live production parity against real installed `codex` / `agy` binaries, live TypeScript Host, and live Go 0.8 Host remains **pending live qualification**.

| Area | Verification Method | Coverage Scope |
|---|---|---|
| `pkg/proxysdk` framing, per-session notification gate + unconditional `sidechat.close` flush, atomic stream sequencing, 1 MiB detail cap, oversized RPC error fallback, HMAC `U+2028`/`U+2029`, sidechat token canonicalization, barrier/pipelined scheduling, pipe EOF teardown | `go test -race -count=3 ./pkg/proxysdk` (isolated `HOME` & `GOCACHE`) | **Unit / Protocol tests passing** |
| `codex-proxy` (`0.4.5`): translation fail-closed isolation (incl. `/new`, `/clear`, fork, sidechat rejection), native `thread/read` replay chronology + numeric timestamps + failed-turn lifecycle, turn/fork/sidechat/interaction idempotency & conflict checks, TS-shape active-input sidechat injection, stale-turn filtering, terminal/approval ordering serialization, safe writer cancellation & retirement, delayed interrupt rejection, strict quota validation, customization (`hooks`/`mcp:<name>`/`rule` fallback states) | `go test -race -count=3 ./internal/codex` (fake `codex` subprocess, isolated `HOME` & `GOCACHE`) | **Fake-CLI unit/integration tests passing** |
| `antigravity-proxy` (`0.1.10`): no direct Host bearer forwarding to bound `agy`, qualified stdio relay with alias rewriting + native ID enforcement + Side Chat approval, permission lanes + PID-log adoption verification + generation-owned settings cleanup + private `agy-cwd` + subscription-only checks, per-lane native identity isolation, end-to-end create deadline + delayed option hydration, atomic cap-1 concurrent eviction, reusable target-model catalog revision, fork child replay rebinding, terminal/approval ordering, safe ACP writer, quota param validation & home guard | `go test -race -count=3 ./internal/antigravity` (fake `agy` subprocess, isolated `HOME` & `GOCACHE`) | **Fake-CLI unit/integration tests passing** |
| Static `CGO_ENABLED=0` binaries + isolated `env -i HOME=/tmp --self-test` | `make build` + direct CLI execution | **Binary build & self-test passing** |
| Live interop against real installed `codex` / `agy` binaries, live TypeScript Host, and live Go 0.8 Host | Live integration / manual qualification | **Pending live qualification** |

---

## 5. Wave 2 Parallel Migration Plan (Remaining 5 Proxies)

All 5 remaining proxies sit cleanly on top of `pkg/proxysdk` and can be built in parallel across independent Go packages (`internal/dsh`, `internal/zcode`, `internal/grok`, `internal/claude`, `internal/kimi`) plus `cmd/*`:

| Wave 2 Track | Package | Shared Building Blocks | Key Migration Focus | Estimated Effort |
|---|---|---|---|---|
| **Track 2A** | `internal/dsh` + `cmd/dsh-proxy` | `pkg/proxysdk` + Node resolver | Port `gian.dsh.bridge/1.0` stdio client, binding-scoped profile/symlink installer, and `GIAN_HOST_BINDING_KEY` checks. Keep `dsh-bridge` as bundled JS. | Small–Medium |
| **Track 2B** | `internal/zcode` + `cmd/zcode-proxy` | `pkg/proxysdk` + Node resolver | Port ZCode Protocol v1 (no `jsonrpc` key + reverse requests), per-workspace `app-server` pool with 10m idle parking, and ownership store. | Medium |
| **Track 2C** | `internal/grok` + `cmd/grok-proxy` | `pkg/proxysdk` + shared `internal/acp` (extracted from `internal/antigravity/acp.go`) | Port `_x.ai/*` extensions, dynamic `_x.ai/interject` probe, 3-layer MCP turn-off shadowing, and API-backed customization/quota. | Medium–High |
| **Track 2D** | `internal/claude` + `cmd/cc-proxy` | `pkg/proxysdk` + shared disk customization walker | Port `claude -p --input-format stream-json` control protocol, JSONL transcript DAG reader/watcher/forker, and 4-kind customization scanner. | High |
| **Track 2E** | `internal/kimi` + `cmd/kimi-proxy` | `pkg/proxysdk` + shared `internal/acp` + disk customization walker | Port dual-lane backend (`kimi web` REST + WS client + orphan watchdog, and `kimi acp` MCP lane) plus 4-kind customization scanner. | High |

### Recommended Wave 2 Execution Order
1. Extract `internal/antigravity/acp.go` into a shared `internal/acp` package (immediately reusable by `grok-proxy` and `kimi-proxy`'s ACP lane) and add a small `internal/customscan` helper (reusable by `codex`, `claude`, and `kimi`).
2. Launch Tracks 2A (`dsh-proxy`), 2B (`zcode-proxy`), 2C (`grok-proxy`), 2D (`cc-proxy`), and 2E (`kimi-proxy`) in parallel, reusing the existing TS fake-runtime test fixtures (`fake-claude-runtime.mjs`, `fake-app-server.mjs`, `dsh-bridge/src/fake-host.ts`) plus Go `TestHelperProcess` suites for 1:1 parity verification.
