import { createHash, randomUUID } from 'node:crypto';
import { isAbsolute, resolve } from 'node:path';

import type { InitializeResponse, ListSessionsResponse, RequestPermissionRequest, SessionConfigOption } from '@agentclientprotocol/sdk';
import {
  OpaqueSidechatResumeStore, officialQuotaReadParamsSchema, proxyNotificationSchema, replayEventSchemaUnion,
  SIDECHAT_REJECTED_SESSION_METHODS, type SidechatResumePayload,
} from '@gian/proxy-protocol';
import { AntigravityCliQuota } from '../runtime/cli-quota.js';

import type {
  AntigravityService, ConfigValues, JsonRecord, ProjectionContext,
  ServiceEvent, ServiceSession,
} from '../contracts.js';
import {
  AGY_OPTION_IDS, agyLaunchProfile, agyPermissionOptions, agySettingsFromConfig, splitAgyConfig, type AgyLaunchProfile,
} from '../core/agy-options.js';
import {
  advertisedModeValues, coldModeOption, ConfigValidationError, defaultTargetThinking, hasUsableModelOption,
  isSupportedAgyModel, preferredThinking, resolveConfigValues, switchesLiveModel, toGianConfigOptions,
  validateConfigValues, withTargetThinking,
} from '../core/catalog.js';
import { completeTurnProjection, createProjectionContext, projectSessionUpdate } from '../core/events.js';
import { parseInputItems, toPromptBlocks, type PromptItem, type PromptSupport } from '../core/input.js';
import { buildNativeReplay, MAX_REPLAY_EVENTS, REPLAY_METHODS, type NativeReplay } from '../core/replay.js';
import { toolPaths, workspaceTitle } from '../core/paths.js';
import { redactRuntimeData, toAcpMcpServers } from '../core/mcp.js';
import { createGianStdioRelay, type GianStdioRelay, type RelayPolicy } from '../core/stdio-relay.js';
import { qualifiedAgyBuild, type QualifiedAgyBuild } from '../runtime/qualified-agy.js';
import { AGY_TOOL_NAME_META } from '../runtime/frames.js';
import {
  AntigravityCliModels,
  AntigravityCliModelsError,
  type AntigravityCliHelperIdentity,
  type AntigravityCliModelsFailure,
  type AntigravityCliModelOption,
  type AntigravityCliModelsOptions,
} from '../runtime/cli-models.js';
import { discoverAntigravityRuntimes, probeAntigravityRuntime } from '../runtime/discover.js';
import { planRuntimeInstallation } from '../runtime/install.js';
import { ProtocolError, RpcError, standardError, type WireRequest } from '../transport/protocol.js';

const PLUGIN_ID = 'io.gian.antigravity';
const MAX_LEDGER_ENTRIES = 10_000;
const MAX_QUEUED_NOTIFICATIONS = 4096;
/** Read-only sessionless queries that never emit notifications and must not
 *  hold the global notification barrier for active sessions. */
const READ_ONLY_GLOBAL_METHODS = new Set([
  'catalog.list',
  'catalog.resolve',
  'account.quota.read',
  'session.native.list',
]);
/** Successful non-empty CLI catalogs only. Failures are not cached. */
export const ANTIGRAVITY_COLD_CATALOG_TTL_MS = 30_000;
const CATALOG_CLOSED = 'Antigravity catalog is closed.';
const SERVICE_CLOSING = 'The Antigravity service is closing. No session or turn was admitted and the prompt was not sent.';
/** agy gives a fork its source's live MCP connections, so a fork of a
 *  conversation with Gian tools would act with that conversation's tools. */
const FORK_SHARES_TOOLS = 'Antigravity shares a conversation\'s Gian tools with its forks, so a conversation with Gian tools cannot be forked. Use a Side Chat instead.';
type Sink = (method: string, params: JsonRecord) => void;

interface AttachedSession {
  id: string;
  streamId: string;
  sequence: number;
  config: ConfigValues;
  createFingerprint: string;
  /** Same creation parameters with ephemeral `hostServices` Authorization headers
   *  normalized, so an orphaned never-used attachment can be taken over cleanly
   *  when Host revokes its timed-out bearer token and retries `session.create`. */
  credentialAgnosticFingerprint?: string;
  /** In-flight `session.create` promise, awaited by concurrent retries for the same id. */
  creating?: Promise<unknown>;
  record: ServiceSession | null;
  turns: Map<string, { fingerprint: string; outcome: Promise<{ accepted: true; turnId: string }> }>;
  responses: Map<string, string>;
  projection: ProjectionContext | null;
  admission: { turnId: string; events: ServiceEvent[] } | null;
  /** The Host re-created this session on a new stream (Force recover): it
   *  has dropped this stream, so nothing more is sent on it. */
  retired?: boolean;
  /** The Host has the close response and has detached the session. */
  hostClosed?: boolean;
  /** The Host admitted Gian tools (hostServices) to this attachment. */
  gianTools?: boolean;
  /** The private stdio channel agy reaches those tools through. */
  relay?: GianStdioRelay;
  /** The agy process this session runs in (permission options). */
  launch?: AgyLaunchProfile;
  /** This conversation as replay events: the history loaded at attach (or
   *  inherited by a fork), then every live turn. Serves `session.replay`
   *  and is what a fork copies. */
  log?: ReplayLog;
  /** The replay snapshot a paging Host is reading (cursor != null). */
  replayPage?: NativeReplay;
}

type SidechatAnchor = SidechatResumePayload['anchor'];

interface SidechatRecord {
  parentSessionId: string;
  resumeRefId: string;
  anchor: SidechatAnchor;
  createdAt: string;
  /** Set by create (parent + stream) or resume (parent + resumeRef). */
  fingerprint: string;
}

interface ReplayLog {
  streamId: string;
  events: NativeReplay['events'];
  /** Finished turns in order; the last one is where a head fork branches. */
  terminal: Array<{ turnId: string; sourceTurnId: string }>;
  truncated: boolean;
}

/** Live turn events kept in the log (a replay also accepts `turn.failed`). */
const LOGGED_METHODS: ReadonlySet<string> = new Set([...REPLAY_METHODS, 'turn.failed']);

interface PendingNotification {
  method: string;
  params: JsonRecord;
  waitsFor: Set<symbol>;
}

export interface AntigravityProtocolV2AdapterOptions {
  /** Local launcher configuration, never populated from Provider/Host frames.
   *  `qualifiedBuilds` replaces the shipped qualification list in tests. */
  stdioRelay?: { binaryPath: string; entry: string; qualifiedBuilds?: readonly QualifiedAgyBuild[] };
  cliModels?: AntigravityCliModelsOptions;
  cliQuota?: AntigravityCliModelsOptions;
  quotaReader?: Pick<AntigravityCliQuota, 'read' | 'stop'>;
  catalogTtlMs?: number;
  now?: () => number;
  /** Test sequencing after a warm helper recheck, before the closed-catalog recheck. */
  afterHelperCheck?: () => Promise<void> | void;
  /** Offer agy's permission options and pass each session's launch profile
   *  to the service (the `agy` CLI with a service per agy process). */
  permissionOptions?: boolean;
}

interface ColdCatalog {
  fetchedAt: number;
  helper: AntigravityCliHelperIdentity;
  native: SessionConfigOption[];
}

function canonical(value: unknown): unknown {
  if (Array.isArray(value)) return value.map(canonical);
  if (value && typeof value === 'object') {
    return Object.fromEntries(Object.entries(value).sort(([a], [b]) => a.localeCompare(b))
      .map(([key, item]) => [key, canonical(item)]));
  }
  return value;
}

function fingerprint(value: unknown): string {
  return createHash('sha256').update(JSON.stringify(canonical(value))).digest('hex');
}

function withoutRotatedHostServiceAuth(params: JsonRecord): unknown {
  if (!Array.isArray(params.hostServices)) return params;
  return {
    ...params,
    hostServices: params.hostServices.map((entry) => {
      if (!entry || typeof entry !== 'object' || Array.isArray(entry)) return entry;
      const item = entry as JsonRecord;
      const transport = item.transport;
      if (!transport || typeof transport !== 'object' || Array.isArray(transport)) return entry;
      const t = transport as JsonRecord;
      const headers = t.headers;
      if (!headers || typeof headers !== 'object' || Array.isArray(headers)) return entry;
      const normalizedHeaders: JsonRecord = {};
      for (const [key, value] of Object.entries(headers as JsonRecord)) {
        normalizedHeaders[key] = key.toLowerCase() === 'authorization' ? '[ROTATED_AUTH]' : value;
      }
      return { ...item, transport: { ...t, headers: normalizedHeaders } };
    }),
  };
}

function record(value: unknown): JsonRecord {
  return value && typeof value === 'object' && !Array.isArray(value) ? value as JsonRecord : {};
}

function text(value: unknown, name: string): string {
  if (typeof value !== 'string' || !value) throw new RpcError(-32602, `${name} is required.`);
  return value;
}

function stopReason(reason: string): string {
  switch (reason) {
    case 'end_turn': return 'completed';
    case 'cancelled': return 'cancelled';
    case 'max_tokens':
    case 'max_turn_requests': return 'limit_reached';
    case 'refusal': return 'refused';
    default: return 'other';
  }
}

/** The tool call as the Host sees it: without the tool name the transport
 *  keeps for the Proxy. */
function hostToolCall(call: RequestPermissionRequest['toolCall'], title: string): Record<string, unknown> {
  const { _meta: meta, ...rest } = call;
  if (!meta || !Object.hasOwn(meta, AGY_TOOL_NAME_META)) return { ...call, title };
  const { [AGY_TOOL_NAME_META]: _kept, ...others } = meta;
  return { ...rest, title, ...(Object.keys(others).length ? { _meta: others } : {}) };
}

export class AntigravityProtocolV2Adapter {
  private readonly stdioRelay: AntigravityProtocolV2AdapterOptions['stdioRelay'];
  /** agy without native HTTP MCP reaches Gian tools only through the stdio
   *  relay, and only when this exact build passed the relay qualification. */
  private async canRelay(): Promise<boolean> {
    const info = this.negotiated?.agentInfo;
    if (!this.stdioRelay || info?.name !== 'Antigravity ACP Server') return false;
    return await qualifiedAgyBuild(this.stdioRelay.binaryPath, info.version, this.stdioRelay.qualifiedBuilds) !== null;
  }
  // A bound agy must never receive a Host bearer, including when a newer
  // handshake advertises HTTP. The legacy standalone ACP server is separate.
  private nativeHttpAllowed(): boolean {
    return !this.cliModels.usesBoundAgy && this.negotiated?.agentInfo?.name !== 'Antigravity ACP Server'
      && this.negotiated?.agentCapabilities?.mcpCapabilities?.http === true;
  }

  private initialized = false;
  private protocolVersion = '2.2';
  private negotiated: InitializeResponse | null = null;
  /** Side Chat recovery data sealed into opaque resumeRefs (key stays local). */
  private readonly resumeStore = new OpaqueSidechatResumeStore();
  /** Live Side Chats by id. Their sessions are in `sessions` too. */
  private readonly sidechats = new Map<string, SidechatRecord>();
  /** Fork results by child session id, so a retried fork is not run twice. */
  private readonly forks = new Map<string, { fingerprint: string; result: unknown }>();
  private readonly sessions = new Map<string, AttachedSession>();
  private readonly interactions = new Map<string, { sessionId: string; turnId: string; options: Set<string> }>();
  private readonly barriers = new Map<string, Set<symbol>>();
  private readonly activeBarriers = new Set<symbol>();
  private readonly outboxes = new Map<string, PendingNotification[]>();
  private readonly nativePages = new Map<string, {
    cwd: string | undefined; remaining: ListSessionsResponse['sessions']; upstream: string | undefined;
  }>();
  private readonly cliModels: AntigravityCliModels;
  private readonly cliQuota: Pick<AntigravityCliQuota, 'read' | 'stop'>;
  private readonly catalogTtlMs: number;
  private readonly now: () => number;
  private readonly afterHelperCheck: () => Promise<void> | void;
  private readonly permissionOptions: boolean;
  private cold: ColdCatalog | null = null;
  /** The mode option the most recent live session reported. */
  private liveMode: SessionConfigOption | null = null;
  /** Gian tool channels registered per native session in this Proxy. agy
   *  keeps an earlier channel's entry when a session is attached again, so
   *  each later channel gets its own name and its tools a name of their own. */
  private readonly relayAttaches = new Map<string, number>();
  /** In-flight session.close per session, which a re-attach waits for. */
  private readonly closing = new Map<string, Promise<void>>();
  private coldInflight: Promise<SessionConfigOption[]> | null = null;
  private closePromise: Promise<void> | null = null;
  private catalogClosed = false;
  private fatalError: ProtocolError | null = null;

  constructor(
    private readonly service: AntigravityService,
    private readonly pluginVersion: string,
    private readonly sink: Sink,
    options: AntigravityProtocolV2AdapterOptions = {},
  ) {
    this.stdioRelay=options.stdioRelay;
    this.cliModels = new AntigravityCliModels(options.cliModels ?? {});
    this.cliQuota = options.quotaReader ?? new AntigravityCliQuota(options.cliQuota ?? options.cliModels ?? {});
    this.catalogTtlMs = requireCatalogTtl(options.catalogTtlMs);
    this.now = options.now ?? (() => Date.now());
    this.afterHelperCheck = options.afterHelperCheck ?? (() => undefined);
    this.permissionOptions = options.permissionOptions === true;
    service.setEventSink(event => this.consumeServiceEvent(event));
    service.setAutoAllow?.((sessionId, request) => this.relayToolCall(sessionId, request));
    service.setPinnedChecker?.((sessionId) => {
      for (const sidechat of this.sidechats.values()) {
        if (sidechat.parentSessionId === sessionId) return true;
      }
      return false;
    });
  }

  /**
   * The owner's choice for assistants (0.7.0): a bot's conversation and its
   * Workers run without approval prompts. agy has no such mode and asks
   * before every MCP tool call, so the Proxy answers allow once for one
   * request only: a call, in the session the Host admitted Gian tools to,
   * of a tool that session's own channel listed from the Host. Side Chats,
   * forks and every other request (commands, edits, other MCP servers)
   * still ask.
   */
  private scopedRelayPolicy(id: string, side: boolean, channel: () => GianStdioRelay | undefined): RelayPolicy {
    return async (native, tool, args, signal) => {
      const session = this.sessions.get(id);
      const turn = session?.projection;
      if (!session?.relay || session.relay !== channel() || !turn || session.retired || session.hostClosed || session.record?.nativeSessionId !== native
        || this.sidechats.has(id) !== side || signal.aborted) return false;
      if (side && await this.service.approveRelayCall?.(id, tool, args, signal) !== true) return false;
      return !signal.aborted && this.sessions.get(id) === session && session.projection === turn && !session.retired && !session.hostClosed;
    };
  }

  private relayName(nativeId: unknown): string {
    const earlier = typeof nativeId === 'string' ? this.relayAttaches.get(nativeId) ?? 0 : 0;
    return earlier ? `gian_${earlier + 1}` : 'gian';
  }

  private relayToolCall(sessionId: string, request: RequestPermissionRequest): boolean {
    const session = this.sessions.get(sessionId);
    if (!session?.gianTools || !session.relay || session.retired || this.sidechats.has(sessionId)) return false;
    // agy's own tool name (kept by the transport; the SDK drops it). For an
    // MCP tool agy 1.5.24 titles the request "Run <name>" with kind other; a
    // shell command's title is the command itself, with kind execute.
    const call = request.toolCall;
    const name = call._meta?.[AGY_TOOL_NAME_META];
    return typeof name === 'string' && call.title === `Run ${name}` && call.kind === 'other'
      && session.relay.listsTool(name);
  }

  private consumeServiceEvent(event: ServiceEvent): void {
    if (this.fatalError) return;
    try { this.onServiceEvent(event); }
    catch {
      this.fatalError = new ProtocolError('RUNTIME_ERROR', 'Antigravity produced an invalid or oversized event; the runtime is being retired.');
      this.emit('runtime.error', undefined, undefined, {
        domainCode: 'RUNTIME_ERROR', message: this.fatalError.message, retryable: false, details: {},
      });
      void this.close().catch(() => {
        this.emit('runtime.error', undefined, undefined, {
          domainCode: 'RUNTIME_ERROR', message: 'Antigravity runtime cleanup could not be confirmed.', retryable: false, details: {},
        });
      });
    }
  }

  /** A notification waits for every in-flight response in its own scope, not
   * for unrelated sessions. Cancellation/approval can overtake a prompt. */
  async dispatch(
    request: WireRequest,
    respond: (result: unknown, error?: unknown) => void,
  ): Promise<void> {
    const hasSessionScope = typeof request.params.sessionId === 'string';
    const scope = hasSessionScope ? (request.params.sessionId as string) : '';
    const holdBarrier = hasSessionScope || !READ_ONLY_GLOBAL_METHODS.has(request.method);
    const token = Symbol(request.id);
    let barriers: Set<symbol> | undefined;
    if (holdBarrier) {
      barriers = this.barriers.get(scope) ?? new Set<symbol>();
      barriers.add(token);
      this.barriers.set(scope, barriers);
      this.activeBarriers.add(token);
    }
    try {
      const result = await this.handle(request);
      if (this.fatalError && request.method !== 'shutdown' && request.method !== 'turn.start') throw this.fatalError;
      if (request.method === 'session.close') this.finishHostClose(scope, token);
      respond(result);
    } catch (error) {
      respond(undefined, error);
    } finally {
      if (barriers) {
        barriers.delete(token);
        this.activeBarriers.delete(token);
        if (barriers.size === 0) this.barriers.delete(scope);
        this.flushNotifications();
      }
    }
  }

  /** What a session emitted while closing (its stopped turn, its cancelled
   *  approval cards, its closed state) reaches the Host before the close
   *  response. After that response the Host has detached the session and
   *  treats any event of it as a protocol violation, so nothing more is sent. */
  private finishHostClose(sessionId: string, token: symbol): void {
    const barriers = this.barriers.get(sessionId);
    barriers?.delete(token);
    this.activeBarriers.delete(token);
    if (barriers && barriers.size === 0) this.barriers.delete(sessionId);
    this.flushNotifications();
    const session = this.sessions.get(sessionId);
    if (session) session.hostClosed = true;
    this.outboxes.delete(sessionId);
  }

  async handle(request: WireRequest): Promise<unknown> {
    const p = request.params;
    if (this.fatalError && request.method !== 'shutdown') throw this.fatalError;
    if (this.catalogClosed && request.method !== 'shutdown') {
      throw new ProtocolError('RUNTIME_UNAVAILABLE', SERVICE_CLOSING);
    }
    if (!this.initialized && request.method !== 'initialize' && request.method !== 'shutdown') {
      throw new ProtocolError('NOT_INITIALIZED', 'initialize must be the first request.');
    }
    if ((SIDECHAT_REJECTED_SESSION_METHODS as readonly string[]).includes(request.method)
      && typeof p.sessionId === 'string' && this.sidechats.has(p.sessionId)) {
      throw new ProtocolError('SESSION_NOT_FOUND', 'Session not found.');
    }
    switch (request.method) {
      case 'initialize': return this.initialize(p);
      case 'catalog.list': return this.listColdCatalog();
      case 'account.quota.read': {
        if (this.protocolVersion !== '2.3') throw new ProtocolError('CAPABILITY_NOT_SUPPORTED', 'account.quota.read requires gian.proxy/2.3.');
        const parsed = officialQuotaReadParamsSchema.safeParse(p);
        if (!parsed.success) throw new RpcError(-32602, 'Invalid quota parameters.');
        return this.cliQuota.read(parsed.data);
      }
      case 'catalog.resolve': return this.resolveCatalog(p);
      case 'session.create': return this.createSession(p);
      case 'session.get': return { session: this.snapshot(this.requireSession(text(p.sessionId, 'sessionId'))) };
      case 'turn.start': return this.startTurn(p);
      case 'turn.interrupt': {
        const session = this.requireStream(p);
        const turnId = text(p.turnId, 'turnId');
        await this.service.interruptTurn(session.id, turnId);
        return { accepted: true, turnId };
      }
      case 'turn.steer': return this.steerTurn(p);
      case 'interaction.respond': return this.respondInteraction(p);
      case 'session.close': {
        const session = this.requireStream(p);
        await session.relay?.close();
        const closing = this.service.closeSession(session.id);
        this.closing.set(session.id, closing);
        try {
          await closing;
        } finally {
          if (this.closing.get(session.id) === closing) this.closing.delete(session.id);
        }
        return { ok: true };
      }
      case 'session.native.list': return this.listNativeSessions(p);
      case 'session.replay': return this.replayPage(p);
      case 'session.fork': return this.forkSession(p);
      case 'sidechat.create': return this.createSidechat(p);
      case 'sidechat.resume': return this.resumeSidechat(p);
      case 'sidechat.close': return this.closeSidechat(p);
      case 'runtime.discover': return discoverAntigravityRuntimes();
      case 'runtime.probe': return probeAntigravityRuntime(text(p.path, 'path'));
      case 'runtime.install.plan': return planRuntimeInstallation(p as Parameters<typeof planRuntimeInstallation>[0]);
      case 'shutdown': return this.shutdown();
      default: throw new ProtocolError('CAPABILITY_NOT_SUPPORTED', `${request.method} is not supported.`);
    }
  }

  private async initialize(params: JsonRecord) {
    if (this.initialized) throw new ProtocolError('ALREADY_INITIALIZED', 'Proxy is already initialized.');
    const offered = record(params.protocol);
    const versions = Array.isArray(offered.versions) ? offered.versions : [];
    const version = versions.includes('2.3') ? '2.3' : versions.includes('2.2') ? '2.2' : null;
    if (offered.name !== 'gian.proxy' || !version) {
      throw new ProtocolError('INCOMPATIBLE_PROTOCOL', 'Antigravity requires gian.proxy 2.2 or 2.3.');
    }
    this.negotiated = await this.service.initialize();
    this.protocolVersion = version;
    this.initialized = true;
    return {
      protocol: { name: 'gian.proxy', version },
      plugin: { id: PLUGIN_ID, name: 'Antigravity', version: this.pluginVersion },
      process: { scope: 'shared' },
      capabilities: {
        'catalog.resolve': 1, 'catalog.modeSemantics': 1,
        interaction: 1, 'event.reasoning': 1, 'event.plan': 1, 'event.diff': 1, 'event.usage': 1, 'turn.steer': 1,
        'runtime.discover': 1, 'runtime.probe': 1, 'runtime.install.plan': 1,
        ...(version === '2.3' ? { 'account.quota.read': 1 } : {}),
        ...(this.nativeHttpAllowed() || await this.canRelay() ? { 'integration.mcp.streamableHttp': 1 } : {}),
        ...(this.negotiated.agentCapabilities?.sessionCapabilities?.list ? { 'session.native.list': 1 } : {}),
        ...(this.negotiated.agentCapabilities?.loadSession === true ? { 'session.replay': 1 } : {}),
        ...(this.forkSupported() ? { 'session.fork': 1, sidechat: 1 } : {}),
        // Every ACP agent takes local file links; images only when agy says so.
        'input.localFile': 1,
        ...(this.promptSupport().image ? { 'input.localImage': 1 } : {}),
      },
    };
  }

  /**
   * One page of the history replayed when this attach loaded a native
   * session. Paging reads the snapshot taken at the first (cursor null)
   * page; a session attached without replay has an empty history.
   */
  private replayPage(params: JsonRecord) {
    const session = this.requireStream(params);
    const cursor = params.cursor === null || params.cursor === undefined ? null : text(params.cursor, 'cursor');
    const limit = typeof params.limit === 'number' && Number.isSafeInteger(params.limit) && params.limit > 0
      ? Math.min(params.limit, 500) : 100;
    const log = session.log ?? emptyLog(session.streamId);
    const latest: NativeReplay = { streamId: log.streamId, events: [...log.events], truncated: log.truncated };
    const snapshot = cursor === null ? latest : session.replayPage;
    if (!snapshot) throw new RpcError(-32602, 'Replay cursor has no active snapshot.');
    if (cursor === null) session.replayPage = snapshot;
    const offset = cursor === null ? 0 : /^(0|[1-9]\d*)$/.test(cursor) ? Number(cursor) : Number.NaN;
    if (!Number.isSafeInteger(offset) || offset < 0 || offset > snapshot.events.length) {
      throw new RpcError(-32602, 'Invalid replay cursor.');
    }
    const end = Math.min(offset + limit, snapshot.events.length);
    const nextCursor = end < snapshot.events.length ? String(end) : null;
    if (nextCursor === null) delete session.replayPage;
    return { replayStreamId: snapshot.streamId, events: snapshot.events.slice(offset, end), nextCursor };
  }

  /**
   * `sidechat.create`: a private branch of an idle parent, made with agy's
   * fork of the whole conversation. Its anchor is the parent's latest
   * finished turn (or `empty` for a conversation with no history). The
   * native session id is sealed into the opaque resumeRef.
   */
  private async createSidechat(params: JsonRecord) {
    if (!this.forkSupported()) throw new ProtocolError('CAPABILITY_NOT_SUPPORTED', 'Side Chat needs a runtime that can fork.');
    const parentSessionId = text(params.parentSessionId, 'parentSessionId');
    const parentStreamId = text(params.parentStreamId, 'parentStreamId');
    const sidechatId = text(params.sidechatId, 'sidechatId');
    const signature = fingerprint({ parentSessionId, parentStreamId });
    const existing = this.sidechats.get(sidechatId);
    if (existing) {
      if (existing.fingerprint !== signature) throw new ProtocolError('CONFLICT', 'sidechatId was reused with a different parent.');
      return { sidechat: this.serializeSidechat(this.requireSession(sidechatId), existing) };
    }
    if (this.sessions.has(sidechatId)) throw new ProtocolError('CONFLICT', 'sidechatId already belongs to a session.');
    if (this.sidechats.has(parentSessionId)) throw new ProtocolError('SESSION_NOT_FOUND', 'Session not found.');
    const parent = this.requireStream({ sessionId: parentSessionId, streamId: parentStreamId });
    const parentRecord = parent.record ?? this.service.getSession(parent.id);
    if (parent.projection || parent.admission || parentRecord.state !== 'idle') {
      throw new ProtocolError('SESSION_BUSY', 'Side Chat requires an idle parent session.');
    }
    const boundary = parent.log?.terminal.at(-1);
    let anchor: SidechatAnchor;
    if (boundary) anchor = { type: 'turn', turnId: boundary.turnId, sourceTurnId: boundary.sourceTurnId };
    else if ((parent.log?.events.length ?? 0) === 0) anchor = { type: 'empty' };
    else throw new ProtocolError('FORK_BOUNDARY_UNAVAILABLE', 'No finished turn to anchor the Side Chat.');
    const child = this.newAttached(sidechatId, { ...parent.config }, signature);
    if (parent.launch) child.launch = parent.launch;
    if (parent.relay && this.negotiated?.agentCapabilities?.mcpCapabilities?.http) {
      child.relay = await parent.relay.branch(this.scopedRelayPolicy(sidechatId, true, () => child.relay));
    }
    const createdAt = new Date().toISOString();
    this.sessions.set(sidechatId, child);
    try {
      // On 1.5.27 the worker needs its own revocable branch. On older
      // qualified builds agy's fork shares the parent's connections: the Side
      // Chat keeps the parent's Gian tools (and only those) without a
      // channel of its own; they end when the parent's channel closes.
      // agy forks only within one process: the Side Chat runs in the
      // parent's, with the parent's permission options.
      child.record = await this.service.createSession({
        sessionId: sidechatId, cwd: parentRecord.cwd, mcpServers: child.relay ? [child.relay.server] : [], forkFromNativeSessionId: parentRecord.nativeSessionId,
        ...(parent.launch ? { launch: parent.launch } : {}),
      });
    } catch (error) {
      await child.relay?.close();
      this.sessions.delete(sidechatId);
      this.outboxes.delete(sidechatId);
      throw error;
    }
    const catalog = this.catalog(child.record.configOptions);
    const resumeRef = this.resumeStore.seal({
      sidechatId, parentSessionId, nativeSessionId: child.record.nativeSessionId, anchor,
      sessionConfig: child.config, turnConfigOptions: catalog.configOptions as SidechatResumePayload['turnConfigOptions'],
      turnConfigRevision: catalog.catalogRevision, createdAt,
    });
    const sidechat: SidechatRecord = { parentSessionId, resumeRefId: resumeRef.id, anchor, createdAt, fingerprint: signature };
    this.sidechats.set(sidechatId, sidechat);
    return { sidechat: this.serializeSidechat(child, sidechat) };
  }

  /** `sidechat.resume`: reattach the sealed native session by resume. */
  private async resumeSidechat(params: JsonRecord) {
    if (!this.forkSupported()) throw new ProtocolError('CAPABILITY_NOT_SUPPORTED', 'Side Chat needs a runtime that can fork.');
    const sidechatId = text(params.sidechatId, 'sidechatId');
    const parentSessionId = text(params.parentSessionId, 'parentSessionId');
    const resumeRefId = text(record(params.resumeRef).id, 'resumeRef.id');
    if (this.resumeStore.closed(resumeRefId)) throw new ProtocolError('SIDECHAT_UNAVAILABLE', 'Side Chat was already closed.');
    const payload = this.resumeStore.open(resumeRefId);
    if (!payload) throw new ProtocolError('SIDECHAT_UNAVAILABLE', 'Side Chat resume reference is unavailable.');
    if (payload.sidechatId !== sidechatId || payload.parentSessionId !== parentSessionId) {
      throw new ProtocolError('CONFLICT', 'Side Chat resume identity does not match.');
    }
    const signature = fingerprint({ parentSessionId, resumeRefId });
    const existing = this.sidechats.get(sidechatId);
    if (existing) {
      if (existing.resumeRefId !== resumeRefId) throw new ProtocolError('CONFLICT', 'Side Chat is attached with another resume reference.');
      return { sidechat: this.serializeSidechat(this.requireSession(sidechatId), existing) };
    }
    if (this.sessions.has(sidechatId)) throw new ProtocolError('CONFLICT', 'sidechatId already belongs to a session.');
    if (this.sidechats.has(parentSessionId)) throw new ProtocolError('SESSION_NOT_FOUND', 'Session not found.');
    const parent = this.requireSession(parentSessionId);
    const parentRecord = parent.record ?? this.service.getSession(parent.id);
    const child = this.newAttached(sidechatId, { ...payload.sessionConfig } as ConfigValues, signature);
    // agy links a resumed fork to its live parent's MCP connections only
    // when the fork names servers of its own, so the Side Chat gets a branch
    // of the parent's channel (it may then see the parent's tools twice,
    // both on the parent's admitted endpoint). No parent channel, no tools.
    const relay = await parent.relay?.branch(this.negotiated?.agentCapabilities?.mcpCapabilities?.http
      ? this.scopedRelayPolicy(sidechatId, true, () => child.relay) : undefined);
    if (relay) child.relay = relay;
    if (parent.launch) child.launch = parent.launch;
    this.sessions.set(sidechatId, child);
    try {
      child.record = await this.service.createSession({
        sessionId: sidechatId, cwd: parentRecord.cwd, mcpServers: relay ? [relay.server] : [],
        nativeSessionId: payload.nativeSessionId, resumeMode: 'resume',
        ...(parent.launch ? { launch: parent.launch } : {}),
      });
    } catch (error) {
      await relay?.close();
      this.sessions.delete(sidechatId);
      this.outboxes.delete(sidechatId);
      throw error;
    }
    const sidechat: SidechatRecord = {
      parentSessionId, resumeRefId, anchor: payload.anchor, createdAt: payload.createdAt, fingerprint: signature,
    };
    this.sidechats.set(sidechatId, sidechat);
    return { sidechat: this.serializeSidechat(child, sidechat) };
  }

  /**
   * `sidechat.close`: detach the Side Chat (which also asks agy to close its
   * native session) and remember the closed resumeRef. agy keeps the
   * native history on disk, so provider data is not reported as deleted.
   */
  private async closeSidechat(params: JsonRecord) {
    const sidechatId = text(params.sidechatId, 'sidechatId');
    const resumeRefId = text(record(params.resumeRef).id, 'resumeRef.id');
    const streamId = params.streamId === undefined ? null : text(params.streamId, 'streamId');
    const closed = this.resumeStore.closed(resumeRefId);
    if (closed) {
      return { ok: true as const, sidechatId, providerDataDeleted: closed.sidechatId === sidechatId ? closed.providerDataDeleted : false };
    }
    const payload = this.resumeStore.open(resumeRefId);
    if (payload && payload.sidechatId !== sidechatId) throw new ProtocolError('CONFLICT', 'resumeRef belongs to another Side Chat.');
    const live = this.sidechats.get(sidechatId);
    if (live && live.resumeRefId !== resumeRefId) throw new ProtocolError('CONFLICT', 'resumeRef belongs to another Side Chat attachment.');
    if (live) {
      const session = this.requireSession(sidechatId);
      if (streamId && session.streamId !== streamId) throw new ProtocolError('SESSION_STALE', 'Side Chat stream is stale.');
      await session.relay?.close();
      await this.service.closeSession(sidechatId);
      this.sessions.delete(sidechatId);
      this.outboxes.delete(sidechatId);
      this.sidechats.delete(sidechatId);
    }
    this.resumeStore.rememberClosed(resumeRefId, { sidechatId, providerDataDeleted: false });
    return { ok: true as const, sidechatId, providerDataDeleted: false };
  }

  private serializeSidechat(session: AttachedSession, sidechat: SidechatRecord) {
    const current = session.record ?? this.service.getSession(session.id);
    const catalog = this.catalog(current.configOptions);
    return {
      id: session.id, parentSessionId: sidechat.parentSessionId, streamId: session.streamId, state: current.state,
      resumeRef: { id: sidechat.resumeRefId }, anchor: sidechat.anchor, sessionConfig: session.config,
      lastError: current.lastError === null ? null : String(redactRuntimeData(current.lastError)),
      turnConfigOptions: catalog.configOptions, turnConfigRevision: catalog.catalogRevision,
      createdAt: sidechat.createdAt, updatedAt: current.updatedAt,
    };
  }

  /** A new attachment record on a fresh stream (no replay log). */
  private newAttached(id: string, config: ConfigValues, createFingerprint: string): AttachedSession {
    return {
      id, streamId: randomUUID(), sequence: 0, config, createFingerprint,
      record: null, turns: new Map(), responses: new Map(), projection: null, admission: null,
    };
  }

  /** agy forks whole conversations (ACP `session/fork`, agy 1.5.23+); a
   *  fork's history comes from the replay log, so load is required too. */
  private forkSupported(): boolean {
    const capabilities = this.negotiated?.agentCapabilities;
    return capabilities?.sessionCapabilities?.fork != null && capabilities.loadSession === true;
  }

  private catalogActions() {
    const fork = this.forkSupported();
    return [
      { id: 'session.fork', supported: fork,
        ...(fork ? {} : { reason: 'This Antigravity runtime does not support forking (agy 1.5.23 or newer does).' }) },
      { id: 'session.fork.atTurn', supported: false,
        reason: 'Antigravity forks a whole conversation; ACP has no turn boundary for a fork.' },
      { id: 'sidechat.create', supported: fork,
        ...(fork ? {} : { reason: 'Side Chat needs a runtime that can fork (agy 1.5.23 or newer).' }) },
    ];
  }

  private availableActions(session: AttachedSession, state: string) {
    const busy = session.projection !== null || session.admission !== null || state !== 'idle';
    const boundary = session.log?.terminal.at(-1) ?? null;
    const tools = session.gianTools === true;
    const enabled = !busy && boundary !== null && !tools;
    // A Side Chat may also start from an empty conversation.
    const sidechat = !busy && (boundary !== null || (session.log?.events.length ?? 0) === 0);
    return {
      'session.fork': {
        enabled,
        ...(enabled ? {} : { reason: tools ? FORK_SHARES_TOOLS : busy ? 'Wait for the active turn to finish.' : 'Fork needs a finished turn.' }),
      },
      'sidechat.create': {
        enabled: sidechat,
        ...(sidechat ? {} : { reason: busy ? 'Wait for the active turn to finish.' : 'No finished turn to anchor the Side Chat.' }),
      },
    };
  }

  /** Keep one turn event in the session's replay log. */
  private appendLog(session: AttachedSession, method: string, turnId: string, eventId: string, emittedAt: string, data: JsonRecord): void {
    const log = session.log;
    if (!log || !LOGGED_METHODS.has(method)) return;
    const candidate = {
      method, eventId, sessionId: session.id, replayStreamId: log.streamId,
      sequence: log.events.length + 1, sourceTurnId: turnId, emittedAt, data,
    };
    const parsed = replayEventSchemaUnion.safeParse(candidate);
    if (!parsed.success) return;
    log.events.push(parsed.data);
    if (method === 'turn.completed' || method === 'turn.failed') log.terminal.push({ turnId, sourceTurnId: turnId });
    if (log.events.length > MAX_REPLAY_EVENTS) trimLog(log);
  }

  /**
   * `session.fork` from the head: agy copies the whole conversation into a
   * new native session. The source must be idle and have a finished turn,
   * which becomes the fork origin; the child's history is the source's log.
   * A turn anchor is refused because ACP forks have no turn boundary.
   */
  private async forkSession(params: JsonRecord) {
    if (!this.forkSupported()) {
      throw new ProtocolError('CAPABILITY_NOT_SUPPORTED', 'This Antigravity runtime does not support forking.');
    }
    const sourceSessionId = text(params.sourceSessionId, 'sourceSessionId');
    const sourceStreamId = text(params.sourceStreamId, 'sourceStreamId');
    const id = text(params.sessionId, 'sessionId');
    const anchor = record(params.anchor);
    if (anchor.type === 'turn') {
      throw new ProtocolError('CAPABILITY_NOT_SUPPORTED', 'Antigravity forks a whole conversation; it cannot fork at an earlier turn.');
    }
    if (anchor.type !== 'head') throw new RpcError(-32602, 'anchor must be a head or turn anchor.');
    const signature = fingerprint({ sourceSessionId, sourceStreamId, anchor, hostServices: params.hostServices ?? [] });
    const previous = this.forks.get(id);
    if (previous) {
      if (previous.fingerprint !== signature) throw new ProtocolError('CONFLICT', 'Fork session id was reused with another source.');
      return previous.result;
    }
    if (this.sessions.has(id)) throw new ProtocolError('CONFLICT', 'Fork session id already belongs to another session.');
    if (this.sidechats.has(sourceSessionId)) throw new ProtocolError('SESSION_NOT_FOUND', 'Session not found.');
    const source = this.requireStream({ sessionId: sourceSessionId, streamId: sourceStreamId });
    const sourceRecord = source.record ?? this.service.getSession(source.id);
    if (source.projection || source.admission || sourceRecord.state !== 'idle') {
      throw new ProtocolError('SESSION_BUSY', 'Fork requires an idle session.');
    }
    const boundary = source.log?.terminal.at(-1);
    if (!boundary) throw new ProtocolError('FORK_BOUNDARY_UNAVAILABLE', 'Fork needs a finished turn in this session.');
    if (source.gianTools) throw new ProtocolError('CAPABILITY_NOT_SUPPORTED', FORK_SHARES_TOOLS);
    const mcpServers = toAcpMcpServers(params.hostServices ?? []);
    if (mcpServers.length && !this.nativeHttpAllowed()) {
      throw new ProtocolError('CAPABILITY_NOT_SUPPORTED', 'Forks cannot receive a private Gian tool channel.');
    }
    const child: AttachedSession = {
      id, streamId: randomUUID(), sequence: 0, config: { ...source.config }, createFingerprint: signature,
      record: null, turns: new Map(), responses: new Map(), projection: null, admission: null,
      ...(mcpServers.length ? { gianTools: true } : {}),
      // agy forks only within one process: the fork runs in its source's.
      ...(source.launch ? { launch: source.launch } : {}),
    };
    child.log = cloneLog(source.log!, child);
    this.sessions.set(id, child);
    try {
      child.record = await this.service.createSession({
        sessionId: id, cwd: sourceRecord.cwd, mcpServers, forkFromNativeSessionId: sourceRecord.nativeSessionId,
        ...(source.launch ? { launch: source.launch } : {}),
      });
    } catch (error) {
      this.sessions.delete(id);
      this.outboxes.delete(id);
      throw error;
    }
    const result = {
      session: this.snapshot(child),
      origin: { kind: 'fork' as const, sessionId: source.id, turnId: boundary.turnId, sourceTurnId: boundary.sourceTurnId },
    };
    this.forks.set(id, { fingerprint: signature, result });
    return result;
  }

  /** What agy said it accepts in a prompt; nothing before initialize. */
  private promptSupport(): PromptSupport {
    return { image: this.negotiated?.agentCapabilities?.promptCapabilities?.image === true };
  }

  private catalog(native: SessionConfigOption[], values: ConfigValues = {}) {
    const internalOptions = toGianConfigOptions(native, values);
    const specialCatalogs: Record<string, string> = {};
    for (const option of internalOptions) {
      if (option.role === 'model') specialCatalogs.model = option.id;
      else if (option.role === 'effort' || option.role === 'thinking') specialCatalogs.thinking = option.id;
      else if (option.role === 'approval_mode') specialCatalogs.approvalMode = option.id;
    }
    // Gian 2.2/2.3 uses specialCatalogs, never the legacy wire role field.
    const configOptions = [
      ...internalOptions.map(({ role: _role, ...option }) => option),
      // Session options the Proxy applies by choosing the agy process.
      ...(this.permissionOptions ? agyPermissionOptions() : []),
    ];
    return {
      // Resolution changes dependent choices, not the underlying advertisement.
      // Native updates (including currentValue) still invalidate the fence.
      catalogRevision: fingerprint({
        native, projection: 'family-thinking-v2', ...(this.permissionOptions ? { agy: 'permissions-v1' } : {}),
      }),
      input: [{ type: 'text' }, { type: 'localFile' }, ...(this.promptSupport().image ? [{ type: 'localImage' }] : [])],
      configOptions, specialCatalogs, slashCommands: [],
      actions: this.catalogActions(),
    };
  }

  private listColdCatalog() {
    return this.coldCatalog().then((native) => this.catalog(native));
  }

  private coldCatalog(): Promise<SessionConfigOption[]> {
    if (this.catalogClosed) return Promise.reject(new ProtocolError('CANCELLED', CATALOG_CLOSED));
    if (this.coldInflight) return this.coldInflight;
    const run = this.loadColdCatalog();
    const wrapped = run.finally(() => {
      if (this.coldInflight === wrapped) this.coldInflight = null;
    });
    this.coldInflight = wrapped;
    return wrapped;
  }

  private async loadColdCatalog(): Promise<SessionConfigOption[]> {
    if (this.catalogClosed) throw new ProtocolError('CANCELLED', CATALOG_CLOSED);
    const cached = this.cold;
    let fallback: ColdCatalog | null = null;
    if (cached !== null && this.now() - cached.fetchedAt < this.catalogTtlMs) {
      let matches = false;
      try {
        matches = await this.helperStillCurrent(cached.helper);
      } catch (error) {
        this.cold = null;
        if (this.catalogClosed) throw new ProtocolError('CANCELLED', CATALOG_CLOSED);
        throw this.catalogFailure(error);
      }
      await this.afterHelperCheck();
      if (this.catalogClosed) {
        this.cold = null;
        throw new ProtocolError('CANCELLED', CATALOG_CLOSED);
      }
      if (matches) return cached.native;
      this.cold = null;
    } else if (cached !== null) {
      fallback = cached;
      this.cold = null;
    }
    if (this.catalogClosed) throw new ProtocolError('CANCELLED', CATALOG_CLOSED);
    try {
      const result = await this.cliModels.list();
      if (this.catalogClosed) {
        this.cold = null;
        throw new ProtocolError('CANCELLED', CATALOG_CLOSED);
      }
      if (result.models.length === 0) throw new AntigravityCliModelsError('models_unavailable');
      const native = coldModelOptions(result.models, this.liveMode);
      this.cold = { fetchedAt: this.now(), helper: result.helper, native };
      return native;
    } catch (error) {
      if (
        fallback !== null
        && !this.catalogClosed
        && error instanceof AntigravityCliModelsError
        && error.failure === 'timeout'
      ) {
        try {
          const matches = await this.helperStillCurrent(fallback.helper);
          if (matches && !this.catalogClosed) {
            this.cold = fallback;
            return fallback.native;
          }
        } catch {
          // Helper or home changed; do not serve stale options.
        }
      }
      this.cold = null;
      if (this.catalogClosed && !(error instanceof ProtocolError)) {
        throw new ProtocolError('CANCELLED', CATALOG_CLOSED);
      }
      throw this.catalogFailure(error);
    }
  }

  private async helperStillCurrent(previous: AntigravityCliHelperIdentity): Promise<boolean> {
    await this.cliModels.assertDefaultHome();
    const current = await this.cliModels.resolveSelectedHelper();
    if (current === null) return false;
    return current.path === previous.path
      && current.source === previous.source
      && current.dev === previous.dev
      && current.ino === previous.ino
      && current.size === previous.size
      && current.mtimeMs === previous.mtimeMs;
  }

  private catalogFailure(error: unknown): Error {
    if (error instanceof ProtocolError) return error;
    if (error instanceof AntigravityCliModelsError) {
      return new ProtocolError(error.domainCode, error.message, false, {
        reason: catalogQueryReason(error.failure),
      });
    }
    return error instanceof Error
      ? error
      : new ProtocolError('RUNTIME_ERROR', 'Antigravity CLI model query failed.');
  }

  private async resolveCatalog(params: JsonRecord) {
    const session = params.sessionId ? this.requireStream(params) : null;
    const native = session ? this.sessionOptions(session) : await this.coldCatalog();
    const nativeRevision = this.catalog(native).catalogRevision;
    // Generic session clients may resolve with their process catalog fence.
    // Accept only the latest issued cold fence or this session's exact fence;
    // either way, validate/project against the live native advertisement.
    const coldRevision = session && this.cold ? this.catalog(this.cold.native).catalogRevision : null;
    if (params.catalogRevision !== nativeRevision && (coldRevision === null || params.catalogRevision !== coldRevision)) {
      throw new ProtocolError('CONFLICT', 'Catalog changed; refresh its options before resolving.');
    }
    const { native: sessionConfig, agy: agyConfig } = this.splitConfig(omitClearedModel(native, record(params.sessionConfig) as ConfigValues));
    const turnConfig = omitClearedModel(native, record(params.turnConfig) as ConfigValues);
    this.rejectAgyTurnConfig(turnConfig);
    agySettingsFromConfig(agyConfig);
    const target = await this.targetOptions(native, turnConfig);
    this.validateBinding(native, sessionConfig, 'session', true);
    this.validateBinding(target, turnConfig, 'turn', true);
    const resolvedSession = { ...resolveConfigValues(native, sessionConfig), ...withoutCleared(agyConfig) };
    const resolvedTurn = resolveConfigValues(target, turnConfig);
    const catalog = {
      ...this.catalog(target, { ...sessionConfig, ...turnConfig }), catalogRevision: nativeRevision,
    };
    if (!session && this.cliModels.usesBoundAgy && typeof resolvedTurn[catalog.specialCatalogs.model ?? ''] === 'string') {
      const thinking = catalog.configOptions.find(option => option.id === catalog.specialCatalogs.thinking);
      if (thinking && thinking.defaultValue === null) {
        thinking.defaultValue = preferredThinking(thinking.choices?.map(choice => String(choice.value)) ?? []) ?? null;
      }
    }
    const sessionDefaults: ConfigValues = {};
    const turnDefaults: ConfigValues = {};
    for (const option of catalog.configOptions) {
      if (option.defaultValue === null) continue;
      (option.binding === 'session' ? sessionDefaults : turnDefaults)[option.id] = option.defaultValue;
    }
    return { ...catalog, resolvedDefaults: {
      sessionConfig: { ...sessionDefaults, ...resolvedSession }, turnConfig: { ...turnDefaults, ...resolvedTurn },
    } };
  }

  /** Session values the Proxy applies by choosing the agy process, apart
   *  from the ones agy's session takes. Without the options, none. */
  private splitConfig(values: ConfigValues): { native: ConfigValues; agy: ConfigValues } {
    return this.permissionOptions ? splitAgyConfig(values) : { native: values, agy: {} };
  }

  private rejectAgyTurnConfig(values: ConfigValues): void {
    if (!this.permissionOptions) return;
    const id = Object.keys(values).find(key => AGY_OPTION_IDS.has(key));
    if (id) throw new ProtocolError('CONFIG_BINDING_INVALID', `Config option ${id} does not bind to turn.`);
  }

  private sessionOptions(session: AttachedSession): SessionConfigOption[] {
    if (!session.record) throw new ProtocolError('SESSION_NOT_FOUND', 'Session is not attached.');
    return session.record.configOptions;
  }

  private async targetOptions(native: SessionConfigOption[], config: ConfigValues): Promise<SessionConfigOption[]> {
    if (!this.cliModels.usesBoundAgy || !switchesLiveModel(native, config)) return native;
    return withTargetThinking(native, await this.coldCatalog(), config);
  }

  private validateBinding(native: SessionConfigOption[], values: ConfigValues, binding: 'session' | 'turn', resolving = false): void {
    const options = toGianConfigOptions(native, values);
    if (resolving) {
      const canonical = resolveConfigValues(native, values);
      for (const id of Object.keys(canonical)) {
        if (options.find(option => option.id === id)?.binding !== binding) {
          throw new ProtocolError('CONFIG_BINDING_INVALID', `Config option ${id} does not bind to ${binding}.`);
        }
      }
      return;
    }
    validateConfigValues(native, values);
    const canonical = resolveConfigValues(native, values);
    for (const id of Object.keys(canonical)) {
      if (options.find(option => option.id === id)?.binding !== binding) {
        throw new ProtocolError('CONFIG_BINDING_INVALID', `Config option ${id} does not bind to ${binding}.`);
      }
    }
  }

  private async createSession(params: JsonRecord) {
    const id = text(params.sessionId, 'sessionId');
    const workspace = record(params.workspace);
    const cwd = text(workspace.cwd, 'workspace.cwd');
    if (!isAbsolute(cwd) || cwd.includes('\0') || !Array.isArray(workspace.roots) || workspace.roots.length === 0
      || workspace.roots.some(root => typeof root !== 'string' || !isAbsolute(root) || root.includes('\0'))) {
      throw new RpcError(-32602, 'workspace.cwd and workspace.roots must be absolute paths without NUL bytes; roots must be non-empty.');
    }
    // Roots describe context, not permissions. ACP receives cwd only; extra
    // roots (including Gian attachments) do not change native mode or grants.
    const native = record(params.nativeSession);
    const replay = native.history === 'replay';
    if (replay && this.negotiated?.agentCapabilities?.loadSession !== true) {
      throw new ProtocolError('CAPABILITY_NOT_SUPPORTED', 'This Antigravity runtime cannot load native history.');
    }
    if (this.sidechats.has(id)) throw new ProtocolError('SESSION_NOT_FOUND', 'Session not found.');
    while (this.sessions.get(id)?.creating) {
      await this.sessions.get(id)?.creating?.catch(() => undefined);
    }
    const signature = fingerprint(params);
    const credentialAgnosticSignature = fingerprint(withoutRotatedHostServiceAuth(params));
    const existing = this.sessions.get(id);
    let takenOver = false;
    const sameLiveNative = Boolean(
      existing?.record
      && typeof native.id === 'string'
      && native.id === existing.record.nativeSessionId
      && resolve(cwd) === resolve(existing.record.cwd)
      && existing.record.state !== 'stale'
      && existing.record.state !== 'closed',
    );
    // If a prior create completed after Host timed out and revoked its ephemeral
    // MCP bearer token, the orphaned attachment has never run a turn and differs
    // only in the rotated Authorization header. Take it over cleanly instead of
    // permanently wedging the session with CONFLICT.
    const orphanedCredentialRetry = Boolean(
      existing?.record
      && !existing.hostClosed
      && existing.record.state === 'idle'
      && existing.turns.size === 0
      && existing.projection === null
      && existing.admission === null
      && existing.createFingerprint !== signature
      && existing.credentialAgnosticFingerprint === credentialAgnosticSignature,
    );
    if (existing && (sameLiveNative || orphanedCredentialRetry)) {
      await this.takeOver(existing);
      takenOver = true;
    }
    if (existing) {
      const canReattach = existing.record
        && (existing.record.state === 'stale' || existing.record.state === 'closed')
        && native.id === existing.record.nativeSessionId
        && resolve(cwd) === resolve(existing.record.cwd);
      // A successful Host close ends create idempotency for that stream.
      // Rotation opens a new native session under the same conversation id.
      if (!canReattach && !existing.hostClosed && !takenOver) {
        if (existing.record?.state === 'stale') throw new ProtocolError('SESSION_STALE', 'Reattach with the exact native session id before continuing.');
        if (existing.createFingerprint !== signature) throw new ProtocolError('CONFLICT', 'Session id was reused with different creation parameters.');
        return { session: this.snapshot(existing) };
      }
      this.outboxes.delete(id);
      for (const [interactionId, interaction] of this.interactions) {
        if (interaction.sessionId === id) this.interactions.delete(interactionId);
      }
      this.negotiated = await this.service.initialize(this.sessionLaunch(params).launch);
    }
    await existing?.relay?.close();
    const admitted = toAcpMcpServers(params.hostServices ?? []);
    const { config, nativeConfig, launch } = this.sessionLaunch(params);
    let relay: GianStdioRelay | undefined;
    if (admitted.length && !this.nativeHttpAllowed()) {
      if (!this.stdioRelay || !await this.canRelay()) throw new ProtocolError('CAPABILITY_NOT_SUPPORTED', 'Runtime did not advertise HTTP MCP or is not a relay-qualified agy.');
      const scoped = this.negotiated?.agentCapabilities?.mcpCapabilities?.http === true;
      relay = await createGianStdioRelay(admitted, this.stdioRelay.entry, scoped ? 'gian' : this.relayName(native.id),
        scoped ? this.scopedRelayPolicy(id, false, () => relay) : undefined);
    }
    if (this.catalogClosed) {
      await relay?.close();
      throw new ProtocolError('RUNTIME_UNAVAILABLE', SERVICE_CLOSING);
    }
    const session: AttachedSession = {
      id, streamId: randomUUID(), sequence: 0, config,
      ...(relay ? { relay } : {}), ...(admitted.length ? { gianTools: true } : {}), ...(launch ? { launch } : {}),
      createFingerprint: signature,
      credentialAgnosticFingerprint: credentialAgnosticSignature,
      record: null, turns: new Map(), responses: new Map(), projection: null, admission: null,
    };
    const creating = (async () => {
      session.record = await this.service.createSession({
        sessionId: id, cwd, config: nativeConfig, mcpServers: relay ? [relay.server] : admitted, ...(launch ? { launch } : {}),
        // Replay loads the native session so agy streams its history back;
        // otherwise resume, which replays nothing.
        ...(typeof native.id === 'string'
          ? { nativeSessionId: native.id, resumeMode: replay ? 'load' as const : 'resume' as const, ...(replay ? { collectHistory: true } : {}) }
          : {}),
      }, this.cliModels.usesBoundAgy ? (options, config) => this.targetOptions(options, config) : undefined);
      if (relay && session.record) {
        const nativeId = session.record.nativeSessionId;
        this.relayAttaches.set(nativeId, (this.relayAttaches.get(nativeId) ?? 0) + 1);
      }
      const history = this.service.takeHistory(id);
      session.log = replay && session.record
        ? logFromReplay(buildNativeReplay({
          sessionId: id, nativeSessionId: session.record.nativeSessionId, cwd: session.record.cwd,
          emittedAt: session.record.updatedAt, notifications: history?.notifications ?? [],
        }), history?.truncated === true)
        : emptyLog(session.streamId);
      return { session: this.snapshot(session) };
    })();
    session.creating = creating;
    this.sessions.set(id, session);
    try {
      return await creating;
    } catch (error) {
      await relay?.close();
      if (this.sessions.get(id) === session) {
        this.sessions.delete(id);
        this.outboxes.delete(id);
      }
      throw error;
    } finally {
      if (session.creating === creating) delete session.creating;
    }
  }

  /**
   * A session's values and the agy process it runs in. A conversation the
   * Host gives Gian tools to (a bot's own chat or a Worker it started) runs
   * in the process that never asks; other chats in the process for the
   * permission options chosen for them. Invalid option values are refused
   * before anything starts.
   */
  private sessionLaunch(params: JsonRecord): { config: ConfigValues; nativeConfig: ConfigValues; launch: AgyLaunchProfile | undefined } {
    const config = omitNullKey(record(params.config) as ConfigValues, 'model');
    const { native, agy } = this.splitConfig(config);
    const bot = toAcpMcpServers(params.hostServices ?? []).length > 0;
    return { config, nativeConfig: native, launch: this.permissionOptions ? agyLaunchProfile(agy, bot) : undefined };
  }

  /** A live session's modes are the modes this agy has; the cold catalog
   *  offers them from then on. Never downgrade an already-observed richer mode
   *  set (e.g., when a cold-started worker temporarily omits `auto`). */
  private rememberLiveMode(options: readonly SessionConfigOption[]): void {
    if (!hasUsableModelOption(options, this.cliModels.usesBoundAgy)) return;
    const mode = options.find(option => option.id === 'mode' && option.type === 'select');
    if (!mode || mode.type !== 'select') return;
    if (this.liveMode && this.liveMode.type === 'select') {
      const currentValues = new Set(advertisedModeValues([this.liveMode]));
      const nextValues = new Set(advertisedModeValues([mode]));
      if (nextValues.size < currentValues.size && [...nextValues].every(value => currentValues.has(value))) {
        return;
      }
    }
    this.liveMode = structuredClone(mode);
  }

  /**
   * Gian re-creates a session it stopped following (Force recover, a lost
   * Host runtime) with its native id while this Proxy still serves it, often
   * while its close is still in flight. The Host has dropped the old stream,
   * so nothing more is sent on it. Its turn is stopped and its approval cards
   * cancelled like a close; the caller then re-attaches it on a new stream.
   * Refusing with CONFLICT left the conversation unable to continue until
   * the Proxy restarted.
   */
  private async takeOver(existing: AttachedSession): Promise<void> {
    existing.retired = true;
    await existing.relay?.close();
    await this.closing.get(existing.id)?.catch(() => undefined);
    const state = existing.record?.state;
    if (state === 'closed' || state === 'stale') return;
    try {
      await this.service.closeSession(existing.id);
    } catch (error) {
      throw new ProtocolError('SESSION_BUSY',
        'agy has not confirmed that the previous turn of this session stopped; try again in a moment.', true,
        { cause: error instanceof Error ? error.message : String(error) });
    }
  }

  /** A message sent into the running turn. Its events stay on that turn. */
  private async steerTurn(params: JsonRecord) {
    const session = this.requireStream(params);
    const turnId = text(params.turnId, 'turnId');
    if (session.projection?.turnId !== turnId || session.admission) {
      throw new ProtocolError('TURN_NOT_FOUND', 'Only the running turn can take a message.');
    }
    const prompt = await toPromptBlocks(parseInputItems(params.input, this.promptSupport(), session.record?.cwd));
    await this.service.steerTurn({ sessionId: session.id, turnId, prompt });
    return { accepted: true, turnId };
  }

  private async startTurn(params: JsonRecord): Promise<{ accepted: true; turnId: string }> {
    const session = this.requireStream(params);
    const turnId = text(params.turnId, 'turnId');
    const signature = fingerprint({ input: params.input, config: params.config });
    const previous = session.turns.get(turnId);
    if (previous !== undefined) {
      if (previous.fingerprint !== signature) throw new ProtocolError('CONFLICT', 'Turn id was reused with different input.');
      return previous.outcome;
    }
    if (session.turns.size >= MAX_LEDGER_ENTRIES) throw new ProtocolError('RUNTIME_ERROR', 'Session turn ledger is full; reattach before continuing.');
    if (session.projection) throw new ProtocolError('SESSION_BUSY', 'A turn is already active in this session.');
    const items = parseInputItems(params.input, this.promptSupport(), session.record?.cwd);
    const requested = record(params.config) as ConfigValues;
    const prepared = await this.prepareTurnConfig(session, params, turnId, requested);
    if ('duplicate' in prepared) return this.startTurn(params);
    const { native, target, selection } = prepared;
    const config = target === native ? selection : defaultTargetThinking(target, selection);
    session.projection = createProjectionContext(session.id, turnId, session.record?.cwd);
    session.admission = { turnId, events: [] };
    const outcome = Promise.resolve().then(async () => {
      const prompt = await toPromptBlocks(items);
      await this.service.startTurn({
        sessionId: session.id, turnId, prompt, config, ...(target !== native ? { targetOptions: target } : {}),
      });
      const early = session.admission?.events ?? [];
      session.admission = null;
      this.emit('turn.started', session, turnId, {});
      const typed = inputText(items);
      if (typed) this.appendLog(session, 'input.recorded', turnId, randomUUID(), new Date().toISOString(), { input: [{ type: 'text', text: typed }] });
      for (const event of early) this.consumeServiceEvent(event);
      return { accepted: true as const, turnId };
    }).catch(error => {
      session.admission = null;
      if (session.projection?.turnId === turnId) session.projection = null;
      if (session.record) this.consumeServiceEvent({ kind: 'session.changed', session: session.record });
      // Retain the rejected outcome as well as the fingerprint. A duplicate
      // must neither execute again nor falsely report successful acceptance.
      throw error;
    });
    session.turns.set(turnId, { fingerprint: signature, outcome });
    return outcome;
  }

  private async prepareTurnConfig(
    session: AttachedSession,
    params: JsonRecord,
    turnId: string,
    requested: ConfigValues,
  ): Promise<{ duplicate: true } | { native: SessionConfigOption[]; target: SessionConfigOption[]; selection: ConfigValues }> {
    const evaluate = async (
      native: SessionConfigOption[],
    ): Promise<{ duplicate: true } | { native: SessionConfigOption[]; target: SessionConfigOption[]; selection: ConfigValues }> => {
      let target = native;
      if (this.cliModels.usesBoundAgy && switchesLiveModel(native, requested)) {
        target = await this.targetOptions(native, requested);
        if (session.turns.has(turnId)) return { duplicate: true };
        if (session.projection) throw new ProtocolError('SESSION_BUSY', 'A turn is already active in this session.');
        if (session.record?.configOptions !== native && fingerprint(session.record?.configOptions ?? []) !== fingerprint(native)) {
          throw new ProtocolError('CONFLICT', 'Native configuration changed; refresh it before sending.');
        }
      }
      const selection = this.turnConfig(target, requested);
      return { native, target, selection };
    };
    const initialNative = session.record?.configOptions ?? [];
    try {
      return await evaluate(initialNative);
    } catch (error) {
      if (!this.service.refreshSessionConfig || !this.shouldRefreshTurnConfig(initialNative, requested, error)) {
        throw error;
      }
      const refreshed = await this.service.refreshSessionConfig(session.id);
      if (session.retired || session.hostClosed || session.streamId !== params.streamId) {
        throw new ProtocolError('SESSION_STALE', 'Session stream has changed.');
      }
      if (session.turns.has(turnId)) return { duplicate: true };
      if (session.projection) throw new ProtocolError('SESSION_BUSY', 'A turn is already active in this session.');
      session.record = refreshed;
      this.rememberLiveMode(refreshed.configOptions);
      return evaluate(refreshed.configOptions);
    }
  }

  private shouldRefreshTurnConfig(
    native: readonly SessionConfigOption[],
    requested: ConfigValues,
    error: unknown,
  ): boolean {
    if (!hasUsableModelOption(native, this.cliModels.usesBoundAgy)) return true;
    if (error instanceof ProtocolError && error.domainCode === 'CONFIG_REQUIRED') return true;
    if (error instanceof ConfigValidationError) {
      if (error.code === 'unknown_config' && (error.configId === 'model' || error.configId === 'mode' || error.configId === 'thinking')) {
        return true;
      }
      if (error.code === 'invalid_config_value' && error.configId === 'mode'
        && requested.mode === 'auto' && !advertisedModeValues(native).includes('auto')) {
        return true;
      }
    }
    return false;
  }

  private turnConfig(native: SessionConfigOption[], config: ConfigValues): ConfigValues {
    const supplied = omitClearedModel(native, config);
    this.rejectAgyTurnConfig(supplied);
    this.validateBinding(native, supplied, 'turn');
    const model = toGianConfigOptions(native).find((option) => option.role === 'model');
    if (!model) {
      throw new ProtocolError('CONFIG_REQUIRED', 'Choose an advertised Antigravity model before sending a prompt.');
    }
    if (!Object.hasOwn(supplied, model.id)) {
      if (typeof model.defaultValue !== 'string' || !isSupportedAgyModel(model.defaultValue, this.cliModels.usesBoundAgy)) {
        throw new ProtocolError('CONFIG_REQUIRED', 'Choose an advertised Antigravity model before sending a prompt.');
      }
      return supplied;
    }
    const explicit = supplied[model.id];
    if (typeof explicit !== 'string' || !isSupportedAgyModel(explicit, this.cliModels.usesBoundAgy)) {
      throw new ProtocolError('CONFIG_REQUIRED', 'Choose an advertised Antigravity model before sending a prompt.');
    }
    return supplied;
  }

  /**
   * Idempotent retirement. Blocks new requests, aborts the CLI helper,
   * then runs the service close. RPC shutdown and process exit share this promise.
   */
  close(): Promise<void> {
    if (this.closePromise) return this.closePromise;
    this.catalogClosed = true;
    this.cold = null;
    this.closePromise = this.shutdownOwned();
    return this.closePromise;
  }

  private async shutdownOwned(): Promise<void> {
    this.catalogClosed = true;
    this.cold = null;
    let helperError: unknown;
    await Promise.all(Array.from(this.sessions.values(), session=>session.relay?.close()));
    const stopped = await Promise.allSettled([this.cliModels.stop(), this.cliQuota.stop()]);
    for (const result of stopped) if (result.status === 'rejected') helperError ??= result.reason;
    await this.service.close();
    if (helperError !== undefined) throw this.catalogFailure(helperError);
  }

  private async shutdown(): Promise<{ ok: true }> {
    await this.close();
    return { ok: true };
  }

  private respondInteraction(params: JsonRecord) {
    const session = this.requireStream(params);
    const interactionId = text(params.interactionId, 'interactionId');
    const responseId = text(params.responseId, 'responseId');
    const signature = fingerprint(params);
    const previous = session.responses.get(responseId);
    if (previous !== undefined) {
      if (previous !== signature) throw new ProtocolError('CONFLICT', 'Response id was reused with different input.');
      return { accepted: true, interactionId, responseId };
    }
    const interaction = this.interactions.get(interactionId);
    if (!interaction || interaction.sessionId !== session.id || interaction.turnId !== params.turnId) {
      throw new ProtocolError('INTERACTION_NOT_FOUND', 'Interaction is not active in this session and turn.');
    }
    const optionId = text(params.actionId, 'actionId');
    if (!interaction.options.has(optionId) || Object.keys(record(params.values)).length) {
      throw new ProtocolError('INTERACTION_ACTION_NOT_FOUND', 'Only an advertised permission option can be selected.');
    }
    if (session.responses.size >= MAX_LEDGER_ENTRIES) throw new ProtocolError('RUNTIME_ERROR', 'Interaction response ledger is full.');
    this.service.respondPermission({ sessionId: session.id, interactionId, optionId });
    session.responses.set(responseId, signature);
    return { accepted: true, interactionId, responseId };
  }

  private async listNativeSessions(params: JsonRecord) {
    if (!this.negotiated?.agentCapabilities?.sessionCapabilities?.list) {
      throw new ProtocolError('CAPABILITY_NOT_SUPPORTED', 'Runtime does not advertise native session listing.');
    }
    const cwd = typeof params.cwd === 'string' ? params.cwd : undefined;
    const cursor = typeof params.cursor === 'string' ? params.cursor : undefined;
    const page = cursor ? this.nativePages.get(cursor) : undefined;
    if (cursor && (!page || page.cwd !== cwd)) {
      throw new ProtocolError('CONFLICT', 'Native session cursor expired or belongs to a different workspace; restart listing.');
    }
    const limit = typeof params.limit === 'number' ? params.limit : 100;
    if (!Number.isSafeInteger(limit) || limit < 1 || limit > 500) throw new RpcError(-32602, 'limit must be between 1 and 500.');
    const result: ListSessionsResponse = page?.remaining.length ? {
      sessions: page.remaining,
      ...(page.upstream ? { nextCursor: page.upstream } : {}),
    } : await this.service.listNativeSessions({
      ...(cwd ? { cwd } : {}),
      ...(page?.upstream ? { cursor: page.upstream } : {}),
    });
    const remaining = result.sessions.slice(limit);
    let nextCursor: string | null = null;
    if (remaining.length || result.nextCursor) {
      nextCursor = randomUUID();
      // ACP controls native page size. Preserve overflow behind an opaque,
      // bounded Proxy cursor rather than dropping rows to honor Host's limit.
      if (this.nativePages.size >= 128) this.nativePages.delete(this.nativePages.keys().next().value!);
      this.nativePages.set(nextCursor, { cwd, remaining, upstream: result.nextCursor ?? undefined });
    }
    return {
      sessions: result.sessions.slice(0, limit).map(item => ({
        id: item.sessionId,
        ...(item.title ? { displayName: item.title } : {}),
        ...(item.cwd ? { cwd: item.cwd } : {}),
        ...(item.updatedAt ? { updatedAt: item.updatedAt } : {}),
      })),
      nextCursor,
    };
  }

  private requireSession(id: string): AttachedSession {
    const session = this.sessions.get(id);
    if (!session) throw new ProtocolError('SESSION_NOT_FOUND', 'Session is not attached.');
    return session;
  }

  private requireStream(params: JsonRecord): AttachedSession {
    const session = this.requireSession(text(params.sessionId, 'sessionId'));
    if (session.streamId !== params.streamId) throw new ProtocolError('SESSION_STALE', 'Session stream has changed.');
    return session;
  }

  private snapshot(session: AttachedSession) {
    const current = session.record ?? this.service.getSession(session.id);
    const catalog = this.catalog(current.configOptions);
    return {
      id: session.id, nativeSession: { id: current.nativeSessionId }, streamId: session.streamId,
      state: current.state, sessionConfig: session.config,
      lastError: current.lastError === null ? null : String(redactRuntimeData(current.lastError)),
      turnConfigOptions: catalog.configOptions, turnConfigRevision: catalog.catalogRevision,
      ...(this.forkSupported() && !this.sidechats.has(session.id) ? { availableActions: this.availableActions(session, current.state) } : {}),
      createdAt: current.createdAt, updatedAt: current.updatedAt,
    };
  }

  private onServiceEvent(event: ServiceEvent): void {
    if (event.kind === 'runtime.stopped') {
      const failed = !event.event.expected || event.event.error !== undefined;
      const error = {
        domainCode: 'RUNTIME_UNAVAILABLE',
        message: event.event.error && event.event.expected
          ? 'Antigravity runtime cleanup failed; resource ownership is uncertain.'
          : 'Antigravity ACP disconnected; active prompt outcomes may be uncertain.',
        retryable: !event.event.expected,
        details: {},
      };
      if (!event.sessionIds) {
        for (const session of this.sessions.values()) void session.relay?.close().catch(() => undefined);
        if (failed) this.emit('runtime.error', undefined, undefined, error);
        return;
      }
      // One of several agy processes stopped: only its sessions are affected.
      for (const id of event.sessionIds) {
        const session = this.sessions.get(id);
        if (!session) continue;
        void session.relay?.close().catch(() => undefined);
        if (failed && session.record?.state !== 'closed') this.emit('runtime.error', session, undefined, error);
      }
      return;
    }
    const sessionId = event.kind === 'session.changed' ? event.session.id : event.sessionId;
    const session = this.sessions.get(sessionId);
    if (!session) return;
    if (event.kind === 'session.changed' && ['stale','closed'].includes(event.session.state)) {
      void session.relay?.close().catch(() => undefined);
    }
    // An ACP reverse request can precede the dispatch acknowledgment. Hold
    // its events until admission, then publish turn.started first. This also
    // avoids emitting a lifecycle for a rejected turn.start request.
    if (session.admission) {
      if (event.kind === 'session.changed') session.record = event.session;
      if (event.kind !== 'turn.started') {
        if (session.admission.events.length >= MAX_QUEUED_NOTIFICATIONS) {
          throw new ProtocolError('RUNTIME_ERROR', 'Turn admission event buffer overflow.');
        }
        session.admission.events.push(event);
      }
      return;
    }
    if (event.kind === 'session.changed') {
      session.record = event.session;
      this.rememberLiveMode(event.session.configOptions);
      const catalog = this.catalog(event.session.configOptions);
      this.emit('session.updated', session, undefined, {
        nativeSession: { id: event.session.nativeSessionId }, state: event.session.state,
        lastError: event.session.lastError, updatedAt: event.session.updatedAt,
        turnConfigOptions: catalog.configOptions, turnConfigRevision: catalog.catalogRevision,
        ...(this.forkSupported() && !this.sidechats.has(session.id) ? { availableActions: this.availableActions(session, event.session.state) } : {}),
      });
      return;
    }
    if (event.kind === 'native.update') {
      if (event.replay || !event.turnId || session.projection?.turnId !== event.turnId) return;
      for (const draft of projectSessionUpdate(event.notification.update, session.projection)) {
        this.emit(draft.method, session, event.turnId, draft.data);
      }
      return;
    }
    if (event.kind === 'permission.requested') {
      this.interactions.set(event.interactionId, {
        sessionId, turnId: event.turnId, options: new Set(event.request.options.map(option => option.optionId)),
      });
      // Host InteractionKindRegistry keys this map by session + interaction.
      // The resolved event carries only the opaque actionId, so a missing kind
      // cannot be recovered later. Pass the native ACP kind through unchanged.
      const permissionOptionKinds: Record<string, string> = {};
      for (const option of event.request.options) {
        if (option.optionId && option.kind) permissionOptionKinds[option.optionId] = option.kind;
      }
      const title = workspaceTitle(event.request.toolCall.title ?? '', toolPaths(event.request.toolCall), session.record?.cwd);
      this.emit('interaction.requested', session, event.turnId, {
        interactionId: event.interactionId, title,
        presentation: { kind: 'permission', tone: 'warning' }, inputs: [],
        actions: event.request.options.map(option => ({
          id: option.optionId, label: option.name,
          style: option.kind.startsWith('reject') ? 'danger' : 'primary',
        })),
        context: {
          toolCall: redactRuntimeData(hostToolCall(event.request.toolCall, title)),
          ...(Object.keys(permissionOptionKinds).length > 0 ? { permissionOptionKinds } : {}),
        },
      });
      return;
    }
    if (event.kind === 'permission.resolved') {
      this.interactions.delete(event.interactionId);
      this.emit('interaction.resolved', session, event.turnId, {
        interactionId: event.interactionId, outcome: event.outcome,
        ...(event.outcome === 'submitted' && event.optionId ? { actionId: event.optionId } : {}),
      });
      return;
    }
    if (event.kind === 'turn.started') {
      return;
    }
    if (session.projection?.turnId === event.turnId) {
      const outcome = event.kind === 'turn.failed' ? 'failed'
        : event.response.stopReason === 'cancelled' ? 'cancelled' : 'completed';
      for (const draft of completeTurnProjection(session.projection, outcome)) this.emit(draft.method, session, event.turnId, draft.data);
      session.projection = null;
    }
    if (event.kind === 'turn.completed') {
      this.emit('turn.completed', session, event.turnId, { stopReason: stopReason(event.response.stopReason) });
    } else if (event.kind === 'turn.failed') {
      const error = standardError(event.error);
      const details = record(error.data);
      this.emit('turn.failed', session, event.turnId, {
        error: {
          domainCode: details.domainCode, message: error.message, retryable: details.retryable === true,
          details: record(details.details),
        },
      });
    }
  }

  private emit(method: string, session: AttachedSession | undefined, turnId: string | undefined, data: JsonRecord) {
    if (session?.retired || session?.hostClosed) return;
    const params: JsonRecord = {
      eventId: randomUUID(), emittedAt: new Date().toISOString(), data: redactRuntimeData(data),
      ...(session ? { sessionId: session.id, streamId: session.streamId, sequence: session.sequence + 1 } : {}),
      ...(turnId ? { turnId, sourceTurnId: turnId } : {}),
    };
    const parsed = proxyNotificationSchema.safeParse({ jsonrpc: '2.0', method, params });
    if (!parsed.success) throw new ProtocolError('RUNTIME_ERROR', `Invalid projected ${method} notification.`);
    if (session) session.sequence += 1;
    if (session && turnId) this.appendLog(session, method, turnId, String(params.eventId), String(params.emittedAt), params.data as JsonRecord);
    const scope = session?.id ?? '';
    const waitsFor = new Set([...(this.barriers.get(scope) ?? []), ...(this.barriers.get('') ?? [])]);
    const queue = this.outboxes.get(scope) ?? [];
    if (queue.length >= MAX_QUEUED_NOTIFICATIONS) throw new ProtocolError('RUNTIME_ERROR', 'Notification barrier overflow.');
    queue.push({ method, params, waitsFor });
    this.outboxes.set(scope, queue);
    this.flushNotifications();
  }

  private flushNotifications(): void {
    for (const [scope, queue] of this.outboxes) {
      while (queue.length) {
        const next = queue[0]!;
        if ([...next.waitsFor].some(token => this.activeBarriers.has(token))) break;
        queue.shift();
        this.sink(next.method, next.params);
      }
      if (!queue.length) this.outboxes.delete(scope);
    }
  }
}

function omitClearedModel(native: SessionConfigOption[], config: ConfigValues): ConfigValues {
  const modelId = toGianConfigOptions(native).find((option) => option.role === 'model')?.id ?? null;
  return omitNullKey(config, modelId);
}

/** Explicit values only: a cleared one is the default. */
function withoutCleared(config: ConfigValues): ConfigValues {
  return Object.fromEntries(Object.entries(config).filter(([, value]) => value !== null));
}

/** Drop only an explicit clear of the known model id. Other nulls stay invalid. */
function omitNullKey(config: ConfigValues, key: string | null): ConfigValues {
  if (key === null || !Object.hasOwn(config, key) || config[key] !== null) return config;
  const next: ConfigValues = { ...config };
  delete next[key];
  return next;
}

function coldModelOptions(models: readonly AntigravityCliModelOption[], liveMode: SessionConfigOption | null): SessionConfigOption[] {
  const option = {
    id: 'model',
    name: 'Model',
    category: 'model',
    type: 'select' as const,
    options: models.map((model) => ({ value: model.id, name: model.label })),
  };
  return [option as SessionConfigOption, coldModeOption(liveMode)];
}

/** Fixed operational token for JSON-RPC `data.details.reason`. Not display copy. */
function catalogQueryReason(failure: AntigravityCliModelsFailure): string {
  switch (failure) {
    case 'auth_required':
    case 'helper_changed':
      return failure;
    case 'home_not_default':
      return 'home_unsupported';
    case 'helper_missing':
    case 'models_unavailable':
    case 'invalid_response':
    case 'query_failed':
    case 'timeout':
    case 'output_limit':
    case 'cancelled':
    case 'cleanup_failed':
    case 'busy':
      return failure;
    default: {
      const exhaustive: never = failure;
      return exhaustive;
    }
  }
}

function requireCatalogTtl(value: number | undefined): number {
  const ttl = value ?? ANTIGRAVITY_COLD_CATALOG_TTL_MS;
  if (!Number.isSafeInteger(ttl) || ttl < 1) {
    throw new ProtocolError('RUNTIME_ERROR', 'Antigravity catalog options are invalid.');
  }
  return ttl;
}

function emptyLog(streamId: string): ReplayLog {
  return { streamId: `replay-${streamId}`, events: [], terminal: [], truncated: false };
}

function logFromReplay(replay: NativeReplay, truncated: boolean): ReplayLog {
  return {
    streamId: replay.streamId,
    events: [...replay.events],
    terminal: replay.events.filter(event => event.method === 'turn.completed')
      .map(event => ({ turnId: event.sourceTurnId, sourceTurnId: event.sourceTurnId })),
    truncated: replay.truncated || truncated,
  };
}

/** A fork child's history: the source's events, relabelled for the child. */
function cloneLog(source: ReplayLog, child: AttachedSession): ReplayLog {
  const streamId = `replay-${child.streamId}`;
  return {
    streamId,
    events: source.events.map(event => ({ ...event, sessionId: child.id, replayStreamId: streamId })),
    terminal: [...source.terminal],
    truncated: source.truncated,
  };
}

/** Drop the oldest whole turns until the log fits the replay bound. */
function trimLog(log: ReplayLog): void {
  let start = 0;
  while (log.events.length - start > MAX_REPLAY_EVENTS) {
    const next = log.events.findIndex((event, index) => index > start && event.method === 'turn.started');
    if (next < 0) break;
    start = next;
  }
  if (start === 0) return;
  const dropped = new Set(log.events.slice(0, start).map(event => event.sourceTurnId));
  log.events = log.events.slice(start).map((event, index) => ({ ...event, sequence: index + 1 }));
  log.terminal = log.terminal.filter(turn => !dropped.has(turn.sourceTurnId) || log.events.some(event => event.sourceTurnId === turn.sourceTurnId));
  log.truncated = true;
}

/** The visible text of a turn's input: typed text and attachment names. */
function inputText(items: readonly PromptItem[]): string {
  return items.map(item => item.type === 'text' ? item.text : `[${item.name}]`).join('\n');
}
