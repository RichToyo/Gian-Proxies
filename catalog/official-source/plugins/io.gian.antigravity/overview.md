# Antigravity

Antigravity Proxy 0.1.7 connects Gian to the ACP server built into Google's
official Antigravity CLI (`agy acp`). The managed Runtime is agy 1.5.24,
Google's release binary installed as `agy`. The Proxy version and the
Runtime version are independent.

Sessions, the model list and quota all run the same `agy` and use your own
agy sign-in: sign in once with `agy` in Terminal and Gian reuses it. Only
actually advertised Gemini models are exposed. Gian projects supported native
variants into separate Model and Thinking controls and forwards the exact
advertised native model ID. Mode is also native: the Proxy does not replace
it with a Host permission preset.

Three Agent options set agy's own permissions for new chats: Terminal
sandbox, Tool permission (Ask, Run sandboxed without asking or Never ask) and
Files outside the project. Each defaults to "Use my agy settings", which
passes nothing; an explicit choice runs the chat in an agy process started
with a private copy of your agy settings, and your agy settings file is never
written. Bots and their Workers run in an agy process that never asks.

Turns with text, files and (when the Runtime accepts them) images, native
tool approvals, steering, file-change diffs, cancellation, context occupancy,
session close/resume, and opening native conversations with their history
use the ACP connection, as do forking a conversation from its latest turn
and Side Chat. Bots and their Workers get Gian tools through a session-scoped
relay on qualified agy builds; a conversation with Gian tools cannot be
forked. Forking from an earlier turn and billing-token totals are not
advertised. Native global MCP configuration can supplement Gian's
per-session MCP descriptors; this is not an isolation guarantee.

Installable Proxy/Runtime URLs, digests and certificate
identity come from hosted qualification and the signed Catalog. App/Desktop
and authenticated model acceptance are separate.

The logo identifies Google's upstream product. The Proxy is maintained by
Gian, not Google. See the [Antigravity CLI guide](https://antigravity.google/docs/cli/getting-started).
