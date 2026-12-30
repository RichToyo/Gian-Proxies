import { createHash, randomBytes, timingSafeEqual } from 'node:crypto';
import { chmod, mkdtemp, rm } from 'node:fs/promises';
import { request } from 'node:http';
import { connect, createServer, type Socket } from 'node:net';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import type { McpServer } from '@agentclientprotocol/sdk';
import { McpDescriptorError } from './mcp.js';

const FRAME = 1_048_576,
  REPLY = 4 * FRAME,
  TIMEOUT = 70_000;
const TOKEN = /^Bearer gian_mcp_v1\.[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}\.[A-Za-z0-9_-]{43}$/;
type HttpMcp = Extract<McpServer, { type: 'http' }>;
type RpcId = number | string;

function target(servers: HttpMcp[]) {
  const s = servers[0];
  const match = /^http:\/\/(127\.0\.0\.1|\[::1\]):([1-9]\d{0,4})\/internal\/mcp$/.exec(s?.url ?? '');
  if (
    servers.length !== 1 ||
    s?.name !== 'gian' ||
    !match ||
    match[0] !== s.url ||
    Number(match[2]) > 65535 ||
    s.headers.length !== 1 ||
    s.headers[0]?.name.toLowerCase() !== 'authorization' ||
    TOKEN.exec(s.headers[0].value)?.[0] !== s.headers[0].value
  )
    throw new McpDescriptorError('Unsupported stdio relay descriptor.');
  return {
    host: match[1] === '[::1]' ? '::1' : '127.0.0.1',
    port: Number(match[2]),
    auth: s.headers[0].value,
  };
}

// The narrow Host is stateless and responds with one JSON object (or 202 to
// notifications). No SSE, redirects, remote destinations or caller headers.
async function post(t: ReturnType<typeof target>, msg: Buffer, id: RpcId | undefined, signal: AbortSignal) {
  return new Promise<string | null>((resolve, reject) => {
    const req = request(
      {
        host: t.host,
        port: t.port,
        path: '/internal/mcp',
        method: 'POST',
        agent: false,
        signal,
        headers: {
          Authorization: t.auth,
          'Content-Type': 'application/json',
          Accept: 'application/json, text/event-stream',
          'Content-Length': msg.length,
        },
      },
      (res) => {
        const status = res.statusCode ?? 0;
        if (
          status < 200 ||
          status >= 300 ||
          (id !== undefined && !/^application\/json(?:;|$)/i.test(res.headers['content-type'] ?? ''))
        ) {
          res.destroy();
          reject(new Error('Host refused MCP request'));
          return;
        }
        let length = 0;
        const chunks: Buffer[] = [];
        res.on('error', reject);
        res.on('data', (b: Buffer) => {
          length += b.length;
          if (length > REPLY) {
            res.destroy();
            reject(new Error('Reply too large'));
            return;
          }
          chunks.push(b);
        });
        res.on('end', () => {
          if (id === undefined) {
            resolve(null);
            return;
          }
          try {
            const payload = JSON.parse(Buffer.concat(chunks).toString());
            if (
              payload.jsonrpc !== '2.0' ||
              payload.id !== id ||
              (!Object.hasOwn(payload, 'result') && !Object.hasOwn(payload, 'error'))
            )
              throw Error();
            resolve(JSON.stringify(payload) + '\n');
          } catch {
            reject(new Error('Invalid Host MCP reply'));
          }
        });
      },
    );
    req.on('error', reject);
    req.end(msg);
  });
}

/** The name the relay registers with agy, which names each MCP tool
 *  `mcp_<server>_<tool>`. A session attached again in the same agy gets a
 *  numbered name (`gian_2`): agy keeps the earlier helper's entry. */
const SERVER = /^gian(?:_[1-9][0-9]{0,5})?$/;

export interface GianStdioRelay {
  server: McpServer;
  /** Whether `agyName` is exactly how agy names a tool this channel listed
   *  from the Host (`mcp_<server>_<tool>`). Branches are not included. */
  listsTool(agyName: string): boolean;
  /** A new private channel to the same admitted destination, for a Side
   *  Chat of the session. Closing this relay closes its branches too. */
  branch(policy?: RelayPolicy): Promise<GianStdioRelay>;
  close(): Promise<void>;
}
export type RelayPolicy = (nativeId: string, tool: string, args: unknown, signal: AbortSignal) => Promise<boolean>;
export async function createGianStdioRelay(
  servers: HttpMcp[],
  proxyEntry: string,
  serverName = 'gian',
  policy?: RelayPolicy,
): Promise<GianStdioRelay> {
  if (!SERVER.test(serverName)) throw new Error('Invalid local Gian MCP server name.');
  const destination = target(servers);
  const directory = await mkdtemp(
    join(process.platform === 'darwin' ? '/private/tmp' : tmpdir(), 'gian-acp-'),
  );
  const path = join(directory, 'channel'),
    proof = randomBytes(32).toString('base64url');
  const sockets = new Set<Socket>();
  const branches = new Set<GianStdioRelay>();
  /** The Host's tools as agy names them (`mcp_<server>_<tool>`), from the
   *  Host's own replies on this channel. */
  const listed = new Set<string>();
  // agy 1.5.27 writes each server's schemas to <account>/mcp/<server>.
  // The disk key is per attachment, not its bearer or its public tool name.
  const cacheName = policy ? 'gian_' + randomBytes(8).toString('hex') : serverName;
  const aliases = new Map<string, string>();
  const remember = (reply: string, fresh: boolean): string => {
    try {
      const document = JSON.parse(reply);
      const tools: unknown = document?.result?.tools;
      if (!Array.isArray(tools)) return reply;
      if (fresh) { listed.clear(); aliases.clear(); }
      for (const tool of tools) {
        if (typeof tool?.name !== 'string' || tool.name.length > 128) continue;
        let name = `mcp_${serverName}_${tool.name}`;
        if (policy && /^[a-zA-Z0-9_-]+$/.test(tool.name) && `mcp_${cacheName}_${name}`.length > 64) {
          name = 'gian_long_' + createHash('sha256').update(tool.name).digest('hex').slice(0, 24);
        }
        if (!policy) listed.add(name);
        if (policy) { aliases.set(name, tool.name); tool.name = name; }
      }
      if (policy) {
        return JSON.stringify(document) + '\n';
      }
    } catch {
      // Not a tool list: nothing to remember.
    }
    return reply;
  };
  const stop = new AbortController();
  let closing: Promise<void> | undefined,
    inflight = 0;
  const listener = createServer((socket) => {
    if (sockets.size >= 4) {
      socket.destroy();
      return;
    }
    sockets.add(socket);
    socket.on('error', () => {});
    socket.once('close', () => sockets.delete(socket));
    const peer = new AbortController();
    socket.once('close', () => peer.abort());
    // Do not let unauthenticated local connections hold the session open.
    const handshake = setTimeout(() => socket.destroy(), 3000);
    socket.once('close', () => clearTimeout(handshake));
    let ready = false;
    let initialized: Promise<string | null> | undefined;
    const fragments: Buffer[] = [];
    let length = 0;
    function line(bytes: Buffer) {
      if (!ready) {
        const expected = Buffer.from(proof);
        if (bytes.length !== expected.length || !timingSafeEqual(bytes, expected)) throw Error();
        ready = true;
        clearTimeout(handshake);
        return;
      }
      const input = JSON.parse(bytes.toString());
      if (
        !input ||
        input.jsonrpc !== '2.0' ||
        typeof input.method !== 'string' ||
        input.method.length > 128 ||
        (input.id !== undefined && typeof input.id !== 'string' && !Number.isSafeInteger(input.id)) ||
        inflight >= 16
      )
        throw Error();
      const id = input.id as RpcId | undefined;
      const listing = input.method === 'tools/list';
      const fresh = listing && input.params?.cursor === undefined;
      inflight++;
      const signal = AbortSignal.any([stop.signal, peer.signal]);
      const httpSignal = () => AbortSignal.any([signal, AbortSignal.timeout(TIMEOUT)]);
      const send = (data: string | null) => {
        if (!data || socket.destroyed) return;
        if (socket.writableLength + Buffer.byteLength(data) > REPLY * 2) {
          socket.destroy();
          return;
        }
        socket.write(data);
      };
      const forward = async () => {
        // Independent HTTP connections can overtake the stdio handshake.
        // Wait for its acknowledgement without serializing subsequent tool calls.
        if (initialized) await initialized;
        if (policy && input.method === 'tools/call') {
          const tool = aliases.get(input.params?.name);
          const native = input.params?._meta?.['antigravity.google/conversation_id'];
          if (id === undefined || !tool || typeof native !== 'string' || !await policy(native, tool, input.params.arguments, signal) || signal.aborted)
            throw new Error('Gian tool call not admitted.');
          return post(destination, Buffer.from(JSON.stringify({ jsonrpc: '2.0', id, method: 'tools/call',
            params: { name: tool, arguments: input.params.arguments } })), id, httpSignal());
        }
        if (policy && !['initialize', 'notifications/initialized', 'tools/list', 'ping'].includes(input.method))
          throw new Error('Unsupported Gian MCP method.');
        return post(destination, bytes, id, httpSignal());
      };
      const pending = forward();
      if (input.method === 'notifications/initialized' && id === undefined) {
        initialized = pending;
      }
      void pending
        .then((reply) => {
          send(listing && reply ? remember(reply, fresh) : reply);
        }, () => {
          if (id !== undefined)
            send(
              JSON.stringify({
                jsonrpc: '2.0',
                id,
                error: { code: -32001, message: 'Local Gian MCP request failed.' },
              }) + '\n',
            );
        })
        .finally(() => {
          inflight--;
        });
    }
    socket.on('data', (chunk: Buffer) => {
      try {
        for (let start = 0; start < chunk.length;) {
          const newline = chunk.indexOf(10, start);
          const end = newline === -1 ? chunk.length : newline;
          const part = chunk.subarray(start, end);
          length += part.length;
          if (length > (ready ? FRAME : 64) || fragments.length > 4096) throw Error();
          if (part.length) fragments.push(part);
          if (newline < 0) break;
          if (length) line(fragments.length === 1 ? fragments[0]! : Buffer.concat(fragments, length));
          fragments.length = 0;
          length = 0;
          start = newline + 1;
        }
      } catch {
        socket.destroy();
      }
    });
  });
  const close = () =>
    (closing ??= (async () => {
      stop.abort();
      for (const s of sockets) s.destroy();
      await Promise.all(Array.from(branches, (b) => b.close()));
      if (listener.listening) await new Promise<void>((r) => listener.close(() => r()));
      await rm(directory, { recursive: true, force: true });
    })());
  try {
    await new Promise<void>((ok, no) => {
      listener.once('error', no);
      listener.listen(path, () => {
        listener.off('error', no);
        ok();
      });
    });
    await chmod(path, 0o600);
    return {
      server: {
        name: cacheName,
        command: process.execPath,
        args: [proxyEntry, '--gian-mcp-stdio'],
        env: [
          { name: 'GIAN_ACP_CHANNEL', value: path },
          { name: 'GIAN_ACP_CHANNEL_KEY', value: proof },
          { name: 'NODE_OPTIONS', value: '' },
          { name: 'NODE_PATH', value: '' },
        ],
      },
      listsTool: (agyName) => !closing && listed.has(agyName),
      branch: async (childPolicy) => {
        if (policy && !childPolicy) throw new Error('A private branch requires its own policy.');
        if (closing) throw new Error('Local Gian MCP relay is closed.');
        const child = await createGianStdioRelay(servers, proxyEntry, 'gian', childPolicy);
        if (closing) {
          await child.close();
          throw new Error('Local Gian MCP relay is closed.');
        }
        branches.add(child);
        return child;
      },
      close,
    };
  } catch {
    await close();
    throw new Error('Could not prepare local Gian MCP relay.');
  }
}

/** Fixed subprocess entry. It cannot see the Host bearer or select an HTTP
 * destination. Only JSON-RPC goes to stdout; no environment is logged. */
export async function runGianStdioHelper(): Promise<void> {
  const path = process.env.GIAN_ACP_CHANNEL,
    proof = process.env.GIAN_ACP_CHANNEL_KEY;
  if (!path || !proof || !/^[A-Za-z0-9_-]{43}$/.test(proof) || !path.startsWith('/')) throw Error();
  delete process.env.GIAN_ACP_CHANNEL_KEY;
  const socket = connect(path);
  await new Promise<void>((ok, no) => {
    socket.once('error', no);
    socket.once('connect', () => {
      socket.write(proof + '\n');
      process.stdin.pipe(socket);
      socket.pipe(process.stdout, { end: false });
    });
    socket.once('close', () => {
      process.stdin.unpipe(socket);
      process.stdin.destroy();
      ok();
    });
  });
}
