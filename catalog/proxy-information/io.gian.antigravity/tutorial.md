# Antigravity

## 1. What it does in Gian

The Antigravity Integration connects the ACP server built into Google's official Antigravity CLI (`agy acp`) to Gian: create and manage Antigravity sessions in Gian, send text tasks, and review tool activity and approval requests. Proxy 0.1.10 pairs with the managed agy CLI 1.5.29; the Proxy and upstream Runtime versions are independent. Sessions, the model list and quota use your own agy sign-in.

## 2. Capabilities and limitations

Supported: turns with text, files and (when agy accepts them) images, steering a running turn, native tool approvals (cards wait for their answer), diffs of completed edits, cancellation, context occupancy display, read-only quota, session close/resume, opening native conversations with their history, forking a conversation from its latest turn, Side Chat, and Gian tools for bots and their Workers. The bound CLI exposes only the Gemini and Claude models actually advertised by the account; Gian projects supported native variants into separate Model and Thinking controls and forwards the exact advertised native model ID. Mode is also native: `default` (ask before edits and commands), `accept-edits` (approve file edits in the workspace), `auto` (approve edits and safe commands, ask before irreversible actions) and `plan` (plan before executing), with conservative `default` as the default.

Permission options: three Agent options, also shown when you start a chat, set agy's own permission settings for a chat. Terminal sandbox (On or Off) runs agy's terminal commands in its sandbox. Tool permission is Ask (ask before every command and file change), Run sandboxed without asking (commands in the sandbox run without asking; a command that leaves the sandbox and every file change still ask; with the sandbox off every command asks) or Never ask (commands, file changes and tools run without asking, and commands are not kept in the sandbox). Files outside the project is Ask or Allow for reading files outside the chat's folder. Each option starts at "Use my agy settings", which passes nothing, so the value in your own agy settings applies. A chat keeps the values it started with; new chats use changed values, and no running chat is restarted. Bots and the Workers they start never ask, whatever these options say. agy's Strict tool permission is not offered (it also asks before reading files in the project); set it in agy and keep "Use my agy settings" if you want it.

Not supported: forking from an earlier turn (agy forks the whole conversation) and billing-token totals. Gian tools are offered only on agy builds Gian has qualified (the managed agy 1.5.29 is one). A conversation with Gian tools cannot be forked, because agy gives a fork the live tool connections of its source; its Side Chats keep a revocable branch and ask before forwarding Gian tool calls. Real Provider requests require separate acceptance; a successful installation does not prove a successful model request.

## 3. Runtime architecture

```text
Gian Host → Antigravity Proxy → agy acp processes → Gemini / Claude
```

The Proxy and `agy acp` speak ACP (Agent Client Protocol) over stdio. One Proxy serves one Agent/Runtime binding. agy reads its permission settings once when it starts, so the Proxy runs one agy for chats on your own agy settings, one for bots and their Workers, and one for each other combination of permission options in use; each stops when its last chat closes. On the managed agy 1.5.29 build, sessions run in isolated per-session workers with private MCP discovery. Confirmed `session/close` releases native session slots immediately, and when a process reaches its 32-session capacity, least-recently-used idle sessions hibernate cleanly via `session/close` and auto-resume on demand without interrupting running turns, replay, fork, or Side Chat parents. A fork or Side Chat runs in its parent's agy. All of them keep conversations in the same place, so history and resume work across them. The model list and quota run short `agy` commands with the same binary, so they always describe the account the sessions use. Closing a session in Gian detaches it and does not delete native history.

## 4. Installation and dependencies

Install the Antigravity Integration from Gian's official Catalog. Gian verifies and prepares the Proxy and its pinned Runtime: Google's official Antigravity CLI 1.5.29 binary, installed as `agy`. You can instead choose an existing `agy` 1.5.9 or later, such as `~/.local/bin/agy` from the official installer. A standalone `agy_acp_server.par` with its `localharness_external` sibling still works when selected, but keeps a login separate from the CLI. See the Antigravity CLI guide at https://antigravity.google/docs/cli/getting-started .

## 5. First use

1. Run `agy` once in Terminal and complete the Google sign-in it opens. Gian does not start a sign-in itself.
2. Install and prepare the Antigravity Integration in Gian; confirm the Proxy and Runtime verify successfully.
3. Choose Model, Thinking and Mode for the Agent and start with a small text task; unsupported pairs fail before prompting instead of being guessed or silently replaced.

This guide does not imply this machine has completed real model-request acceptance.

## 6. HOME and isolation

The agy CLI always uses the OS account's `~/.gemini` and the macOS Keychain sign-in; an Agent HOME chosen in Gian does not change where it reads settings or credentials, so every agy on the Mac account shares one sign-in. Keep `HOME` set to the OS account home. The Proxy never copies credentials. agy processes that Gian starts do not update themselves; your terminal `agy` keeps updating normally. For a chat with explicit permission options, agy reads a private copy of your agy settings with those values changed, kept in the Proxy's own data folder; your agy settings file is only read. agy runs in an empty folder of the Proxy's own, so only the chat's folder counts as the project.

## 7. Reverse proxies and custom endpoints

Use only officially supported authentication and endpoint configuration. The Proxy layer offers no custom endpoint setting; endpoint configuration cannot fix a Runtime version or protocol incompatibility. Native global MCP configuration can supplement Gian's per-session MCP descriptors, but that is not an isolation guarantee.

## 8. Operational notes

- Approval buttons return the exact option ID advertised for that request; rejecting is not an allow operation.
- Bots and their Workers run in an agy started with `--dangerously-skip-permissions`, so commands, file changes, files outside the project and Gian tool calls never raise an approval card there, Side Chats of a bot included. Your own chats use your agy settings or the options you chose.
- Before 0.1.7, agy ran with Gian's working directory (`/`), which it counts as part of the project, so it never asked before reading files outside the chat's folder. Now it asks when your agy settings say so; choose Allow under Files outside the project to read them without asking.
- When the Proxy runs `agy` to read the model list, agy itself rewrites its settings file: it sorts the keys and drops values equal to agy's defaults. Your values are kept; Gian does not write the file.
- A disconnected, cancelled or uncertain turn is never blindly replayed; inspect its state before continuing.
- Context occupancy is reported when available; monetary usage or billing-token totals are not synthesized.
- Legacy defaults containing a full native variant ID remain accepted when a separate Thinking value is omitted; conflicting explicit selections are rejected, not coerced.

## 9. Troubleshooting

- Sign-in required: run `agy` in Terminal and sign in, then retry; a successful version probe does not prove account readiness or a successful model turn.
- Catalog unavailable or timed out: check that the selected `agy` is executable and that `HOME` is the OS account home, then retry manually; do not clear stored Agent defaults or copy credentials as a workaround.
- Rejected Model/Thinking pair or stale catalog: refresh the current Proxy advertisement and review the retained explicit selection; do not replace it with a guessed native ID or a silent default.
- Runtime not detected or probe rejected: choose an `agy` 1.5.9 or later; a legacy server needs its harness sibling from the same archive; another ACP agent reporting the same version is not this Runtime.
- Runtime shown as unverified: your own `agy` updated past the verified 1.5.29; it still runs, or choose the managed Runtime.
- A bot cannot be created on this Agent, or has no Gian tools: the selected `agy` is not a build Gian qualified for Gian tools. Choose the managed Runtime.
- A chat fails with "This agy did not take the Antigravity options Gian set for the chat": the selected `agy` does not read the private settings Gian gave it. Set the options back to "Use my agy settings", or choose the managed Runtime.
- Permission options missing: they are offered for the `agy` CLI only, not for a legacy `agy_acp_server.par` or the fenced subscription-only evaluation.
- Fork or Side Chat unavailable: both need agy 1.5.23 or newer and an idle session, and Fork also needs a finished turn. A conversation with Gian tools cannot be forked; use a Side Chat instead.
- Approval no longer pending: reopen the current request; do not replay an option from an older turn.
- Interrupted or crashed turn: inspect native/session state before resending; cancellation or transport uncertainty does not authorize automatic resubmission.
- When reporting issues, include controlled error codes and the Proxy/Runtime versions — never tokens, account files or raw OAuth diagnostics.
