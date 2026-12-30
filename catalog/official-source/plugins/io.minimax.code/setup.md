# MiniMax Code

## 1. What it does in Gian

MiniMax Code runs coding conversations and PA bots in the selected workspace. The proxy sends text and returns reasoning, text, tool activity and approval requests.

## 2. Capabilities and limitations

The runtime supports Streamable HTTP MCP, session discovery, resuming earlier work and steering an active prompt. A side question uses the last settled reply, not a separate persistent conversation. File uploads and historical replay are not advertised.

## 3. Runtime architecture

One Go proxy supervises one direct `mcode acp` process per live session. The managed macOS arm64 runtime includes Node 24.24.0 and the matching ABI 137 SQLite binding. No bootstrap package is used.

## 4. Installation and dependencies

Choose a managed runtime when available or select an existing `mcode` executable from [MiniMax Code on npm](https://www.npmjs.com/package/@minimax-ai/code). For a local install, use Node 24 and `npm install -g @minimax-ai/code@0.9.4`. The optional native SQLite dependency must be installed and loadable.
