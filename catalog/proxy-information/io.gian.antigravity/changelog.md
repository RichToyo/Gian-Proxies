# Antigravity: Version history

Generated from the structured changelog, newest Proxy version first. Original publication and later repository distributions are recorded separately; missing historical details are not invented.

Release combination snapshot: Proxy **0.8.0**, Runtime **1.5.30**. These are distribution targets, not this machine's installed state.

## 0.8.0

First published: 2026-12-19T09:38:42Z (UTC).

- [RichToyo/Gian-Proxies distribution](https://github.com/RichToyo/Gian-Proxies/releases/tag/proxy-antigravity-v0.8.0): 2026-12-19T09:38:42Z.
- CLI: 1.5.30 (Manifest compatibility declaration, not local installation state).

### Changed

- Ship the standalone Go Antigravity Proxy binary (antigravity-proxy) paired with the pinned Antigravity CLI 1.5.30 managed Runtime archive. Retain model catalog discovery, thinking configuration, ACP tool relay, and quota inspection. Exact artifacts pass hosted qualification; real account, Provider and Desktop acceptance are not claimed. [Source 1](https://github.com/RichToyo/Gian-Proxies/releases/tag/proxy-antigravity-v0.8.0) [Source 2](https://github.com/RichToyo/Gian-Proxies/blob/proxy-antigravity-v0.8.0/packages/proxies/antigravity-proxy/README.md)

## 0.1.11

First published: 2026-12-12T18:19:41Z (UTC).

- [RichToyo/Gian-Proxies distribution](https://github.com/RichToyo/Gian-Proxies/releases/tag/proxy-antigravity-v0.1.11): 2026-12-12T18:19:41Z.
- CLI: 1.5.30 (Manifest compatibility declaration, not local installation state).

### Changed

- Upgrade the managed Antigravity CLI Runtime from agy 1.5.29 to official agy 1.5.30 with pinned archive bytes, isolated per-session workers, and private MCP discovery. Retain bounded session.create within the host timeout budget, clean orphan worker recovery without false CONFLICT errors, hardened catalog.resolve stale-cache fallback, advertised Gemini and Claude models and Thinking levels, the three permission options (Terminal sandbox, Tool permission, Files outside the project), never-ask bot lanes, Side Chat relay approval, and 32-session LRU idle hibernation. Use Proxy Protocol SDK 1.0.5. Exact artifacts pass hosted qualification; real account, Provider and Desktop acceptance are not claimed. [Source 1](https://github.com/RichToyo/Gian-Proxies/releases/tag/proxy-antigravity-v0.1.11) [Source 2](https://github.com/RichToyo/Gian-Proxies/blob/proxy-antigravity-v0.1.11/packages/proxies/antigravity-proxy/README.md)

## 0.1.10

First published: 2026-12-11T16:30:58Z (UTC).

- [RichToyo/Gian-Proxies distribution](https://github.com/RichToyo/Gian-Proxies/releases/tag/proxy-antigravity-v0.1.10): 2026-12-11T16:30:58Z.
- CLI: 1.5.29 (Manifest compatibility declaration, not local installation state).

### Changed

- Keep the managed Antigravity CLI Runtime pinned at agy 1.5.29 with pinned archive bytes, isolated per-session workers, and private MCP discovery. Bound session.create within the host timeout budget, clean up timed-out or aborted cold-start workers so they do not wedge subsequent requests, ignore volatile per-request MCP bearer credentials in session idempotency comparisons while rotating relay headers cleanly without false CONFLICT errors, and harden catalog.resolve against transient agy models network/TLS timeouts with stale-cache fallback and bounded concurrency. Retain advertised Gemini and Claude models and Thinking levels, the three permission options (Terminal sandbox, Tool permission, Files outside the project), never-ask bot lanes, Side Chat relay approval, and 32-session LRU idle hibernation. Use Proxy Protocol SDK 1.0.5. Exact artifacts pass hosted qualification; real account, Provider and Desktop acceptance are not claimed. [Source 1](https://github.com/RichToyo/Gian-Proxies/releases/tag/proxy-antigravity-v0.1.10) [Source 2](https://github.com/RichToyo/Gian-Proxies/blob/proxy-antigravity-v0.1.10/packages/proxies/antigravity-proxy/README.md)

## 0.1.9

First published: 2026-12-11T13:21:31Z (UTC).

- [RichToyo/Gian-Proxies distribution](https://github.com/RichToyo/Gian-Proxies/releases/tag/proxy-antigravity-v0.1.9): 2026-12-11T13:21:31Z.
- CLI: 1.5.29 (Manifest compatibility declaration, not local installation state).

### Changed

- Upgrade the managed Antigravity CLI Runtime from agy 1.5.28 to 1.5.29 with pinned archive bytes, isolated per-session workers, and private MCP discovery. Guard cold-started per-session workers against transient network/TLS timeouts returning incomplete configOptions with bounded hydration/retry and self-healing live config_option_update handling, and pass an absolute --gemini-dir path for isolated workers to eliminate path fallback warnings while preserving keyring OAuth sign-in, native history, and MCP isolation. Retain advertised Gemini and Claude models and Thinking levels, the three permission options (Terminal sandbox, Tool permission, Files outside the project), never-ask bot lanes, Side Chat relay approval, and 32-session LRU idle hibernation. Use Proxy Protocol SDK 1.0.5. Exact artifacts pass hosted qualification; real account, Provider and Desktop acceptance are not claimed. [Source 1](https://github.com/RichToyo/Gian-Proxies/releases/tag/proxy-antigravity-v0.1.9) [Source 2](https://github.com/RichToyo/Gian-Proxies/blob/proxy-antigravity-v0.1.9/packages/proxies/antigravity-proxy/README.md)

## 0.1.8

First published: 2026-12-11T02:43:30Z (UTC).

- [RichToyo/Gian-Proxies distribution](https://github.com/RichToyo/Gian-Proxies/releases/tag/proxy-antigravity-v0.1.8): 2026-12-11T02:43:30Z.
- CLI: 1.5.28 (Manifest compatibility declaration, not local installation state).

### Changed

- Upgrade the managed Antigravity CLI Runtime from agy 1.5.24 to 1.5.28 with pinned archive bytes, isolated per-session workers, and private MCP discovery. Expose the bound CLI's advertised Gemini and Claude models and Thinking levels while keeping Host credentials out of native HTTP MCP and requiring owner approval at the relay for Side Chat Gian tool calls. Fix the 32 native sessions leak by releasing native slots on confirmed ACP session/close and failed attach cleanup, and transparently hibernating least-recently-used idle sessions at capacity with on-demand session/resume without interrupting active turns, replay, fork, or Side Chat parents. Retain the three permission options (Terminal sandbox, Tool permission, Files outside the project) and never-ask bot lanes. Use Proxy Protocol SDK 1.0.5. Exact artifacts pass hosted qualification; real account, Provider and Desktop acceptance are not claimed. [Source 1](https://github.com/RichToyo/Gian-Proxies/releases/tag/proxy-antigravity-v0.1.8) [Source 2](https://github.com/RichToyo/Gian-Proxies/blob/proxy-antigravity-v0.1.8/packages/proxies/antigravity-proxy/README.md)

## 0.1.7

First published: 2026-12-08T06:17:22Z (UTC).

- [RichToyo/Gian-Proxies distribution](https://github.com/RichToyo/Gian-Proxies/releases/tag/proxy-antigravity-v0.1.7): 2026-12-08T06:17:22Z.
- CLI: 1.5.24 (Manifest compatibility declaration, not local installation state).

### Changed

- Add three Agent options for agy's own permissions: Terminal sandbox, Tool permission (Ask, Run sandboxed without asking or Never ask) and Files outside the project. Each starts at Use my agy settings, which passes nothing; an explicit choice runs the chat in an agy started with a private copy of the user's agy settings, and the user's agy settings file is never written. A chat keeps its options and no running chat restarts when they change. Bots and their Workers run in an agy that never asks for approval. agy now runs in a folder of the Proxy's own, so files outside the chat's folder follow the user's agy setting. Reopening a session after Gian closes it no longer reports a conflict. The managed Runtime stays agy 1.5.24. Use Proxy Protocol SDK 1.0.5. Exact artifacts pass hosted qualification; real account, Provider and Desktop acceptance are not claimed. [Source 1](https://github.com/RichToyo/Gian-Proxies/releases/tag/proxy-antigravity-v0.1.7) [Source 2](https://github.com/RichToyo/Gian-Proxies/blob/proxy-antigravity-v0.1.7/packages/proxies/antigravity-proxy/README.md)

## 0.1.5

First published: 2026-12-07T05:18:59Z (UTC).

- [RichToyo/Gian-Proxies distribution](https://github.com/RichToyo/Gian-Proxies/releases/tag/proxy-antigravity-v0.1.5): 2026-12-07T05:18:59Z.
- CLI: 1.5.24 (Manifest compatibility declaration, not local installation state).

### Changed

- Give bots and their Workers Gian tools on agy 1.5.24 through the Proxy's session-scoped relay, offered only on agy builds qualified with real sessions. A bot's or Worker's own Gian tool calls run without an approval card; every other request still asks. A conversation with Gian tools cannot be forked, because agy shares its live tool connections with forks; its Side Chats keep the tools. The managed Runtime stays agy 1.5.24. Use Proxy Protocol SDK 1.0.5. Exact artifacts pass hosted qualification; real account, Provider and Desktop acceptance are not claimed. [Source 1](https://github.com/RichToyo/Gian-Proxies/releases/tag/proxy-antigravity-v0.1.5) [Source 2](https://github.com/RichToyo/Gian-Proxies/blob/proxy-antigravity-v0.1.5/packages/proxies/antigravity-proxy/README.md)

## 0.1.4

First published: 2026-12-05T08:07:00Z (UTC).

- [RichToyo/Gian-Proxies distribution](https://github.com/RichToyo/Gian-Proxies/releases/tag/proxy-antigravity-v0.1.4): 2026-12-05T08:07:00Z.
- CLI: 1.5.24 (Manifest compatibility declaration, not local installation state).

### Changed

- Attach files, and images when agy accepts them; report the diff of every edit agy completes; open native agy conversations with their history; fork a conversation and open Side Chats with agy's ACP session/fork; close agy's own session when Gian closes one; and show clear quota labels without a 1970 reset for unused limits. Upgrade the managed Runtime from agy 1.5.22 to the official Antigravity CLI 1.5.24, repacked byte-for-byte as agy from Google's pinned release archive. Use Proxy Protocol SDK 1.0.5. A real-account Proxy run against agy 1.5.24 passed 30 checks; exact artifacts pass hosted qualification; Provider and Desktop acceptance are not claimed. [Source 1](https://github.com/RichToyo/Gian-Proxies/releases/tag/proxy-antigravity-v0.1.4) [Source 2](https://github.com/RichToyo/Gian-Proxies/blob/proxy-antigravity-v0.1.4/packages/proxies/antigravity-proxy/README.md)

## 0.1.3

First published: 2026-12-02T15:41:37Z (UTC).

- [RichToyo/Gian-Proxies distribution](https://github.com/RichToyo/Gian-Proxies/releases/tag/proxy-antigravity-v0.1.3): 2026-12-02T15:41:37Z.
- CLI: 1.5.22 (Manifest compatibility declaration, not local installation state).

### Changed

- Upgrade the managed Runtime from agy 1.5.20 to the official Antigravity CLI 1.5.22, repacked byte-for-byte as agy from Google's pinned release archive. Retain steering, non-expiring approvals, native agy modes, and Force recover. Use Proxy Protocol SDK 1.0.5. Exact artifacts pass hosted qualification; real account, Provider and Desktop acceptance are not claimed. [Source 1](https://github.com/RichToyo/Gian-Proxies/releases/tag/proxy-antigravity-v0.1.3) [Source 2](https://github.com/RichToyo/Gian-Proxies/blob/proxy-antigravity-v0.1.3/packages/proxies/antigravity-proxy/README.md)

## 0.1.2

First published: 2026-11-30T08:45:35Z (UTC).

- [RichToyo/Gian-Proxies distribution](https://github.com/RichToyo/Gian-Proxies/releases/tag/proxy-antigravity-v0.1.2): 2026-11-30T08:45:35Z.
- CLI: 1.5.20 (Manifest compatibility declaration, not local installation state).

### Changed

- Send a message into a running agy turn (steering): agy takes it at once and continues its work with it, and the turn ends once; a message sent while an approval card waits is refused until the card is answered. Approval cards wait for their answer with no expiry instead of being cancelled after two minutes, which failed the tool and ended the turn. Before the first turn the Mode control lists agy's own modes (Default, Accept edits, Auto, Plan) instead of generic ones agy rejected. Force recover of a live session takes it over on a new stream instead of refusing it, a closing session's events reach Gian before the close response, and file tool titles name the file from the workspace. Upgrade the managed Runtime from agy 1.5.16 to the official Antigravity CLI 1.5.20, repacked byte-for-byte as agy from Google's pinned release archive. Use Proxy Protocol SDK 1.0.5. Exact artifacts pass hosted qualification; real account, Provider and Desktop acceptance are not claimed. [Source 1](https://github.com/RichToyo/Gian-Proxies/releases/tag/proxy-antigravity-v0.1.2) [Source 2](https://github.com/RichToyo/Gian-Proxies/blob/proxy-antigravity-v0.1.2/packages/proxies/antigravity-proxy/README.md)

## 0.1.1

First published: 2026-11-24T07:59:26Z (UTC).

- [RichToyo/Gian-Proxies distribution](https://github.com/RichToyo/Gian-Proxies/releases/tag/proxy-antigravity-v0.1.1): 2026-11-24T07:59:26Z.
- CLI: 1.5.16 (Manifest compatibility declaration, not local installation state).

### Changed

- Upgrade the managed Runtime from agy 1.5.14 to the official Antigravity CLI 1.5.16, repacked byte-for-byte as agy from Google's pinned release archive. Upstream agy acp fixes keep a turn open until the background tasks and subagents it started finish, close in-progress tool calls on cancel, and finish history replay before answering session/load. Sessions, the model list and quota keep reusing the user's own agy sign-in, and Gian-launched agy processes never update themselves. No Proxy code change; use Proxy Protocol SDK 1.0.5 and the shared proxy-kit wire server. Exact artifacts pass hosted qualification; real account, Provider and Desktop acceptance are not claimed. [Source 1](https://github.com/RichToyo/Gian-Proxies/releases/tag/proxy-antigravity-v0.1.1) [Source 2](https://github.com/RichToyo/Gian-Proxies/blob/proxy-antigravity-v0.1.1/packages/proxies/antigravity-proxy/README.md)

## 0.1.0

First published: 2026-11-23T04:09:00Z (UTC).

- [RichToyo/Gian-Proxies distribution](https://github.com/RichToyo/Gian-Proxies/releases/tag/proxy-antigravity-v0.1.0): 2026-11-23T04:09:00Z.
- CLI: 1.5.14 (Manifest compatibility declaration, not local installation state).

### Changed

- Run sessions through the ACP server built into the agy CLI (agy acp, 1.5.9 or later) instead of the separate agy_acp_server.par, so sessions, the model list and quota reuse the user's own agy sign-in under any Agent HOME; a signed-out CLI reports sign-in required. Gian-launched agy processes never update themselves. Replace the managed ACP pair with the official Antigravity CLI 1.5.14, repacked byte-for-byte as agy from Google's pinned release archive. Use Proxy Protocol SDK 1.0.5 and the shared proxy-kit wire server. Exact artifacts pass hosted qualification; real account, Provider and Desktop acceptance are not claimed. [Source 1](https://github.com/RichToyo/Gian-Proxies/releases/tag/proxy-antigravity-v0.1.0) [Source 2](https://github.com/RichToyo/Gian-Proxies/blob/proxy-antigravity-v0.1.0/packages/proxies/antigravity-proxy/README.md)

## 0.0.9

First published: 2026-11-17T11:26:22Z (UTC).

- [RichToyo/Gian-Proxies distribution](https://github.com/RichToyo/Gian-Proxies/releases/tag/proxy-antigravity-v0.0.9): 2026-11-17T11:26:22Z.
- CLI: 1.5.0 (Manifest compatibility declaration, not local installation state).

### Changed

- Fix ACP 1.5.0 Thinking selection by exposing a consistent thinking option and mapping it back to the native thinking_level or thought_level setter. Reject conflicting aliases. Retain the published ACP 1.5.0 Runtime bytes and native approval modes. Owner-authorized direct publication: all tests, Runtime probes, archive self-tests and Desktop acceptance are NOT_RUN; source provenance and artifact digests remain checked. [Source 1](https://github.com/RichToyo/Gian-Proxies/releases/tag/proxy-antigravity-v0.0.9) [Source 2](https://github.com/RichToyo/Gian-Proxies/blob/proxy-antigravity-v0.0.9/packages/proxies/antigravity-proxy/README.md)

### Historical evidence limits

- All tests, Runtime probes and archive self-tests are NOT_RUN by Owner instruction.

## 0.0.8

First published: 2026-11-13T18:45:42Z (UTC).

- [RichToyo/Gian-Proxies distribution](https://github.com/RichToyo/Gian-Proxies/releases/tag/proxy-antigravity-v0.0.8): 2026-11-13T18:45:42Z.
- CLI: 1.5.0 (Manifest compatibility declaration, not local installation state).

### Changed

- Add opt-in, bounded cleanup diagnostics while preserving fail-closed process ownership. Retain read-only quota inspection for the separate official Antigravity CLI account. Upgrade the managed ACP Runtime to official registry 1.5.0 with pinned pair bytes; native ACP initialize shows agent identity unchanged and agentCapabilities deep-equal to the published 1.4.5 bytes. Use Proxy Protocol SDK 1.0.4. Exact artifacts pass hosted qualification; real account, Provider and Desktop acceptance are not claimed. [Source 1](https://github.com/RichToyo/Gian-Proxies/releases/tag/proxy-antigravity-v0.0.8) [Source 2](https://github.com/RichToyo/Gian-Proxies/blob/proxy-antigravity-v0.0.8/packages/proxies/antigravity-proxy/README.md)

## 0.0.7

First published: 2026-11-09T18:27:50Z (UTC).

- [RichToyo/Gian-Proxies distribution](https://github.com/RichToyo/Gian-Proxies/releases/tag/proxy-antigravity-v0.0.7): 2026-11-09T18:27:50Z.
- CLI: 1.4.5 (Manifest compatibility declaration, not local installation state).

### Changed

- Add opt-in, bounded cleanup diagnostics while preserving fail-closed process ownership. Retain read-only quota inspection for the separate official Antigravity CLI account. Upgrade the managed ACP Runtime to official registry 1.4.5 with pinned pair bytes; native ACP initialize shows agent identity unchanged and agentCapabilities deep-equal to the published 1.4.4 bytes. Use Proxy Protocol SDK 1.0.4. Exact artifacts pass hosted qualification; real account, Provider and Desktop acceptance are not claimed. [Source 1](https://github.com/RichToyo/Gian-Proxies/releases/tag/proxy-antigravity-v0.0.7) [Source 2](https://github.com/RichToyo/Gian-Proxies/blob/proxy-antigravity-v0.0.7/packages/proxies/antigravity-proxy/README.md)

## 0.0.6

First published: 2026-10-29T18:54:04Z (UTC).

- [RichToyo/Gian-Proxies distribution](https://github.com/RichToyo/Gian-Proxies/releases/tag/proxy-antigravity-v0.0.6): 2026-10-29T18:54:04Z.
- CLI: 1.4.4 (Manifest compatibility declaration, not local installation state).

### Changed

- Retain read-only quota inspection for the separate official Antigravity CLI account and normalize supported native quota groups. Upgrade the managed ACP Runtime to official registry 1.4.4 with pinned pair bytes; native ACP initialize shows agent identity unchanged and capabilities equal to 1.4.3 except one additive sessionCapabilities.additionalDirectories declaration, which this Proxy does not implement or advertise. Use Proxy Protocol SDK 1.0.4. Exact artifacts pass hosted qualification; real account, Provider and Desktop acceptance are not claimed. [Source 1](https://github.com/RichToyo/Gian-Proxies/releases/tag/proxy-antigravity-v0.0.6) [Source 2](https://github.com/RichToyo/Gian-Proxies/blob/proxy-antigravity-v0.0.6/packages/proxies/antigravity-proxy/README.md)

## 0.0.5

First published: 2026-10-27T13:44:12Z (UTC).

- [RichToyo/Gian-Proxies distribution](https://github.com/RichToyo/Gian-Proxies/releases/tag/proxy-antigravity-v0.0.5): 2026-10-27T13:44:12Z.
- CLI: 1.4.3 (Manifest compatibility declaration, not local installation state).

### Changed

- Add read-only quota inspection for the separate official Antigravity CLI account and normalize supported native quota groups. Preserve observed token usage and match managed staging inventories to their actual fingerprints. Use Proxy Protocol SDK 1.0.4 and retain ACP Runtime 1.4.3. Exact artifacts pass hosted qualification; real account, Provider and Desktop acceptance are not claimed. [Source 1](https://github.com/RichToyo/Gian-Proxies/releases/tag/proxy-antigravity-v0.0.5) [Source 2](https://github.com/RichToyo/Gian-Proxies/blob/proxy-antigravity-v0.0.5/packages/proxies/antigravity-proxy/README.md)

## 0.0.4

First published: 2026-10-25T04:45:35Z (UTC).

- [RichToyo/Gian-Proxies distribution](https://github.com/RichToyo/Gian-Proxies/releases/tag/proxy-antigravity-v0.0.4): 2026-10-25T04:45:35Z.
- CLI: 1.4.3 (Manifest compatibility declaration, not local installation state).

### Changed

- Update the upstream Antigravity ACP Runtime to 1.4.3, the current ACP registry version. The official dl.google.com ZIP passes strict production pair validation with pinned bytes; a bounded no-credential ACP initialize reports antigravity-acp 1.4.3 with a capability shape identical to 1.4.1 (raw old/new evidence retained). Exact artifacts pass hosted qualification; real Provider turns and App/Desktop acceptance are not claimed. [Source 1](https://github.com/RichToyo/Gian-Proxies/releases/tag/proxy-antigravity-v0.0.4) [Source 2](https://github.com/RichToyo/Gian-Proxies/blob/proxy-antigravity-v0.0.4/packages/proxies/antigravity-proxy/README.md)

## 0.0.3

First published: 2026-10-21T12:23:59Z (UTC).

- [RichToyo/Gian-Proxies distribution](https://github.com/RichToyo/Gian-Proxies/releases/tag/proxy-antigravity-v0.0.3): 2026-10-21T12:23:59Z.
- CLI: 1.4.1 (Manifest compatibility declaration, not local installation state).

### Changed

- Publish an English-only Antigravity Proxy from RichToyo. Retain the official ACP Runtime 1.4.1 and the existing wire protocol. Exact artifacts pass hosted qualification; real Provider turns and App/Desktop acceptance are not claimed. [Source 1](https://github.com/RichToyo/Gian-Proxies/releases/tag/proxy-antigravity-v0.0.3) [Source 2](https://github.com/RichToyo/Gian-Proxies/blob/proxy-antigravity-v0.0.3/packages/proxies/antigravity-proxy/README.md)

## 0.0.2

First published: 2026-10-20T01:01:11Z (UTC).

- [RichLogic/Gian-Proxies distribution](https://github.com/RichLogic/Gian-Proxies/releases/tag/proxy-antigravity-v0.0.2): 2026-10-20T01:01:11Z.
- CLI: 1.4.1 (Manifest compatibility declaration, not local installation state).

### Changed

- Update the upstream Antigravity ACP Runtime to 1.4.1 (the current ACP registry version; the official dl.google.com ZIP passes strict pair validation with pinned bytes). The ACP initialize contract is re-verified: core session/prompt/MCP/auth capabilities are unchanged; 1.4.1 newly advertises optional _meta.antigravity metadata (tier, systemPrompt.append) that is not adopted as a Gian capability. The wire protocol range is unchanged. Artifacts pass hosted qualification; real model turns were not run for this release. [Source 1](https://github.com/RichLogic/Gian-Proxies/releases/tag/proxy-antigravity-v0.0.2) [Source 2](https://github.com/RichLogic/Gian-Proxies/blob/proxy-antigravity-v0.0.2/packages/proxies/antigravity-proxy/README.md)

## 0.0.1

First published: 2026-10-18T11:46:36Z (UTC).

- [RichLogic/Gian-Proxies distribution](https://github.com/RichLogic/Gian-Proxies/releases/tag/proxy-antigravity-v0.0.1): 2026-10-18T11:46:36Z.
- CLI: 1.3.0 (Manifest compatibility declaration, not local installation state).

### Added

- Initial admission: connect Gian to Google's official Antigravity ACP Server 1.3.0 with text turns, native tool approvals, cancellation, context occupancy and detach/resume; Fork, Side Chat, native history replay, multimedia input and billing-token totals are out of scope. Artifacts pass hosted qualification; artifact qualification explicitly excludes real Provider-turn acceptance. [Source 1](https://github.com/RichLogic/Gian-Proxies/releases/tag/proxy-antigravity-v0.0.1) [Source 2](https://github.com/RichLogic/Gian-Proxies/blob/proxy-antigravity-v0.0.1/packages/proxies/antigravity-proxy/README.md)

## Withdrawn versions

None.
