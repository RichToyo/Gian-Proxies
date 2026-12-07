/**
 * The Proxy's own `kimi acp` child: Kimi Code's Agent Client Protocol server
 * (ACP 1, newline-delimited JSON-RPC 2.0 over stdio).
 *
 * Why ACP and not `kimi web`: per-session MCP servers exist in Kimi Code's
 * engine (agent-core `ISessionEphemeralMcpServers`, one MCP connection
 * manager per session), but only `kimi acp` lets a client pass them
 * (`session/new`, `session/load` and `session/resume` take `mcpServers`). The
 * local server API has no such field (kap-server `sessionCreateSchema`), and
 * its other MCP sources (`<KIMI_CODE_HOME>/mcp.json`, plugins, project
 * files) are shared by every session of a workspace.
 *
 * The child shares the Agent home with `kimi web`; Kimi's per-session locks
 * keep one engine per session. It must not outlive the Proxy: the same shell
 * watchdog as the server stops it when the Proxy is gone.
 */

import { spawn, type ChildProcess } from 'node:child_process';
import { EventEmitter } from 'node:events';
import { isAbsolute } from 'node:path';
import { createInterface } from 'node:readline';

import { kimiChildEnvironment } from '../runtime/home.js';
import { KIMI_SERVER_WATCHDOG } from '../runtime/orphan-servers.js';
import { KimiProtocolError } from '../transport/protocol.js';

type Json = Record<string, unknown>;

export const ACP_PROTOCOL_VERSION = 1;
const OUTPUT_TAIL = 2_000;
const DEFAULT_REQUEST_TIMEOUT_MS = 60_000;

/** A JSON-RPC error answered by the agent. */
export class AcpRpcError extends Error {
  constructor(readonly code: number, message: string, readonly data: unknown) {
    super(message);
    this.name = 'AcpRpcError';
  }
}

export interface AcpConnectionOptions {
  kimiBin: string;
  env?: NodeJS.ProcessEnv;
  clientVersion: string;
  initializeTimeoutMs?: number;
}

function object(value: unknown): Json | null {
  return value !== null && typeof value === 'object' && !Array.isArray(value) ? value as Json : null;
}

/** Stops the child if this Proxy process disappears without stopping it. */
function startWatchdog(pid: number | undefined): void {
  if (pid === undefined || process.platform === 'win32') return;
  try {
    const watchdog = spawn('/bin/sh', ['-c', KIMI_SERVER_WATCHDOG, 'gian-kimi-acp-watchdog', String(process.pid), String(pid)], {
      stdio: 'ignore', detached: true,
    });
    watchdog.on('error', () => undefined);
    watchdog.unref();
  } catch { /* best effort: the child also exits when its stdin closes */ }
}

export class KimiAcpConnection {
  private readonly events = new EventEmitter();
  private readonly pending = new Map<number, { resolve: (value: Json) => void; reject: (error: Error) => void; timer: NodeJS.Timeout | null }>();
  private nextId = 1;
  private exited = false;
  private stderrTail = '';
  private agentCapabilities: Json = {};
  readonly exit: Promise<{ code: number | null; signal: string | null }>;

  private constructor(private readonly child: ChildProcess) {
    this.exit = new Promise(resolve => child.once('exit', (code, signal) => resolve({ code, signal })));
    void this.exit.then(() => {
      this.exited = true;
      const error = new KimiProtocolError('RUNTIME_ERROR', `Kimi ACP server exited${this.stderrTail ? `: ${this.stderrTail.trim().slice(-400)}` : '.'}`, true);
      for (const entry of this.pending.values()) { if (entry.timer) clearTimeout(entry.timer); entry.reject(error); }
      this.pending.clear();
      this.events.emit('exit');
    });
    child.on('error', () => undefined);
    child.stdin?.on('error', () => undefined);
    child.stderr?.on('data', (chunk: Buffer) => { this.stderrTail = `${this.stderrTail}${chunk.toString('utf8')}`.slice(-OUTPUT_TAIL); });
    if (child.stdout) createInterface({ input: child.stdout, crlfDelay: Infinity }).on('line', line => this.receive(line));
  }

  /** Spawn `kimi acp` and complete the ACP handshake. Fails closed unless
   *  the agent accepts HTTP MCP servers and resumable sessions. */
  static async start(options: AcpConnectionOptions): Promise<KimiAcpConnection> {
    if (!isAbsolute(options.kimiBin)) throw new Error(`Kimi binary path must be absolute: ${options.kimiBin}`);
    const child = spawn(options.kimiBin, ['acp'], {
      env: kimiChildEnvironment(options.env ?? process.env),
      stdio: ['pipe', 'pipe', 'pipe'],
    });
    startWatchdog(child.pid);
    const connection = new KimiAcpConnection(child);
    try {
      const result = await connection.request('initialize', {
        protocolVersion: ACP_PROTOCOL_VERSION,
        clientCapabilities: { fs: { readTextFile: false, writeTextFile: false }, terminal: false },
        clientInfo: { name: 'gian-kimi-proxy', version: options.clientVersion },
      }, options.initializeTimeoutMs ?? 30_000);
      const capabilities = object(result.agentCapabilities) ?? {};
      const mcp = object(capabilities.mcpCapabilities);
      const sessionCapabilities = object(capabilities.sessionCapabilities);
      if (result.protocolVersion !== ACP_PROTOCOL_VERSION || mcp?.http !== true || object(sessionCapabilities?.resume) === null
        || object(sessionCapabilities?.close) === null) {
        throw new KimiProtocolError('CAPABILITY_NOT_SUPPORTED',
          'This Kimi Code build cannot attach Gian tools: its ACP server does not accept per-session HTTP MCP servers with resumable sessions.');
      }
      connection.agentCapabilities = capabilities;
      return connection;
    } catch (error) {
      await connection.stop();
      throw error;
    }
  }

  get capabilities(): Json { return this.agentCapabilities; }
  get alive(): boolean { return !this.exited; }
  get pid(): number | null { return this.child.pid ?? null; }

  onNotification(listener: (method: string, params: Json) => void): void { this.events.on('notification', listener); }
  onRequest(listener: (id: number | string, method: string, params: Json) => void): void { this.events.on('request', listener); }
  onExit(listener: () => void): void { this.events.on('exit', listener); }

  request(method: string, params: Json, timeoutMs: number | null = DEFAULT_REQUEST_TIMEOUT_MS): Promise<Json> {
    if (this.exited) return Promise.reject(new KimiProtocolError('RUNTIME_ERROR', 'Kimi ACP server is not running.', true));
    const id = this.nextId++;
    return new Promise<Json>((resolve, reject) => {
      const timer = timeoutMs === null ? null : setTimeout(() => {
        this.pending.delete(id);
        reject(new KimiProtocolError('RUNTIME_ERROR', `Kimi ACP ${method} timed out.`, true));
      }, timeoutMs);
      timer?.unref();
      this.pending.set(id, { resolve, reject, timer });
      this.write({ jsonrpc: '2.0', id, method, params });
    });
  }

  notify(method: string, params: Json): void {
    if (!this.exited) this.write({ jsonrpc: '2.0', method, params });
  }

  respond(id: number | string, result: Json): void {
    if (!this.exited) this.write({ jsonrpc: '2.0', id, result });
  }

  respondError(id: number | string, code: number, message: string): void {
    if (!this.exited) this.write({ jsonrpc: '2.0', id, error: { code, message } });
  }

  private write(message: Json): void {
    try { this.child.stdin?.write(`${JSON.stringify(message)}\n`); } catch { /* exit handling rejects pending requests */ }
  }

  private receive(line: string): void {
    let message: Json | null;
    try { message = object(JSON.parse(line)); } catch { return; }
    if (message === null || message.jsonrpc !== '2.0') return;
    const method = typeof message.method === 'string' ? message.method : null;
    const id = typeof message.id === 'number' || typeof message.id === 'string' ? message.id : null;
    if (method === null && typeof id === 'number') {
      const entry = this.pending.get(id);
      if (!entry) return;
      this.pending.delete(id);
      if (entry.timer) clearTimeout(entry.timer);
      const error = object(message.error);
      if (error) entry.reject(new AcpRpcError(typeof error.code === 'number' ? error.code : -32603, String(error.message ?? 'Kimi ACP error'), error.data));
      else entry.resolve(object(message.result) ?? {});
      return;
    }
    if (method === null) return;
    const params = object(message.params) ?? {};
    if (id !== null) {
      if (this.events.listenerCount('request') === 0) this.respondError(id, -32601, `Method not supported: ${method}`);
      else this.events.emit('request', id, method, params);
      return;
    }
    this.events.emit('notification', method, params);
  }

  async stop(): Promise<void> {
    if (this.exited) return;
    try { this.child.stdin?.end(); } catch { /* already closed */ }
    const graceful = await Promise.race([this.exit.then(() => true), new Promise<false>(resolve => setTimeout(() => resolve(false), 2_000))]);
    if (graceful) return;
    try { this.child.kill('SIGTERM'); } catch { /* gone */ }
    const terminated = await Promise.race([this.exit.then(() => true), new Promise<false>(resolve => setTimeout(() => resolve(false), 2_000))]);
    if (!terminated) { try { this.child.kill('SIGKILL'); } catch { /* gone */ } await this.exit; }
  }
}
