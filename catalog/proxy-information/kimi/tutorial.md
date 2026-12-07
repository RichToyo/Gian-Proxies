# Kimi Code

## 1. What it does in Gian

Kimi Code Integration connects coding sessions through the Kimi Code 2.7 local server API. Gian displays messages, plans, tools and interactions; the Kimi Runtime owns model work and native sessions. It does not control the Kimi website or parse terminal screens for responses.

The Runtime supplies model and thinking choices. The Proxy speaks only the reviewed Kimi Code 2.7.1 and 2.8.1 server protocol; other releases are refused when the Runtime is checked, with a message naming the supported versions.

## 2. Capabilities and limitations

- Supports text, local files, images, renaming, native-session discovery and history replay.
- Supports questions, permissions, reasoning, plans and usage. Plans, tool activity and independent Diff events are different capabilities.
- Supports Sidechat, head forks and turn-boundary forks through the native `:fork` action. A turn fork keeps everything up to the end of the selected turn, including its background continuations. Available actions also depend on session state.
- Protocol 2.3 exposes read-only customization inventory. Partial visibility or upstream lack of support is not evidence of absent user configuration.
- Supports turn.steer and guarded native-history deletion.
- Bots and their Workers get Gian tools. Kimi's local server API cannot give one session its own MCP servers, so these conversations run on a separate per-session `kimi acp` lane that gives each conversation only its own Gian tool server. If the tools do not connect, the conversation fails to start instead of running without them. That lane has no rename, fork, Sidechat, history replay or skills, and a steered message is sent when Kimi's current reply ends. Conversations without Gian tools are unchanged.
- A message sent while Kimi finishes a background-notification turn waits for that turn and then runs as the same Gian turn. Interrupting it while it waits cancels it.

Workspace and permission boundaries remain in effect. File input does not authorize arbitrary paths.

## 3. Runtime architecture

```text
Gian Host
  -> reusable Kimi Proxy
      -> supervised kimi web --json process (loopback HTTP + WebSocket)
          -> native sessions and model service
      -> kimi acp process, only for conversations with Gian tools
```

The shared-scope Proxy supervises its own loopback server on a free port with a private, in-memory access token, uses REST requests and a WebSocket conversation feed, and maps durable native session identities. Rotating the token of your own `kimi web` does not affect it. Conversations with Gian tools run on the Proxy's own `kimi acp` child with the same HOME; their Gian tool credential stays in memory and is never written to Kimi's MCP configuration. Shared programs/connections do not authorize mixing Agent HOME directories.

The Runtime owns tool execution. Gian maps interrupt requests to native prompt cancellation and keeps ordinary session closure separate from explicit native-history deletion. A Runtime failure is surfaced with Kimi's own error text; sign-in and API-key failures are reported as sign-in required. Model retries and Kimi warnings appear as activity rows. The Agent's login terminal is for Workbench maintenance.

## 4. Installation and dependencies

Install Kimi Code from Agent Integrations. The current target is Kimi Proxy 0.5.4 with Runtime 2.8.1. Gian verifies the signed Catalog's exact Runtime archive, Proxy, digests, installation plan, extraction result and actual version before activation.

```text
<dataDir>/runtimes/kimi/<runtime-version>/<artifact-sha256>/kimi
```

A Kimi Code binary from PATH or the official installer can be chosen only if it is 2.7.1 or 2.8.1; older (2.6 and earlier) and newer releases are refused because their local server protocol differs. The Manifest compatibility list, Catalog target and local installed version are different facts.

Program installation does not reuse login credentials or require an account-populated Agent HOME. Configure HOME after installation.

## 5. First use

1. Install the Integration and wait for activation, resolving download, digest, extraction and version-check failures first.
2. Add a Kimi Agent. The default HOME is `~/.kimi-code` unless KIMI_CODE_HOME is configured; choose a new managed HOME for independent configuration.
3. Click Log in in that Agent's details to run the CLI login command with its selected HOME. Never send authentication keys as task messages.
4. Check readiness and create a session in an authorized workspace.
5. Try a small task and inspect plans, permissions and completion. Confirm actual Runtime support before using forks or Sidechat.

If restoration fails, preserve the native session and HOME. Clearing history and opening a new session must not be presented as successful restoration.

## 6. HOME and isolation

The Proxy sets KIMI_CODE_HOME to the Agent's HOME for the Runtime, the version check, customization inventory and quota. Without an Agent HOME it defaults to `~/.kimi-code`; a separate managed HOME lives at:

```text
<dataDir>/homes/kimi/<agentId>/
```

It holds CLI configuration, authentication, sessions, caches and logs. Choose a separate managed HOME for another account or history.

HOME is neither the program directory nor a project sandbox. Do not unpack Runtime archives into it or move it to rewrite existing session bindings. Gian does not automatically import or clear custom HOME directories; normal CLI upgrades may still update their data.

## 7. Reverse proxies and custom endpoints

Use the current Kimi Runtime's official Provider/model/endpoint configuration in the selected HOME. Do not copy Claude or Codex settings unchanged, or change the Gian Web/Host address to select a model service.

Check the CLI in that Agent's maintenance terminal before investigating server-API mapping. A plain-text response does not prove compatible tools, images, reasoning or usage semantics.

Use separate Agent HOME directories for different endpoints/accounts. Avoid machine-wide environment changes and never upload authentication, native history or complete HOME configuration to an Issue.

## 8. Operational notes

- Managed updates use the Catalog's complete combination, not an independent CLI auto-update channel.
- A starting CLI does not prove older history is restorable. Report restoration errors and preserve data.
- If another native client occupies a session, wait until it is idle. A stale-history conflict requires reviewing refreshed history before retrying; the Proxy does not retry automatically.
- Usage comes from structured Runtime events: each Gian turn reports the token use of its native Kimi turns. Kimi 2.7 has no running conversation total, and context occupancy is reported separately.
- Finish this Proxy type's active Turns and maintenance terminals before updating. Hiding a terminal does not stop it.

## 9. Troubleshooting

| Symptom | Check | Next step |
| --- | --- | --- |
| Target differs from a remembered CLI version | Catalog artifact and Manifest compatibility list | Use the certified target, not an arbitrary old/new version |
| No models or authentication failure | This Agent's KIMI_CODE_HOME | Configure it in its own maintenance terminal |
| Runtime version refused | The selected binary's `kimi --version` | Use the managed Runtime 2.8.1, or a Kimi Code 2.7.1 or 2.8.1 binary |
| Fork/Sidechat unavailable | Session state, whether the selected turn finished, and whether it is a conversation with Gian tools | Use available actions; do not fabricate a fork. Conversations with Gian tools have no fork, Sidechat or rename |
| A bot conversation fails to start | The error naming Kimi's reason for its Gian tool server | Retry; check sign-in and network for this Agent's HOME |
| Restoration times out or becomes invalid | Native session existence and retryability | Preserve history and follow recovery diagnostics |
| Interrupt or Runtime shutdown fails | Native prompt state and process exit | Preserve history and inspect the reported failure |
| File/image input rejected | Current capabilities and path authorization | Use supported, authorized inputs |
| Usage remains unchanged | Runtime version, events and query results | Report redacted versions and stages, not just one terminal line |
