/**
 * Kimi sessions that carry Gian host services (gian.proxy `hostServices`).
 *
 * They run on the Proxy's `kimi acp` child, not on `kimi web`: only ACP lets
 * a client give one Kimi session its own MCP servers (see acp-connection.ts).
 * Each conversation is opened with exactly its own descriptor, so its
 * credential lives only in that session's MCP connection inside Kimi's
 * engine; other conversations on the same child never see it. The
 * descriptor is passed again whenever the session is reopened (Proxy or
 * child restart, Host re-attach), and nothing is written to the Agent home.
 *
 * Fail closed: a session is only handed to the Host after Kimi reports every
 * attached server `connected` with its tools (the ACP `/mcp` built-in, which
 * runs without the model and is not recorded in history). Otherwise the
 * native session is closed again and the create fails.
 *
 * ACP has no steer: input steered into a running turn is sent as the next
 * native prompt of the same Gian turn when Kimi's current reply ends.
 */

import { createHash } from 'node:crypto';
import { readFileSync, statSync } from 'node:fs';
import { extname } from 'node:path';
import { pathToFileURL } from 'node:url';

import { runBoundedCommand } from '@gian/proxy-protocol/node';

import { buildPromptInput, type OuterInputItem } from '../core/input.js';
import { kimiAuthRequiredMessage } from '../runtime/conversation-error.js';
import { kimiChildEnvironment } from '../runtime/home.js';
import { assertSupportedKimiVersion, parseKimiVersion } from '../runtime/versions.js';
import { KimiProtocolError } from '../transport/protocol.js';
import { AcpRpcError, KimiAcpConnection } from './acp-connection.js';
import { KimiAcpTurn, type GianTurnError } from './acp-turn.js';
import { hostServicesFingerprint, type AcpHttpMcpServer } from './host-services.js';

type Json = Record<string, unknown>;
type Notification = { method: string; params: Json };
type State = 'idle' | 'running' | 'waiting_interaction' | 'stale';
export interface AcpTurnConfig { model?: string; thinking?: string; approval_mode?: string }

export interface AcpLaneOptions {
  kimiBin: string;
  clientVersion: string;
  emit: (notification: Notification) => void;
  nextSequence: (sessionId: string) => number;
  resetSequence: (sessionId: string) => void;
  /** Exclusive attach across both lanes; throws when another session has it. */
  claimNative: (nativeSessionId: string, sessionId: string) => void;
  releaseNative: (nativeSessionId: string, sessionId: string) => void;
  /** How long `/mcp` may keep reporting a server as still connecting. */
  attachTimeoutMs?: number;
  /** How long an interrupt or a re-attach waits for Kimi to end a turn. */
  settleTimeoutMs?: number;
}

interface AcpSession {
  sessionId: string;
  nativeSessionId: string;
  cwd: string;
  streamId: string;
  servers: AcpHttpMcpServer[];
  fingerprint: string;
  /** Connection generation the native session is open in (0: not open). */
  openIn: number;
  state: State;
  turn: KimiAcpTurn | null;
  activeTurnId: string | null;
  /** Steered input waiting for the current native prompt to end. */
  steers: Json[][];
  /** The native prompt in flight, whether or not a turn still owns it. */
  prompting: Promise<unknown> | null;
  interruptTimer: NodeJS.Timeout | null;
  mode: string | null;
  model: string | null;
  thinking: string | null;
  createdAt: string;
  updatedAt: string;
}

const SETTLE_TIMEOUT_MS = 15_000;
const ATTACH_TIMEOUT_MS = 15_000;
const CLOSE_TIMEOUT_MS = 10_000;
const MAX_INLINE_IMAGE_BYTES = 8 * 1024 * 1024;
const IMAGE_TYPES: Record<string, string> = { '.png': 'image/png', '.jpg': 'image/jpeg', '.jpeg': 'image/jpeg', '.gif': 'image/gif', '.webp': 'image/webp' };
const APPROVAL_MODES: Record<string, string> = { manual: 'default', auto: 'auto', yolo: 'yolo' };
export const ACP_LANE_UNAVAILABLE = 'Not available in a Kimi conversation that uses Gian tools.';

function sha(value: unknown, length = 32): string {
  return createHash('sha256').update(JSON.stringify(value)).digest('hex').slice(0, length);
}
function nowIso(): string { return new Date().toISOString(); }
function object(value: unknown): Json | null {
  return value !== null && typeof value === 'object' && !Array.isArray(value) ? value as Json : null;
}
function delay(ms: number): Promise<void> {
  return new Promise(resolve => { setTimeout(resolve, ms).unref(); });
}

/** `/mcp` lines: `- <name> (<transport>): <status>, <n> tools[ — <error>]`. */
export function parseMcpStatus(text: string): Map<string, { status: string; tools: number; error: string | null }> {
  const servers = new Map<string, { status: string; tools: number; error: string | null }>();
  for (const line of text.split('\n')) {
    const match = /^- (\S+) \([a-z-]+\): ([a-z-]+), (\d+) tools?(?:\s+\S\s+(.*))?$/.exec(line.trim());
    if (match) servers.set(match[1]!, { status: match[2]!, tools: Number(match[3]), error: match[4]?.trim() || null });
  }
  return servers;
}

/** Gian input → ACP prompt blocks. Validated before anything is sent. Text
 *  stays text: Kimi's ACP server runs a leading `/word` as a command (for
 *  example `/compact`), which the Kimi local server API never does, so such
 *  text is sent with one leading space. */
export function acpPromptBlocks(input: OuterInputItem[]): Json[] {
  buildPromptInput(input);
  const blocks = input.map((item): Json => {
    if (item.type === 'text') return { type: 'text', text: item.text as string };
    const path = item.path as string;
    const name = typeof item.name === 'string' && item.name !== '' ? item.name : path.split('/').at(-1) ?? path;
    if (item.type === 'localImage') {
      const declared = typeof item.mime === 'string' ? item.mime : typeof item.mimeType === 'string' ? item.mimeType : '';
      const mimeType = declared.startsWith('image/') ? declared : IMAGE_TYPES[extname(path).toLowerCase()];
      if (mimeType !== undefined && statSync(path).size <= MAX_INLINE_IMAGE_BYTES) {
        return { type: 'image', mimeType, data: readFileSync(path).toString('base64') };
      }
    }
    if (item.type === 'localImage' || item.type === 'localFile') return { type: 'resource_link', uri: pathToFileURL(path).href, name };
    throw new KimiProtocolError('CAPABILITY_NOT_SUPPORTED', 'Skills cannot be activated in a Kimi conversation that uses Gian tools.');
  });
  const first = blocks[0];
  if (first?.type === 'text' && typeof first.text === 'string' && first.text.startsWith('/')) blocks[0] = { type: 'text', text: ` ${first.text}` };
  return blocks;
}

/** ACP error → gian domain error. */
export function acpDomainError(error: unknown, context: 'resume' | 'request' = 'request'): KimiProtocolError {
  if (error instanceof KimiProtocolError) return error;
  if (error instanceof AcpRpcError) {
    const data = object(error.data);
    const nativeCode = typeof data?.code === 'string' ? data.code : undefined;
    const details = { acpCode: error.code, ...(nativeCode !== undefined ? { nativeCode } : {}) };
    if (error.code === -32000) return new KimiProtocolError('RUNTIME_AUTH_REQUIRED', kimiAuthRequiredMessage(error.message), false, details);
    if (context === 'resume' && error.code === -32602 && /unknown sessionid/i.test(error.message)) {
      return new KimiProtocolError('NATIVE_SESSION_NOT_FOUND', 'The Kimi session does not exist.', false, details);
    }
    if (nativeCode === 'turn.agent_busy' || nativeCode === 'session.occupied') {
      return new KimiProtocolError('SESSION_BUSY', error.message, true, details);
    }
    if (nativeCode === 'session.stale') return new KimiProtocolError('SESSION_STALE', error.message, true, details);
    return new KimiProtocolError('RUNTIME_ERROR', error.message, true, details);
  }
  return new KimiProtocolError('RUNTIME_ERROR', error instanceof Error ? error.message : String(error), true);
}

export class KimiAcpLane {
  private readonly sessions = new Map<string, AcpSession>();
  private readonly byNative = new Map<string, string>();
  /** `/mcp` output being collected, per native session. */
  private readonly probes = new Map<string, string[]>();
  private connection: KimiAcpConnection | null = null;
  private connecting: Promise<KimiAcpConnection> | null = null;
  private generation = 0;
  private stopped = false;

  constructor(private readonly options: AcpLaneOptions) {}

  has(sessionId: string): boolean { return this.sessions.has(sessionId); }

  private get settleTimeoutMs(): number { return this.options.settleTimeoutMs ?? SETTLE_TIMEOUT_MS; }

  // ---- connection ----

  private async connect(): Promise<KimiAcpConnection> {
    if (this.stopped) throw new KimiProtocolError('SESSION_CLOSED', 'The proxy service is shutting down.');
    if (this.connection?.alive) return this.connection;
    this.connecting ??= this.startConnection().finally(() => { this.connecting = null; });
    return this.connecting;
  }

  private async startConnection(): Promise<KimiAcpConnection> {
    const versionCheck = await runBoundedCommand(this.options.kimiBin, ['--version'], { timeoutMs: 8_000, env: kimiChildEnvironment(process.env) });
    const version = parseKimiVersion(`${versionCheck.stdout}\n${versionCheck.stderr}`);
    if (!version) throw new KimiProtocolError('RUNTIME_UNAVAILABLE', 'Kimi Runtime did not report a version.', true);
    assertSupportedKimiVersion(version);
    const connection = await KimiAcpConnection.start({ kimiBin: this.options.kimiBin, clientVersion: this.options.clientVersion });
    if (this.stopped) { await connection.stop(); throw new KimiProtocolError('SESSION_CLOSED', 'The proxy service is shutting down.'); }
    const generation = ++this.generation;
    connection.onNotification((method, params) => { if (method === 'session/update') this.update(params); });
    connection.onRequest((id, method, params) => this.agentRequest(connection, id, method, params));
    connection.onExit(() => this.connectionExited(connection, generation));
    this.connection = connection;
    return connection;
  }

  private update(params: Json): void {
    const nativeId = typeof params.sessionId === 'string' ? params.sessionId : '';
    const update = object(params.update);
    if (update === null) return;
    const probe = this.probes.get(nativeId);
    if (probe !== undefined) {
      const block = object(update.content);
      if (update.sessionUpdate === 'agent_message_chunk' && block?.type === 'text' && typeof block.text === 'string') probe.push(block.text);
      return;
    }
    const session = this.sessionForNative(nativeId);
    if (session === undefined) return;
    if (update.sessionUpdate === 'current_mode_update' && typeof update.currentModeId === 'string') session.mode = update.currentModeId;
    else if (update.sessionUpdate === 'config_option_update') this.remember(session, { configOptions: update.configOptions, modes: { currentModeId: session.mode } });
    else if (session.turn !== null) {
      session.turn.update(update);
      this.reconcile(session);
    }
  }

  private agentRequest(connection: KimiAcpConnection, id: number | string, method: string, params: Json): void {
    if (method !== 'session/request_permission') {
      connection.respondError(id, -32601, `Method not supported: ${method}`);
      return;
    }
    const session = this.sessionForNative(typeof params.sessionId === 'string' ? params.sessionId : '');
    if (session?.turn && session.turn.requestPermission(id, params)) {
      this.reconcile(session);
      return;
    }
    // No Gian turn can show it: nobody may answer for the user.
    connection.respond(id, { outcome: { outcome: 'cancelled' } });
  }

  private connectionExited(connection: KimiAcpConnection, generation: number): void {
    if (this.connection === connection) this.connection = null;
    if (this.stopped) return;
    for (const session of this.sessions.values()) {
      if (session.openIn !== generation) continue;
      session.openIn = 0;
      session.prompting = null;
      const turn = session.turn;
      if (turn !== null) {
        this.finishTurn(session, turn, () => turn.fail({ domainCode: 'RUNTIME_ERROR',
          message: 'The Kimi ACP server exited while the turn was running.', retryable: true, details: {} }), 'stale');
      } else {
        this.setState(session, 'stale');
        this.emitSessionUpdated(session);
      }
      this.options.emit({ method: 'runtime.error', params: {
        eventId: `kimi-acp-down-${sha([session.sessionId, session.streamId, generation], 20)}`,
        sessionId: session.sessionId, streamId: session.streamId, sequence: this.options.nextSequence(session.sessionId),
        emittedAt: nowIso(),
        data: { domainCode: 'RUNTIME_ERROR', message: 'The Kimi ACP server exited; the session reopens with its Gian tools on the next request.', retryable: true, details: {} },
      } });
    }
  }

  private sessionForNative(nativeId: string): AcpSession | undefined {
    const sessionId = this.byNative.get(nativeId);
    return sessionId === undefined ? undefined : this.sessions.get(sessionId);
  }

  // ---- open / verify ----

  /** Open (create or resume) one native session with exactly `servers` and
   *  prove that Kimi attached them. */
  private async open(connection: KimiAcpConnection, cwd: string, servers: AcpHttpMcpServer[], nativeSessionId: string | null): Promise<{ nativeSessionId: string; result: Json }> {
    let result: Json;
    let nativeId: string;
    if (nativeSessionId !== null) {
      try { result = await connection.request('session/resume', { sessionId: nativeSessionId, cwd, mcpServers: servers }); }
      catch (error) { throw acpDomainError(error, 'resume'); }
      nativeId = nativeSessionId;
    } else {
      try { result = await connection.request('session/new', { cwd, mcpServers: servers }); }
      catch (error) { throw acpDomainError(error); }
      if (typeof result.sessionId !== 'string' || result.sessionId === '') throw new KimiProtocolError('RUNTIME_ERROR', 'Kimi ACP session/new returned no session id.', true);
      nativeId = result.sessionId;
    }
    try {
      await this.verifyAttached(connection, nativeId, servers);
    } catch (error) {
      await connection.request('session/close', { sessionId: nativeId }, CLOSE_TIMEOUT_MS).catch(() => undefined);
      if (nativeSessionId === null) await connection.request('session/delete', { sessionId: nativeId }, CLOSE_TIMEOUT_MS).catch(() => undefined);
      throw error;
    }
    return { nativeSessionId: nativeId, result };
  }

  private async mcpStatus(connection: KimiAcpConnection, nativeId: string): Promise<string> {
    const chunks: string[] = [];
    this.probes.set(nativeId, chunks);
    try {
      await connection.request('session/prompt', { sessionId: nativeId, prompt: [{ type: 'text', text: '/mcp' }] }, 15_000);
    } finally {
      this.probes.delete(nativeId);
    }
    return chunks.join('');
  }

  private async verifyAttached(connection: KimiAcpConnection, nativeId: string, servers: AcpHttpMcpServer[]): Promise<void> {
    const deadline = Date.now() + (this.options.attachTimeoutMs ?? ATTACH_TIMEOUT_MS);
    for (;;) {
      let report: string;
      try { report = await this.mcpStatus(connection, nativeId); } catch (error) { throw acpDomainError(error); }
      const statuses = parseMcpStatus(report);
      const problems = servers.flatMap(server => {
        const status = statuses.get(server.name);
        if (status?.status === 'connected' && status.tools > 0) return [];
        const pending = status === undefined || status.status === 'pending' || (status.status === 'connected' && status.tools === 0);
        const text = status === undefined ? 'was not reported' : `is ${status.status} with ${status.tools} tools${status.error ? ` (${status.error.slice(0, 200)})` : ''}`;
        return [{ name: server.name, pending, text }];
      });
      if (problems.length === 0) return;
      if (problems.some(problem => !problem.pending) || Date.now() >= deadline) {
        throw new KimiProtocolError('RUNTIME_ERROR',
          `Kimi could not attach the Gian tools: ${problems.map(problem => `${problem.name} ${problem.text}`).join('; ')}.`, true);
      }
      await delay(300);
    }
  }

  private remember(session: AcpSession, result: Json): void {
    const options = Array.isArray(result.configOptions) ? result.configOptions : [];
    const current = (id: string) => {
      const option = options.map(object).find(candidate => candidate?.id === id);
      return typeof option?.currentValue === 'string' ? option.currentValue : null;
    };
    session.model = current('model') ?? session.model;
    session.thinking = current('thinking') ?? session.thinking;
    const modes = object(result.modes);
    session.mode = typeof modes?.currentModeId === 'string' ? modes.currentModeId : current('mode') ?? session.mode;
  }

  /** Reopen a session whose native side is not open in the live child. */
  private async ensureOpen(session: AcpSession): Promise<KimiAcpConnection> {
    const connection = await this.connect();
    if (session.openIn === this.generation) return connection;
    const { result } = await this.open(connection, session.cwd, session.servers, session.nativeSessionId);
    session.openIn = this.generation;
    this.remember(session, result);
    return connection;
  }

  /** Close the native session in the child (its running prompt ends as
   *  cancelled); the next request reopens it. */
  private async closeNative(session: AcpSession): Promise<void> {
    const connection = this.connection;
    if (session.openIn !== 0 && session.openIn === this.generation && connection?.alive) {
      await connection.request('session/close', { sessionId: session.nativeSessionId }, CLOSE_TIMEOUT_MS).catch(() => undefined);
    }
    session.openIn = 0;
  }

  // ---- session lifecycle ----

  async createSession(params: { sessionId: string; cwd: string; nativeSessionId?: string; servers: AcpHttpMcpServer[] }): Promise<Json> {
    const fingerprint = hostServicesFingerprint(params.servers);
    const existing = this.sessions.get(params.sessionId);
    if (existing !== undefined) return this.rebind(existing, params, fingerprint);
    const connection = await this.connect();
    if (params.nativeSessionId !== undefined) this.options.claimNative(params.nativeSessionId, params.sessionId);
    let opened: { nativeSessionId: string; result: Json };
    try {
      opened = await this.open(connection, params.cwd, params.servers, params.nativeSessionId ?? null);
    } catch (error) {
      if (params.nativeSessionId !== undefined) this.options.releaseNative(params.nativeSessionId, params.sessionId);
      throw error;
    }
    if (params.nativeSessionId === undefined) {
      try { this.options.claimNative(opened.nativeSessionId, params.sessionId); }
      catch (error) { await connection.request('session/close', { sessionId: opened.nativeSessionId }, CLOSE_TIMEOUT_MS).catch(() => undefined); throw error; }
    }
    const now = nowIso();
    const session: AcpSession = {
      sessionId: params.sessionId, nativeSessionId: opened.nativeSessionId, cwd: params.cwd,
      streamId: `stream-${sha([params.sessionId, now, 'acp'])}`, servers: params.servers, fingerprint,
      openIn: this.generation, state: 'idle', turn: null, activeTurnId: null, steers: [], prompting: null, interruptTimer: null,
      mode: null, model: null, thinking: null, createdAt: now, updatedAt: now,
    };
    this.remember(session, opened.result);
    this.options.resetSequence(params.sessionId);
    this.sessions.set(params.sessionId, session);
    this.byNative.set(session.nativeSessionId, session.sessionId);
    return this.snapshot(session);
  }

  /** The Host re-attaches only after it stopped following the old stream:
   *  a turn that stream still owned is stopped natively, and nothing more is
   *  sent for it. The new stream starts at sequence 1. */
  private async rebind(session: AcpSession, params: { nativeSessionId?: string; servers: AcpHttpMcpServer[] }, fingerprint: string): Promise<Json> {
    if (params.nativeSessionId !== undefined && params.nativeSessionId !== session.nativeSessionId) {
      throw new KimiProtocolError('CONFLICT', 'Session id names a different native session.');
    }
    session.streamId = `stream-${sha([session.sessionId, nowIso(), 'acp', Math.random()])}`;
    this.options.resetSequence(session.sessionId);
    this.abandonTurn(session);
    const prompting = session.prompting;
    if (prompting !== null) {
      const settled = await Promise.race([prompting.then(() => true, () => true), delay(this.settleTimeoutMs).then(() => false)]);
      if (!settled) await this.closeNative(session);
    }
    // A live session keeps the MCP servers it was opened with: a new
    // descriptor (a new credential) replaces them only through a reopen.
    if (fingerprint !== session.fingerprint) await this.closeNative(session);
    session.servers = params.servers;
    session.fingerprint = fingerprint;
    try {
      await this.ensureOpen(session);
    } catch (error) {
      this.setState(session, 'stale');
      throw error;
    }
    this.setState(session, 'idle');
    return this.snapshot(session);
  }

  private requireStream(sessionId: string, streamId: string): AcpSession {
    const session = this.sessions.get(sessionId);
    if (session === undefined) throw new KimiProtocolError('SESSION_NOT_FOUND', `Session ${sessionId} is not attached.`);
    if (session.streamId !== streamId) throw new KimiProtocolError('SESSION_STALE', `Stream ${streamId} is no longer active.`);
    return session;
  }

  private snapshot(session: AcpSession): Json {
    return {
      id: session.sessionId, nativeSession: { id: session.nativeSessionId }, streamId: session.streamId,
      state: session.state, sessionConfig: {}, availableActions: this.availableActions(), createdAt: session.createdAt, updatedAt: session.updatedAt,
    };
  }

  describe(sessionId: string): Json {
    const session = this.sessions.get(sessionId);
    if (session === undefined) throw new KimiProtocolError('SESSION_NOT_FOUND', `Session ${sessionId} is not attached.`);
    return this.snapshot(session);
  }

  private availableActions(): Record<string, { enabled: boolean; reason: string }> {
    const gate = { enabled: false, reason: ACP_LANE_UNAVAILABLE };
    return { 'sidechat.create': { ...gate }, 'session.fork': { ...gate }, 'session.fork.atTurn': { ...gate } };
  }

  async closeSession(sessionId: string, streamId: string): Promise<void> {
    const session = this.requireStream(sessionId, streamId);
    if (session.turn !== null) throw new KimiProtocolError('SESSION_BUSY', 'Cannot close while a turn is active.');
    this.drop(session);
    await this.closeNative(session);
  }

  private drop(session: AcpSession): void {
    this.clearInterruptTimer(session);
    this.sessions.delete(session.sessionId);
    if (this.byNative.get(session.nativeSessionId) === session.sessionId) this.byNative.delete(session.nativeSessionId);
    this.options.releaseNative(session.nativeSessionId, session.sessionId);
  }

  // ---- turns ----

  async startTurn(params: { sessionId: string; streamId: string; turnId: string; input: OuterInputItem[]; config: AcpTurnConfig }): Promise<void> {
    const session = this.requireStream(params.sessionId, params.streamId);
    const blocks = acpPromptBlocks(params.input);
    if (session.turn !== null || session.prompting !== null) throw new KimiProtocolError('SESSION_BUSY', 'A turn is already active.');
    const connection = await this.ensureOpen(session);
    await this.applyConfig(connection, session, params.config);
    if (session.turn !== null || session.prompting !== null) throw new KimiProtocolError('SESSION_BUSY', 'A turn is already active.');
    if (session.streamId !== params.streamId) throw new KimiProtocolError('SESSION_STALE', `Stream ${params.streamId} is no longer active.`);
    const streamId = session.streamId;
    const turn = new KimiAcpTurn({
      sessionId: session.sessionId, nativeSessionId: session.nativeSessionId, streamId, turnId: params.turnId,
      sourceTurnId: `gian-${sha([session.nativeSessionId, streamId, params.turnId])}`,
      nextSequence: () => this.options.nextSequence(session.sessionId),
      emit: notification => { if (session.streamId === streamId && this.sessions.get(session.sessionId) === session) this.options.emit(notification); },
    });
    session.turn = turn;
    session.activeTurnId = params.turnId;
    session.steers = [];
    turn.started();
    this.setState(session, 'running');
    this.emitSessionUpdated(session);
    this.prompt(connection, session, turn, blocks);
  }

  /** One native prompt of `turn`; steered input continues the same turn. */
  private prompt(connection: KimiAcpConnection, session: AcpSession, turn: KimiAcpTurn, blocks: Json[]): void {
    const request = connection.request('session/prompt', { sessionId: session.nativeSessionId, prompt: blocks }, null);
    session.prompting = request;
    const settle = () => { if (session.prompting === request) session.prompting = null; };
    request.then(
      result => {
        settle();
        if (session.turn !== turn) return;
        const steered = session.steers.splice(0);
        if (result.stopReason === 'end_turn' && steered.length > 0 && session.interruptTimer === null && connection.alive) {
          turn.promptBoundary();
          this.prompt(connection, session, turn, steered.flat());
          return;
        }
        this.finishTurn(session, turn, () => turn.complete(result.stopReason));
      },
      error => {
        settle();
        const mapped = acpDomainError(error);
        const failure: GianTurnError = { domainCode: mapped.domainCode, message: mapped.message, retryable: mapped.retryable, details: mapped.details };
        this.finishTurn(session, turn, () => turn.fail(failure));
      },
    );
  }

  private async applyConfig(connection: KimiAcpConnection, session: AcpSession, config: AcpTurnConfig): Promise<void> {
    const apply = async (method: string, params: Json): Promise<Json> => {
      try { return await connection.request(method, { sessionId: session.nativeSessionId, ...params }, 15_000); }
      catch (error) {
        const mapped = acpDomainError(error);
        if (error instanceof AcpRpcError && error.code === -32602) throw new KimiProtocolError('CONFIG_VALUE_INVALID', mapped.message, false, mapped.details);
        throw mapped;
      }
    };
    if (config.model !== undefined && config.model !== session.model) {
      this.remember(session, { ...await apply('session/set_config_option', { configId: 'model', value: config.model }), modes: { currentModeId: session.mode } });
      session.model = config.model;
    }
    if (config.thinking !== undefined && config.thinking !== session.thinking) {
      this.remember(session, { ...await apply('session/set_config_option', { configId: 'thinking', value: config.thinking }), modes: { currentModeId: session.mode } });
      session.thinking = config.thinking;
    }
    if (config.approval_mode !== undefined) {
      const modeId = APPROVAL_MODES[config.approval_mode];
      if (modeId === undefined) throw new KimiProtocolError('CONFIG_VALUE_INVALID', `Unknown approval mode ${config.approval_mode}.`);
      if (modeId !== session.mode) { await apply('session/set_mode', { modeId }); session.mode = modeId; }
    }
  }

  private finishTurn(session: AcpSession, turn: KimiAcpTurn, settle: () => Array<number | string>, state: State = 'idle'): void {
    if (session.turn !== turn) return;
    const requests = settle();
    for (const id of requests) this.connection?.respond(id, { outcome: { outcome: 'cancelled' } });
    session.turn = null;
    session.activeTurnId = null;
    session.steers = [];
    this.clearInterruptTimer(session);
    this.setState(session, state);
    if (this.sessions.get(session.sessionId) === session) this.emitSessionUpdated(session);
  }

  async steerTurn(params: { sessionId: string; streamId: string; turnId: string; input: OuterInputItem[] }): Promise<void> {
    const session = this.requireStream(params.sessionId, params.streamId);
    const turn = session.turn;
    if (turn === null || session.activeTurnId !== params.turnId || turn.isFinished) {
      throw new KimiProtocolError('TURN_NOT_FOUND', 'No active turn to steer; steering applies to a running turn only.');
    }
    const blocks = acpPromptBlocks(params.input);
    if (session.interruptTimer !== null) throw new KimiProtocolError('CONFLICT', 'The turn is being interrupted.', true);
    session.steers.push(blocks);
  }

  async interruptTurn(params: { sessionId: string; streamId: string; turnId: string }): Promise<void> {
    const session = this.requireStream(params.sessionId, params.streamId);
    const turn = session.turn;
    if (turn === null || session.activeTurnId !== params.turnId) throw new KimiProtocolError('TURN_NOT_FOUND', `Turn ${params.turnId} is not active.`);
    const connection = this.connection;
    if (connection === null || !connection.alive) throw new KimiProtocolError('RUNTIME_ERROR', 'The Kimi ACP server is not running.', true);
    session.steers = [];
    for (const id of turn.cancelInteractions('cancelled')) connection.respond(id, { outcome: { outcome: 'cancelled' } });
    connection.notify('session/cancel', { sessionId: session.nativeSessionId });
    this.reconcile(session);
    if (session.interruptTimer !== null) return;
    session.interruptTimer = setTimeout(() => {
      session.interruptTimer = null;
      if (session.turn !== turn) return;
      this.finishTurn(session, turn, () => turn.fail({ domainCode: 'RUNTIME_ERROR', retryable: true, details: {},
        message: 'The interrupted turn did not end after the Kimi cancel request; the session reopens on the next request.' }), 'stale');
      // Closing the native session ends its prompt; the next request resumes it.
      void this.closeNative(session);
    }, this.settleTimeoutMs);
    session.interruptTimer.unref();
  }

  /** A Host re-attach: stop the abandoned turn without emitting anything. */
  private abandonTurn(session: AcpSession): void {
    const turn = session.turn;
    if (turn === null) return;
    session.turn = null;
    session.activeTurnId = null;
    session.steers = [];
    this.clearInterruptTimer(session);
    const connection = this.connection;
    for (const id of turn.cancelInteractions('cancelled')) connection?.respond(id, { outcome: { outcome: 'cancelled' } });
    connection?.notify('session/cancel', { sessionId: session.nativeSessionId });
  }

  async respondInteraction(params: { sessionId: string; streamId: string; turnId: string; interactionId: string; actionId: string }): Promise<void> {
    const session = this.requireStream(params.sessionId, params.streamId);
    const turn = session.turn;
    if (turn === null || session.activeTurnId !== params.turnId || !turn.hasInteraction(params.interactionId)) {
      throw new KimiProtocolError('INTERACTION_NOT_FOUND', `Interaction ${params.interactionId} is not pending.`);
    }
    const connection = this.connection;
    if (connection === null || !connection.alive) throw new KimiProtocolError('RUNTIME_ERROR', 'The Kimi ACP server is not running.', true);
    let answer: { requestId: number | string; optionId: string };
    try { answer = turn.beginResponse(params.interactionId, params.actionId); }
    catch (error) {
      if (error instanceof Error && error.message === 'unknown-action') {
        throw new KimiProtocolError('INTERACTION_ACTION_NOT_FOUND', `Action ${params.actionId} was not advertised.`);
      }
      throw new KimiProtocolError('INTERACTION_NOT_FOUND', `Interaction ${params.interactionId} is not pending.`);
    }
    connection.respond(answer.requestId, { outcome: { outcome: 'selected', optionId: answer.optionId } });
    turn.acknowledge(params.interactionId, params.actionId);
    this.reconcile(session);
  }

  // ---- state ----

  private reconcile(session: AcpSession): void {
    if (session.turn === null || session.state === 'stale') return;
    const next: State = session.turn.hasPendingInteractions() ? 'waiting_interaction' : 'running';
    if (next === session.state) return;
    this.setState(session, next);
    this.emitSessionUpdated(session);
  }

  private setState(session: AcpSession, state: State): void {
    session.state = state;
    session.updatedAt = nowIso();
  }

  private emitSessionUpdated(session: AcpSession): void {
    this.options.emit({ method: 'session.updated', params: {
      eventId: `evt-${sha([session.sessionId, session.streamId, 'session.updated', session.state, session.updatedAt], 16)}`,
      sessionId: session.sessionId, streamId: session.streamId, sequence: this.options.nextSequence(session.sessionId),
      emittedAt: nowIso(), data: { state: session.state, availableActions: this.availableActions(), updatedAt: session.updatedAt },
    } });
  }

  private clearInterruptTimer(session: AcpSession): void {
    if (session.interruptTimer !== null) clearTimeout(session.interruptTimer);
    session.interruptTimer = null;
  }

  async shutdown(): Promise<void> {
    this.stopped = true;
    for (const session of this.sessions.values()) this.clearInterruptTimer(session);
    const connection = this.connection ?? await this.connecting?.catch(() => null) ?? null;
    this.connection = null;
    await connection?.stop();
  }
}
