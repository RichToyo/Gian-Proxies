import { randomUUID } from 'node:crypto';
import { isAbsolute } from 'node:path';

import type {
  ContentBlock,
  InitializeResponse,
  ListSessionsRequest,
  ListSessionsResponse,
  LoadSessionRequest,
  McpServer,
  NewSessionResponse,
  PromptResponse,
  RequestPermissionRequest,
  RequestPermissionResponse,
  ResumeSessionRequest,
  SessionConfigOption,
  SessionNotification,
} from '@agentclientprotocol/sdk';

import type {
  AntigravityRuntimeClient,
  AntigravityService,
  AutoAllowPolicy,
  ConfigValues,
  CreateServiceSession,
  NativeHistory,
  InteractionOutcome,
  ResolveTargetOptions,
  RuntimeStopped,
  ServiceEvent,
  ServiceSession,
  SessionState,
  StartServiceTurn,
} from '../contracts.js';
import {
  advertisedModeValues,
  ConfigValidationError,
  defaultTargetThinking,
  hasUsableModelOption,
  restrictLegacyModels,
  validateConfigValues,
} from './catalog.js';
import { AntigravityProxyError, type AntigravityErrorDetails } from './errors.js';
import { normalizeInputItems } from './input.js';
import { HISTORY_UPDATE_KINDS } from './replay.js';

/** No expiry by default: a person answers an approval card whenever they
 *  get to it, as in every other Gian Proxy. An expiry used to tell agy the
 *  permission was cancelled after two minutes, which failed the tool and
 *  ended the turn while the person was away. The card still closes when the
 *  turn is interrupted, the session closes or the runtime ends. A positive
 *  `approvalTimeoutMs` restores an expiry (tests). */
const DEFAULT_APPROVAL_TIMEOUT_MS = 0;
const DEFAULT_CANCEL_TIMEOUT_MS = 10_000;
/** agy ends the superseded prompt at once when it takes a steer; this bounds the wait for that sign. */
const STEER_ACCEPT_WAIT_MS = 15_000;
/** Bounds for the history one `session/load` replays (oldest dropped first). */
const MAX_HISTORY_UPDATES = 200_000;
const MAX_HISTORY_BYTES = 96 * 1024 * 1024;
/** How long closing a Gian session waits for agy to close its own session. */
const NATIVE_CLOSE_WAIT_MS = 3_000;
/** Modes that approve work without asking: agy's own and the generic ACP ones. */
const PERMISSIVE_MODES = new Set(['accept-edits', 'auto', 'auto_edit', 'yolo']);
/** Known agy execution modes (used to distinguish transient cold-start omissions from bogus values). */
const KNOWN_AGY_MODES = new Set(['default', 'accept-edits', 'auto', 'plan']);
const DEFAULT_MAX_SESSIONS = 32;
/** Cold-start hydration bounds for `--process-per-session` workers whose initial network fetches timed out.
 *  agy caches a failed loadCodeAssist attempt for ~10s before retrying, so 16s
 *  comfortably spans one negative-cache window plus the retry round-trip. */
const DEFAULT_COLD_START_MODEL_WAIT_MS = 16_000;
const DEFAULT_COLD_START_MODE_WAIT_MS = 5_000;
const DEFAULT_COLD_START_POLL_INTERVAL_MS = 1_500;
const DEFAULT_COLD_START_MAX_RETRIES = 1;
const DEFAULT_CONFIG_REFRESH_TIMEOUT_MS = 10_000;
/** End-to-end budget for `session.create` (attach + cold-start hydration + config apply).
 *  Stays safely below Host's 30s `PROXY_SESSION_RPC_TIMEOUT_MS` while still allowing
 *  a cold-started `agy` worker to recover from two 10s TLS timeouts (~22s) without
 *  failing after Host timed out and leaving an orphaned session in the shared Proxy. */
const DEFAULT_SESSION_CREATE_TIMEOUT_MS = 26_000;
/** Minimum remaining budget required before starting a fresh-worker cold-start retry. */
const MIN_COLD_START_RETRY_BUDGET_MS = 2_000;
/** Reserve left for post-hydration config resolution/writes so the optional best-effort
 *  mode grace wait never exhausts `createDeadline` on an already-hydrated session. */
const MODE_HYDRATION_DEADLINE_RESERVE_MS = 3_000;
/** Per-native queue. The next update invalidates the stream instead of dropping a prefix. */
export const MAX_BUFFER_PER_NATIVE = 200;
/** Process-wide queue. Overflow invalidates the stream that could not be stored. */
export const MAX_BUFFER_TOTAL = 1_000;
/** Drain iterations. Leftovers invalidate the stream instead of being discarded. */
export const MAX_DRAIN_ROUNDS = 50;

type Phase = 'attaching' | 'flushing' | 'live' | 'dead';
type TurnPhase = 'idle' | 'starting' | 'prompting' | 'cancelling';

interface InternalSession {
  id: string;
  nativeSessionId: string;
  cwd: string;
  state: SessionState;
  activeTurnId: string | null;
  turnSettled: boolean;
  turnPhase: TurnPhase;
  /** True only while this service invocation is inside native cancel. */
  cancelInFlight: boolean;
  /** True once `dispatchPrompt` is invoked, until that native turn is settled. */
  nativePromptLive: boolean;
  phase: Phase;
  generation: number;
  configOptions: SessionConfigOption[];
  lastError: string | null;
  /** Set when a bounded queue invalidates this session. */
  invalidation: AntigravityProxyError | null;
  /** Native prompts of this session, numbered. A steer sends a new prompt
   *  into the running turn and that prompt owns the turn from then on. */
  promptSeq: number;
  promptOwner: number;
  /** The result of the prompt a steer superseded, kept until the steer is
   *  accepted: a refused steer hands the turn back to it. */
  superseded: { seq: number; result?: PromptResponse; error?: unknown } | null;
  supersedeWaiters: Map<number, () => void>;
  /** The steer prompt agy has not accepted yet: its refusal answers the
   *  steer request and does not fail the turn. */
  pendingSteer: number;
  /** Admitted MCP servers for this attachment, re-passed if a parked session wakes via resume. */
  mcpServers: readonly McpServer[];
  /** Monotonic activity sequence for LRU idle hibernation ordering. */
  lastActivitySeq: number;
  /** True when this session's native side was closed at capacity and will auto-resume on demand. */
  parked: boolean;
  /** In-flight park (`session/close`) operation, awaited before wake or close. */
  parking: Promise<void> | null;
  /** In-flight wake (`session/resume`) operation, awaited before turn or close. */
  waking: Promise<void> | null;
  createdAt: string;
  updatedAt: string;
}

interface BufferedUpdate {
  generation: number;
  replay: boolean;
  notification: SessionNotification;
}

interface PendingPermission {
  interactionId: string;
  sessionId: string;
  turnId: string;
  generation: number;
  optionIds: readonly string[];
  settled: boolean;
  resolve: (response: RequestPermissionResponse) => void;
  timer?: ReturnType<typeof setTimeout>;
}

interface NativeHold {
  uncertain: boolean;
}

export interface AntigravityProxyServiceOptions {
  runtime: AntigravityRuntimeClient;
  allowClaude?: boolean;
  approvalTimeoutMs?: number;
  cancelTimeoutMs?: number;
  maxSessions?: number;
  coldStartConfigGuard?: boolean;
  coldStartModelWaitMs?: number;
  coldStartModeWaitMs?: number;
  coldStartPollIntervalMs?: number;
  coldStartMaxRetries?: number;
  configRefreshTimeoutMs?: number;
  sessionCreateTimeoutMs?: number;
  now?: () => Date;
}

/**
 * Gian session lifecycle in front of one shared Antigravity ACP runtime.
 * Native session ids are mapped, never used as Gian ids. `startTurn` returns
 * after `dispatchPrompt` accepts the turn. An unexpected runtime exit marks
 * every affected session stale and does not send the prompt again. Close
 * detaches only after a confirmed native terminal result or a runtime exit.
 * An unconfirmed cancel leaves the session attached. `closeSession` does not
 * stop the shared runtime while another session is live. `close` owns every
 * session: it always attempts a bounded runtime stop and reports cleanup
 * failures. `close` rejects later admission for this service instance.
 * `closeSession` does not: after one session closes, another may be created.
 * After the last live session stops the runtime, a later create or list
 * starts a new generation without resending old prompts. A buffer overflow
 * that drops a live prompt sends one bounded `session/cancel` for that native
 * id, keeps the id uncertain, and does not invent a terminal result. A late
 * cancel timeout or rejection is ignored once that runtime generation is gone.
 */
export class AntigravityProxyService implements AntigravityService {
  private readonly runtime: AntigravityRuntimeClient;
  private readonly allowClaude: boolean;
  private readonly approvalTimeoutMs: number;
  private readonly cancelTimeoutMs: number;
  private readonly maxSessions: number;
  private readonly coldStartConfigGuard: boolean | undefined;
  private readonly coldStartModelWaitMs: number;
  private readonly coldStartModeWaitMs: number;
  private readonly coldStartPollIntervalMs: number;
  private readonly coldStartMaxRetries: number;
  private readonly configRefreshTimeoutMs: number;
  private readonly sessionCreateTimeoutMs: number;
  private readonly now: () => Date;
  private sink: ((event: ServiceEvent) => void) | null = null;
  private autoAllow: AutoAllowPolicy | null = null;
  private pinnedChecker: ((sessionId: string) => boolean) | null = null;
  private readonly sessions = new Map<string, InternalSession>();
  /** Live Gian owner, or `retained:<nativeId>` when native close was not confirmed. */
  private readonly nativeOwners = new Map<string, string>();
  private readonly retained = new Map<string, NativeHold>();
  private reservations = 0;
  private activitySeq = 0;
  private stopUncertain = false;
  private readonly buffers = new Map<string, BufferedUpdate[]>();
  private readonly overflowed = new Set<string>();
  private bufferTotal = 0;
  private readonly pendingReplay = new Set<string>();
  /** History being replayed by a `session/load` that asked to keep it. */
  private readonly historyCollectors = new Map<string, NativeHistory & { bytes: number }>();
  /** Collected histories waiting for `takeHistory`, by Gian session id. */
  private readonly histories = new Map<string, NativeHistory>();
  private readonly permissions = new Map<string, PendingPermission>();
  private readonly turnWaiters = new Map<string, Array<() => void>>();
  private readonly configUpdateWaiters = new Map<string, Array<() => void>>();
  private permissionSeq = 0;
  private generation = 0;
  private ready = false;
  private runtimeStopped = false;
  private runtimeStopSeen = false;
  private acceptUpdates = false;
  private stopInFlight: Promise<void> | null = null;
  /** Stays set after `close` begins. `closeSession` does not set it. */
  private admissionClosed = false;
  /** Native ids whose lost prompt already received one bounded cancel. */
  private readonly lostCancels = new Set<string>();

  constructor(options: AntigravityProxyServiceOptions) {
    this.runtime = options.runtime;
    this.allowClaude = options.allowClaude ?? false;
    this.approvalTimeoutMs = finiteDuration(options.approvalTimeoutMs, DEFAULT_APPROVAL_TIMEOUT_MS, 'approvalTimeoutMs');
    this.cancelTimeoutMs = finiteDuration(options.cancelTimeoutMs, DEFAULT_CANCEL_TIMEOUT_MS, 'cancelTimeoutMs');
    this.maxSessions = positiveInteger(options.maxSessions, DEFAULT_MAX_SESSIONS, 'maxSessions');
    this.coldStartConfigGuard = options.coldStartConfigGuard;
    this.coldStartModelWaitMs = finiteDuration(
      options.coldStartModelWaitMs, DEFAULT_COLD_START_MODEL_WAIT_MS, 'coldStartModelWaitMs',
    );
    this.coldStartModeWaitMs = finiteDuration(
      options.coldStartModeWaitMs, DEFAULT_COLD_START_MODE_WAIT_MS, 'coldStartModeWaitMs',
    );
    this.coldStartPollIntervalMs = positiveInteger(
      options.coldStartPollIntervalMs, DEFAULT_COLD_START_POLL_INTERVAL_MS, 'coldStartPollIntervalMs',
    );
    this.coldStartMaxRetries = nonNegativeInteger(
      options.coldStartMaxRetries, DEFAULT_COLD_START_MAX_RETRIES, 'coldStartMaxRetries',
    );
    this.configRefreshTimeoutMs = finiteDuration(
      options.configRefreshTimeoutMs, DEFAULT_CONFIG_REFRESH_TIMEOUT_MS, 'configRefreshTimeoutMs',
    );
    this.sessionCreateTimeoutMs = finiteDuration(
      options.sessionCreateTimeoutMs, DEFAULT_SESSION_CREATE_TIMEOUT_MS, 'sessionCreateTimeoutMs',
    );
    this.now = options.now ?? (() => new Date());
    this.runtime.setPermissionHandler((request) => this.onPermission(request));
    this.runtime.on('sessionUpdate', (notification) => this.onSessionUpdate(notification));
    this.runtime.on('runtimeStopped', (event) => this.onRuntimeStopped(event));
  }

  setEventSink(sink: (event: ServiceEvent) => void): void {
    this.sink = sink;
  }

  setAutoAllow(policy: AutoAllowPolicy | null): void {
    this.autoAllow = policy;
  }

  setPinnedChecker(checker: ((sessionId: string) => boolean) | null): void {
    this.pinnedChecker = checker;
  }

  async initialize(): Promise<InitializeResponse> {
    this.assertAdmitting();
    if (!this.ready || this.runtimeStopped) {
      // A stopped runtime is reusable. Bump past the previous generation so
      // its buffered updates cannot be drained into the new process. Stale
      // and closed sessions stay as they are; nothing is dispatched again.
      if (this.generation === 0 || this.runtimeStopped) this.generation += 1;
      this.clearBuffers();
      this.pendingReplay.clear();
      this.runtimeStopped = false;
      this.runtimeStopSeen = false;
      this.acceptUpdates = false;
    }
    let response: InitializeResponse;
    try {
      response = await this.runtime.ensureStarted();
    } catch (error) {
      this.ready = false;
      this.acceptUpdates = false;
      throw wrapRuntime(error, 'Runtime failed to start.');
    }
    if (this.admissionClosed || this.runtimeStopped) {
      this.ready = false;
      this.acceptUpdates = false;
      if (this.admissionClosed) {
        // ensureStarted already returned. Do not claim that no runtime exists.
        throw this.error(
          'RUNTIME_UNAVAILABLE',
          'Admission is retired. The runtime start is uncertain and was not resent.',
          false,
          { resent: false, uncertain: true },
        );
      }
      throw this.error(
        'RUNTIME_UNAVAILABLE',
        'Runtime exited during initialize. No prompt was sent.',
        true,
        { resent: false },
      );
    }
    this.runtime.setPermissionHandler((request) => this.onPermission(request));
    this.ready = true;
    this.acceptUpdates = true;
    return response;
  }

  async createSession(params: CreateServiceSession, resolveTargetOptions?: ResolveTargetOptions): Promise<ServiceSession> {
    this.assertAdmitting();
    await this.ensureRuntime();
    this.assertAdmitting();
    const sessionId = requireText(params.sessionId, 'sessionId');
    const cwd = requireCwd(params.cwd);
    const existing = this.sessions.get(sessionId);
    if (existing && existing.phase !== 'dead') {
      throw this.error('CONFLICT', `Session ${sessionId} is already attached.`, false, { sessionId });
    }
    if (existing) this.sessions.delete(sessionId);
    const restoring = params.nativeSessionId !== undefined;
    const nativeSessionId = restoring ? requireText(params.nativeSessionId, 'nativeSessionId') : '';
    if (params.resumeMode !== undefined && params.resumeMode !== 'load' && params.resumeMode !== 'resume') {
      throw this.error('CONFIG_VALUE_INVALID', 'resumeMode must be "load" or "resume".', false);
    }
    if (params.resumeMode !== undefined && !restoring) {
      throw this.error('CONFIG_VALUE_INVALID', 'resumeMode requires an exact nativeSessionId.', false);
    }
    const forking = params.forkFromNativeSessionId !== undefined;
    const forkFrom = forking ? requireText(params.forkFromNativeSessionId, 'forkFromNativeSessionId') : '';
    if (forking && restoring) {
      throw this.error('CONFIG_VALUE_INVALID', 'A fork creates a new native session; it cannot also resume one.', false);
    }
    if (forking) this.assertForkSourceIdle(forkFrom);
    assertMcpServers(params.mcpServers);
    const mode = params.resumeMode ?? (restoring ? 'load' : undefined);
    const session = this.blankSession(sessionId, cwd, params.mcpServers ?? []);
    this.sessions.set(sessionId, session);
    const attachState = { reservedNew: false, ownedNative: false, timedOutInAttach: false };
    const attachParams = {
      sessionId,
      cwd,
      restoring,
      nativeSessionId,
      mode,
      collectHistory: params.collectHistory === true,
      forking,
      forkFrom,
      mcpServers: params.mcpServers,
    };
    const createDeadline = this.sessionCreateTimeoutMs > 0
      ? Date.now() + this.sessionCreateTimeoutMs
      : null;
    try {
      const responseConfig = await this.attachNative(session, attachParams, attachState, createDeadline);
      this.assertAttachCurrent(session);
      this.adoptConfigOptions(session, responseConfig ?? []);
      this.drainAttach(session);
      this.assertAttachCurrent(session);
      await this.hydrateColdStartConfig(session, attachParams, attachState, params.config, createDeadline);
      this.assertAttachCurrent(session);
      // Options exist only after the native create/load/resume response.
      const config = { ...params.config };
      // New sessions start conservatively; resume and fork keep the native mode.
      if (!restoring && !forking && !Object.hasOwn(config, 'mode') && session.configOptions.some(option => (
        option.id === 'mode' && option.type === 'select'
        && (PERMISSIVE_MODES.has(String(option.currentValue))
          || option.options.some(choice => 'value' in choice && choice.value === 'default'))
      ))) config.mode = 'default';
      const native = session.configOptions;
      const target = resolveTargetOptions
        ? await this.awaitWithinCreateDeadline(resolveTargetOptions(native, config), createDeadline)
        : native;
      this.assertAttachCurrent(session);
      if (target === native) await this.applyStringConfig(session, config);
      else await this.applyStringConfig(session, defaultTargetThinking(target, config), target);
      this.assertAttachCurrent(session);
      this.drainAttach(session);
      this.assertAttachCurrent(session);
      this.assertAdmitting();
      session.phase = 'live';
      session.state = 'idle';
      session.lastActivitySeq = ++this.activitySeq;
      session.updatedAt = this.timestamp();
      const snapshot = this.snapshot(session);
      this.emit({ kind: 'session.changed', session: snapshot });
      return snapshot;
    } catch (error) {
      const proxyError = error instanceof AntigravityProxyError
        ? error
        : wrapRuntime(error, 'Native session attach failed.');
      const enriched = annotateNative(proxyError, session.nativeSessionId);
      if (this.runtimeStopped || isDead(session)) throw enriched;
      // If we timed out while the native attach RPC itself was still pending,
      // the late-settlement handler closes the native session once agy finishes
      // opening it; skip closeNative here so we do not stall an extra 3s.
      const nativeClosed = !attachState.timedOutInAttach && attachState.ownedNative && session.nativeSessionId
        ? await this.closeNative(session)
        : false;
      this.abandonCreate(session, attachState.reservedNew, attachState.ownedNative, nativeClosed);
      throw enriched;
    }
  }

  getSession(sessionId: string): ServiceSession {
    const session = this.sessions.get(sessionId);
    if (!session) {
      throw this.error('SESSION_NOT_FOUND', `Session ${sessionId} is not attached.`, false, { sessionId });
    }
    return this.snapshot(session);
  }

  /**
   * Ask the live worker for its current `configOptions` using a bounded,
   * side-effect-free probe (or wake a parked session via `session/resume`).
   * Used to self-heal stale cold-start snapshots once background model or
   * experiment fetches finish.
   */
  async refreshSessionConfig(sessionId: string): Promise<ServiceSession> {
    this.assertAdmitting();
    const session = this.requireOperable(sessionId);
    if (session.activeTurnId !== null || session.state === 'running' || session.state === 'waiting_interaction') {
      return this.snapshot(session);
    }
    if (session.parked) {
      await this.ensureNativeLive(session);
      return this.snapshot(session);
    }
    await this.probeConfigOptions(session);
    return this.snapshot(session);
  }

  async startTurn(params: StartServiceTurn): Promise<{ turnId: string }> {
    this.assertAdmitting();
    const session = this.requireOperable(params.sessionId);
    const turnId = requireText(params.turnId, 'turnId');
    const prompt = normalizeInputItems(params.prompt);
    if (session.activeTurnId !== null || session.state === 'running' || session.state === 'waiting_interaction') {
      throw this.error('SESSION_BUSY', `Session ${session.id} already has an active turn.`, true, {
        sessionId: session.id,
        turnId: session.activeTurnId,
      });
    }
    session.activeTurnId = turnId;
    session.turnSettled = false;
    session.turnPhase = 'starting';
    session.state = 'running';
    session.lastActivitySeq = ++this.activitySeq;
    session.updatedAt = this.timestamp();
    try {
      await this.ensureNativeLive(session, params.config !== undefined && Object.hasOwn(params.config, 'mode'));
      this.assertTurnCurrent(session, turnId);
      this.assertAdmitting();
      try {
        await this.applyStringConfig(session, params.config, params.targetOptions);
      } catch (error) {
        if (!this.shouldRefreshConfigOnTurnError(session.configOptions, params.config, error)) throw error;
        const refreshed = await this.probeConfigOptions(session);
        this.assertTurnCurrent(session, turnId);
        this.assertAdmitting();
        await this.applyStringConfig(session, params.config, refreshed ? undefined : params.targetOptions);
      }
      this.assertTurnCurrent(session, turnId);
      this.assertAdmitting();
      session.nativePromptLive = true;
      const seq = ++session.promptSeq;
      session.promptOwner = seq;
      session.superseded = null;
      const dispatched = await this.runtime.dispatchPrompt({
        sessionId: session.nativeSessionId,
        prompt,
      });
      // Attach before any later refusal. A cancellation or exit race can
      // reject this promise after dispatch returns, and that rejection must
      // stay observed even when startTurn throws.
      this.watchPrompt(dispatched.response, session.id, turnId, seq);
      if (this.admissionClosed) {
        this.cancelLostPrompt(session.nativeSessionId);
        throw this.error(
          'RUNTIME_UNAVAILABLE',
          'Admission is retired. The dispatched turn is uncertain and was not resent.',
          false,
          { sessionId: session.id, turnId, resent: false, uncertain: true },
        );
      }
      if (isDead(session) && !this.runtimeStopped) {
        throw this.invalidationError(session, 'The turn was invalidated before it was accepted. The prompt was not resent.');
      }
      if (session.turnSettled || isDead(session) || this.runtimeStopped) {
        throw this.error(
          'RUNTIME_UNAVAILABLE',
          'Runtime exited before the turn was accepted. The prompt was not resent.',
          true,
          { sessionId: session.id, turnId, resent: false },
        );
      }
      this.emit({ kind: 'turn.started', sessionId: session.id, turnId });
      this.emit({ kind: 'session.changed', session: this.snapshot(session) });
      // Interrupt during dispatch already moved the turn to cancelling.
      // Promoting it back to prompting would open another approval wait.
      if ((session.turnPhase as TurnPhase) !== 'cancelling') session.turnPhase = 'prompting';
      this.drainTurnUpdates(session);
      if (isDead(session) || this.overflowed.has(session.nativeSessionId)) {
        throw this.invalidationError(session, 'Turn updates were invalidated. The prompt was not resent.');
      }
      return { turnId };
    } catch (error) {
      const proxyError = error instanceof AntigravityProxyError
        ? error
        : wrapRuntime(error, 'The turn was not dispatched.');
      this.rollbackUnstartedTurn(session, turnId);
      throw proxyError;
    }
  }

  async interruptTurn(sessionId: string, turnId?: string): Promise<void> {
    const session = this.requireKnown(sessionId);
    if (session.state === 'closed') {
      throw this.error('SESSION_CLOSED', `Session ${sessionId} is closed.`, false, { sessionId });
    }
    if (session.state === 'stale' || isDead(session)) {
      throw this.error('SESSION_STALE', `Session ${sessionId} is stale.`, true, { sessionId });
    }
    if (session.activeTurnId === null || session.turnSettled) {
      if (turnId !== undefined) {
        throw this.error('TURN_NOT_FOUND', `Turn ${turnId} is not active.`, false, { sessionId, turnId });
      }
      return;
    }
    if (turnId !== undefined && turnId !== session.activeTurnId) {
      throw this.error('TURN_NOT_FOUND', `Turn ${turnId} is not the active turn.`, false, {
        sessionId,
        turnId,
        activeTurnId: session.activeTurnId,
      });
    }
    const activeTurnId = session.activeTurnId;
    if (!session.cancelInFlight) {
      session.cancelInFlight = true;
      session.turnPhase = 'cancelling';
      session.updatedAt = this.timestamp();
      this.settleTurnPermissions(session, activeTurnId, 'cancelled');
      if (session.state === 'waiting_interaction' && !session.turnSettled) {
        session.state = 'running';
        this.emit({ kind: 'session.changed', session: this.snapshot(session) });
      }
      try {
        await this.runtime.cancel(session.nativeSessionId);
      } catch (error) {
        session.cancelInFlight = false;
        if (this.runtimeStopped || isDead(session) || session.turnSettled) return;
        throw wrapRuntime(error, 'Native cancel failed.');
      }
    }
    try {
      const finished = await this.waitForTurn(session.id, activeTurnId);
      if (!finished) {
        throw this.error(
          'RUNTIME_ERROR',
          'Cancel timed out before the native turn reached a terminal result. The turn was not marked cancelled and the prompt was not resent.',
          true,
          { sessionId, turnId: activeTurnId, resent: false },
        );
      }
    } finally {
      session.cancelInFlight = false;
    }
  }

  respondPermission(params: {
    sessionId: string;
    interactionId: string;
    optionId?: string;
    cancelled?: boolean;
  }): void {
    const pending = this.permissions.get(params.interactionId);
    if (!pending || pending.settled || pending.sessionId !== params.sessionId || pending.generation !== this.generation) {
      throw this.error('INTERACTION_NOT_FOUND', 'The permission request is unknown, expired, or belongs to another session.', false, {
        sessionId: params.sessionId,
        interactionId: params.interactionId,
      });
    }
    const session = this.sessions.get(params.sessionId);
    if (!session || session.activeTurnId !== pending.turnId || isDead(session)) {
      throw this.error('INTERACTION_NOT_FOUND', 'The permission request is no longer active for this turn.', false, {
        sessionId: params.sessionId,
        interactionId: params.interactionId,
      });
    }
    if (params.cancelled === true || params.optionId === undefined) {
      this.settlePermission(pending, 'cancelled', cancelledPermission());
      return;
    }
    if (!pending.optionIds.includes(params.optionId)) {
      throw this.error('INTERACTION_ACTION_NOT_FOUND', `Permission option "${params.optionId}" was not advertised for this request.`, false, {
        sessionId: params.sessionId,
        interactionId: params.interactionId,
        optionId: params.optionId,
      });
    }
    this.settlePermission(pending, 'submitted', {
      outcome: { outcome: 'selected', optionId: params.optionId },
    });
  }

  async closeSession(sessionId: string): Promise<void> {
    const session = this.sessions.get(sessionId);
    if (!session) {
      throw this.error('SESSION_NOT_FOUND', `Session ${sessionId} is not attached.`, false, { sessionId });
    }
    if (session.state === 'closed') {
      if (this.liveCount() === 0) await this.stopRuntime();
      return;
    }
    if (session.phase !== 'dead' && session.activeTurnId !== null && !session.turnSettled) {
      try {
        await this.interruptTurn(sessionId, session.activeTurnId);
      } catch (error) {
        if (this.runtimeStopped || isDead(session)) {
          // Runtime exit is a real terminal boundary and may detach below.
        } else {
          this.markCancelUnconfirmed(session, error);
          throw error;
        }
      }
    }
    if (
      session.phase !== 'dead'
      && !this.runtimeStopped
      && session.activeTurnId !== null
      && !session.turnSettled
    ) {
      const error = this.error(
        'RUNTIME_ERROR',
        'Close rejected because the native turn has not reached a terminal result. The session stays attached and the prompt was not resent.',
        true,
        { sessionId, turnId: session.activeTurnId, resent: false },
      );
      this.markCancelUnconfirmed(session, error);
      throw error;
    }
    if (session.parking) await session.parking;
    if (session.waking) await session.waking.catch(() => undefined);
    if ((session.state as SessionState) !== 'closed') {
      const nativeClosed = session.parked ? true : await this.closeNative(session);
      this.detach(session, false, nativeClosed);
    }
    if (this.liveCount() === 0) await this.stopRuntime();
  }

  /**
   * Tell agy the session is closed so it stops that session's subagents and
   * background work (agy 1.5.10+). Returns true only when the runtime
   * confirmed ACP `session/close` within the bounded wait. The native
   * session stays on disk, so the conversation can be resumed later.
   */
  private async closeNative(session: InternalSession): Promise<boolean> {
    const nativeId = session.nativeSessionId;
    if (!nativeId || session.phase === 'dead' || this.runtimeStopped) return false;
    let timer: NodeJS.Timeout | undefined;
    try {
      const closed = await Promise.race([
        this.runtime.closeSession(nativeId),
        new Promise<false>((resolve) => { timer = setTimeout(() => resolve(false), NATIVE_CLOSE_WAIT_MS); timer.unref?.(); }),
      ]);
      return closed === true;
    } catch {
      // agy already ended it, or the runtime is going away; detach regardless.
      return false;
    } finally {
      if (timer) clearTimeout(timer);
    }
  }

  /** Stops the agy process when no session is attached to it (after a
   *  failed attach). A later create starts it again. */
  async releaseIdle(): Promise<void> {
    if (this.admissionClosed || this.liveCount() > 0) return;
    await this.stopRuntime();
  }

  async listNativeSessions(params?: ListSessionsRequest): Promise<ListSessionsResponse> {
    this.assertAdmitting();
    await this.ensureRuntime();
    this.assertAdmitting();
    return this.runtime.listSessions(params);
  }

  async close(): Promise<void> {
    this.admissionClosed = true;
    const failures: unknown[] = [];
    try {
      for (const id of [...this.sessions.keys()]) {
        try {
          await this.closeSession(id);
        } catch (error) {
          failures.push(error);
        }
      }
    } finally {
      try {
        await this.stopRuntime();
      } catch (error) {
        failures.push(error);
      }
    }
    if (failures.length > 0) throw this.shutdownFailure(failures);
  }

  async approveRelayCall(id: string, tool: string, args: unknown, signal: AbortSignal): Promise<boolean> {
    const session = this.sessions.get(id);
    if (!session || signal.aborted) return false;
    const response = await this.openPermission({
      sessionId: session.nativeSessionId, toolCall: { toolCallId: randomUUID(), title: 'Run ' + tool, kind: 'other', rawInput: args },
      options: [{ optionId: 'allow', kind: 'allow_once', name: 'Allow once' }, { optionId: 'deny', kind: 'reject_once', name: 'Deny' }],
    }, signal);
    return !signal.aborted && response.outcome.outcome === 'selected' && response.outcome.optionId === 'allow';
  }

  private onPermission(request: RequestPermissionRequest): Promise<RequestPermissionResponse> {
    try {
      return this.openPermission(request);
    } catch {
      return Promise.resolve(cancelledPermission());
    }
  }

  private autoAllows(sessionId: string, request: RequestPermissionRequest): boolean {
    try {
      return this.autoAllow?.(sessionId, request) === true;
    } catch {
      return false;
    }
  }

  /** Registers the pending request and returns its promise. Does not call the runtime. */
  private openPermission(request: RequestPermissionRequest, relaySignal?: AbortSignal): Promise<RequestPermissionResponse> {
    const nativeId = typeof request.sessionId === 'string' ? request.sessionId : '';
    const session = nativeId ? this.findLiveNative(nativeId) : null;
    const optionIds = Array.isArray(request.options)
      ? request.options.map((option) => option.optionId)
      : [];
    const turnId = session?.activeTurnId;
    const acceptable = session
      && session.generation === this.generation
      && (session.turnPhase === 'starting' || session.turnPhase === 'prompting')
      && turnId
      && optionIds.length > 0
      && optionIds.every((id) => typeof id === 'string' && id.length > 0)
      && new Set(optionIds).size === optionIds.length;
    if (!acceptable || !session || !turnId) return Promise.resolve(cancelledPermission());
    const once = request.options.find((option) => option.kind === 'allow_once');
    if (!relaySignal && once && this.autoAllows(session.id, request)) {
      return Promise.resolve({ outcome: { outcome: 'selected', optionId: once.optionId } });
    }
    const interactionId = `perm:${session.id}:${turnId}:${++this.permissionSeq}`;
    return new Promise((resolve) => {
      const pending: PendingPermission = {
        interactionId,
        sessionId: session.id,
        turnId,
        generation: session.generation,
        optionIds,
        settled: false,
        resolve,
      };
      this.permissions.set(interactionId, pending);
      if (relaySignal) {
        const abort = () => this.settlePermission(pending, 'cancelled', cancelledPermission());
        pending.resolve = value => { relaySignal.removeEventListener('abort', abort); resolve(value); };
        relaySignal.addEventListener('abort', abort, { once: true });
      }
      session.state = 'waiting_interaction';
      session.updatedAt = this.timestamp();
      this.emit({
        kind: 'permission.requested',
        sessionId: session.id,
        turnId,
        interactionId,
        request,
      });
      this.emit({ kind: 'session.changed', session: this.snapshot(session) });
      if (pending.settled || this.approvalTimeoutMs <= 0) return;
      const timer = setTimeout(() => {
        this.settlePermission(pending, 'expired', cancelledPermission());
      }, this.approvalTimeoutMs);
      unrefTimer(timer);
      pending.timer = timer;
    });
  }

  private onSessionUpdate(notification: SessionNotification): void {
    if (!this.acceptUpdates || this.runtimeStopped || this.generation === 0) return;
    const nativeId = notification.sessionId;
    if (typeof nativeId !== 'string' || nativeId.length === 0) return;
    const isConfigUpdate = notification.update.sessionUpdate === 'config_option_update';
    const session = this.findLiveNative(nativeId);
    if (session && (session.generation !== this.generation || session.parked)) return;
    if (session && session.generation === this.generation && session.phase === 'live') {
      if (session.turnPhase === 'starting') {
        this.pushBuffer(nativeId, { generation: this.generation, replay: false, notification });
        if (isConfigUpdate) this.notifyConfigWaiters(nativeId);
        return;
      }
      this.publishUpdate(session, notification, false);
      if (isConfigUpdate) this.notifyConfigWaiters(nativeId);
      return;
    }
    const collector = this.pendingReplay.has(nativeId) ? this.historyCollectors.get(nativeId) : undefined;
    if (collector && HISTORY_UPDATE_KINDS.has(String(notification.update.sessionUpdate))) {
      this.collectHistory(collector, notification);
      return;
    }
    this.pushBuffer(nativeId, {
      generation: this.generation,
      replay: this.pendingReplay.has(nativeId),
      notification,
    });
    if (isConfigUpdate) this.notifyConfigWaiters(nativeId);
  }

  /** Keep a replayed update; past the bound, drop the oldest ones. */
  private collectHistory(collector: NativeHistory & { bytes: number }, notification: SessionNotification): void {
    collector.notifications.push(notification);
    collector.bytes += JSON.stringify(notification.update).length;
    if (collector.notifications.length <= MAX_HISTORY_UPDATES && collector.bytes <= MAX_HISTORY_BYTES) return;
    const drop = Math.max(1, Math.ceil(collector.notifications.length / 10));
    for (const removed of collector.notifications.splice(0, drop)) {
      collector.bytes -= JSON.stringify(removed.update).length;
    }
    collector.truncated = true;
  }

  /** A fork copies a settled conversation: never one with a turn running. */
  private assertForkSourceIdle(nativeId: string): InternalSession {
    const source = this.findLiveNative(nativeId);
    if (!source || isDead(source)) {
      throw this.error('SESSION_NOT_FOUND', 'The session to fork is not attached.', false);
    }
    if (source.activeTurnId !== null || source.state === 'running' || source.state === 'waiting_interaction') {
      throw this.error('SESSION_BUSY', 'Fork requires an idle session.', true, { sessionId: source.id });
    }
    return source;
  }

  takeHistory(sessionId: string): NativeHistory | null {
    const history = this.histories.get(sessionId) ?? null;
    this.histories.delete(sessionId);
    return history;
  }

  private onRuntimeStopped(event: RuntimeStopped): void {
    if (this.runtimeStopSeen) return;
    this.runtimeStopSeen = true;
    this.runtimeStopped = true;
    this.ready = false;
    this.acceptUpdates = false;
    this.generation += 1;
    this.clearBuffers();
    this.pendingReplay.clear();
    this.lostCancels.clear();
    this.reservations = 0;
    this.stopUncertain = false;
    const message = unexpectedExitMessage(event);
    for (const pending of [...this.permissions.values()]) {
      this.settlePermission(pending, 'runtime_ended', cancelledPermission(), true);
    }
    for (const session of this.sessions.values()) {
      session.parked = false;
      session.parking = null;
      session.waking = null;
      if (session.state === 'closed') continue;
      const turnId = session.activeTurnId;
      if (turnId && !session.turnSettled) {
        session.turnSettled = true;
        session.activeTurnId = null;
        session.turnPhase = 'idle';
        session.cancelInFlight = false;
        const error = this.error(
          'RUNTIME_ERROR',
          'Turn result is uncertain because the Antigravity runtime exited. The prompt was not resent.',
          false,
          { sessionId: session.id, turnId, uncertain: true, resent: false },
        );
        session.lastError = error.message;
        this.emit({ kind: 'turn.failed', sessionId: session.id, turnId, error });
        this.notifyTurnWaiter(session.id, turnId);
      }
      session.phase = 'dead';
      session.state = 'stale';
      session.lastError = message;
      session.activeTurnId = null;
      session.updatedAt = this.timestamp();
      this.emit({ kind: 'session.changed', session: this.snapshot(session) });
    }
    this.retained.clear();
    this.nativeOwners.clear();
    this.notifyAllWaiters();
    this.notifyAllConfigWaiters();
    this.emit({ kind: 'runtime.stopped', event });
  }

  private watchPrompt(response: Promise<PromptResponse>, sessionId: string, turnId: string, seq: number): void {
    const settle = (outcome: { result?: PromptResponse; error?: unknown }) => {
      const session = this.sessions.get(sessionId);
      if (session && session.activeTurnId === turnId && session.pendingSteer === seq && outcome.error !== undefined) return;
      if (session && session.activeTurnId === turnId && session.promptOwner !== seq) {
        // A steer took the turn over: agy ends the prompt it supersedes as
        // soon as it takes the new one. That end is not the turn's.
        session.superseded = { seq, ...outcome };
        session.supersedeWaiters.get(seq)?.();
        session.supersedeWaiters.delete(seq);
        return;
      }
      if (outcome.error !== undefined) this.failTurn(sessionId, turnId, outcome.error, false);
      else this.completeTurn(sessionId, turnId, outcome.result!);
    };
    void response.then(
      (result) => { settle({ result }); },
      (error: unknown) => { settle({ error }); },
    ).catch(() => undefined);
  }

  /**
   * Steer the running turn: agy takes a new prompt into a running prompt by
   * ending that prompt and continuing its work with the new message, so the
   * new prompt owns the turn and its end is the turn's end. agy refuses a new
   * prompt while it waits for an approval answer; so does this.
   */
  async steerTurn(params: { sessionId: string; turnId: string; prompt: readonly unknown[] }): Promise<void> {
    this.assertAdmitting();
    const session = this.requireOperable(params.sessionId);
    const turnId = requireText(params.turnId, 'turnId');
    if (session.activeTurnId !== turnId || session.turnSettled) {
      throw this.error('TURN_NOT_FOUND', `Turn ${turnId} is not active.`, false, { sessionId: session.id, turnId });
    }
    if (session.turnPhase !== 'prompting' || session.cancelInFlight) {
      throw this.error('SESSION_BUSY', 'The turn is starting or stopping; send the message again in a moment.', true,
        { sessionId: session.id, turnId });
    }
    if ([...this.permissions.values()].some((pending) => pending.sessionId === session.id && !pending.settled)) {
      throw this.error('SESSION_BUSY', 'agy is waiting for an answer to an approval card. Answer it, then send the message again.', true,
        { sessionId: session.id, turnId });
    }
    const prompt = normalizeInputItems(params.prompt);
    const previous = session.promptOwner;
    const seq = ++session.promptSeq;
    const superseded = new Promise<void>((resolve) => { session.supersedeWaiters.set(previous, resolve); });
    session.promptOwner = seq;
    session.pendingSteer = seq;
    let dispatched: { response: Promise<PromptResponse> };
    try {
      dispatched = await this.runtime.dispatchPrompt({ sessionId: session.nativeSessionId, prompt });
    } catch (error) {
      session.pendingSteer = 0;
      this.refuseSteer(session, turnId, previous);
      throw wrapRuntime(error, 'agy did not take the message. It was not sent.');
    }
    this.watchPrompt(dispatched.response, session.id, turnId, seq);
    const refused = dispatched.response.then(() => null, (error: unknown) => error);
    const outcome = await Promise.race([
      superseded.then(() => 'accepted' as const),
      refused.then((error) => (error === null ? 'accepted' as const : { error })),
      new Promise<'accepted'>((resolve) => { unrefTimer(setTimeout(() => resolve('accepted'), STEER_ACCEPT_WAIT_MS)); }),
    ]);
    session.supersedeWaiters.delete(previous);
    if (session.pendingSteer === seq) session.pendingSteer = 0;
    if (outcome !== 'accepted' && session.promptOwner === seq && session.activeTurnId === turnId) {
      this.refuseSteer(session, turnId, previous);
      throw wrapRuntime(outcome.error, 'agy did not take the message. It was not sent.');
    }
  }

  /** A refused steer hands the turn back to the prompt it would have superseded. */
  private refuseSteer(session: InternalSession, turnId: string, previous: number): void {
    session.supersedeWaiters.delete(previous);
    if (session.promptOwner === previous || session.activeTurnId !== turnId) return;
    session.promptOwner = previous;
    const ended = session.superseded;
    session.superseded = null;
    if (ended?.seq !== previous) return;
    if (ended.error !== undefined) this.failTurn(session.id, turnId, ended.error, false);
    else if (ended.result) this.completeTurn(session.id, turnId, ended.result);
  }

  private completeTurn(sessionId: string, turnId: string, response: PromptResponse): void {
    const session = this.sessions.get(sessionId);
    if (!session || session.activeTurnId !== turnId || session.turnSettled) return;
    if (this.runtimeStopped || isDead(session) || session.generation !== this.generation) {
      this.failTurn(sessionId, turnId, this.error(
        'RUNTIME_ERROR',
        'Turn result is uncertain because the session is no longer live. The prompt was not resent.',
        false,
        { sessionId, turnId, uncertain: true, resent: false },
      ), true);
      return;
    }
    session.turnSettled = true;
    this.settleTurnPermissions(session, turnId, 'turn_ended');
    session.activeTurnId = null;
    session.turnPhase = 'idle';
    session.cancelInFlight = false;
    session.nativePromptLive = false;
    session.state = 'idle';
    session.lastError = null;
    session.lastActivitySeq = ++this.activitySeq;
    session.updatedAt = this.timestamp();
    this.emit({ kind: 'turn.completed', sessionId, turnId, response });
    this.emit({ kind: 'session.changed', session: this.snapshot(session) });
    this.notifyTurnWaiter(sessionId, turnId);
  }

  private failTurn(sessionId: string, turnId: string, error: unknown, uncertain: boolean): void {
    const session = this.sessions.get(sessionId);
    if (!session || session.activeTurnId !== turnId || session.turnSettled) return;
    session.turnSettled = true;
    this.settleTurnPermissions(session, turnId, uncertain ? 'runtime_ended' : 'turn_ended');
    session.activeTurnId = null;
    session.turnPhase = 'idle';
    session.cancelInFlight = false;
    session.nativePromptLive = false;
    const proxyError = uncertain
      ? (error instanceof AntigravityProxyError ? error : this.error(
        'RUNTIME_ERROR',
        'Turn result is uncertain. The prompt was not resent.',
        false,
        { sessionId, turnId, uncertain: true, resent: false },
      ))
      : (error instanceof AntigravityProxyError ? error : wrapRuntime(error, 'The native turn failed. The prompt was not resent.'));
    session.lastError = proxyError.message;
    session.state = isDead(session) || this.runtimeStopped ? 'stale' : 'error';
    session.lastActivitySeq = ++this.activitySeq;
    session.updatedAt = this.timestamp();
    this.emit({ kind: 'turn.failed', sessionId, turnId, error: proxyError });
    this.emit({ kind: 'session.changed', session: this.snapshot(session) });
    this.notifyTurnWaiter(sessionId, turnId);
  }

  private rollbackUnstartedTurn(session: InternalSession, turnId: string): void {
    if (session.activeTurnId !== turnId || session.turnSettled) return;
    session.turnSettled = true;
    session.activeTurnId = null;
    session.turnPhase = 'idle';
    session.cancelInFlight = false;
    session.nativePromptLive = false;
    if (session.phase === 'live' && !this.runtimeStopped && !this.admissionClosed) session.state = 'idle';
    session.updatedAt = this.timestamp();
    if (session.nativeSessionId) this.takeBuffer(session.nativeSessionId, session.generation);
    this.settleTurnPermissions(session, turnId, 'turn_ended');
    this.notifyTurnWaiter(session.id, turnId);
  }

  private async applyStringConfig(
    session: InternalSession, config: ConfigValues | undefined, targetOptions?: SessionConfigOption[],
  ): Promise<void> {
    if (!config) return;
    const attaching = session.phase === 'attaching';
    const turnId = session.activeTurnId;
    // Catalog accepts or rejects the whole batch before any native write.
    // Model selectors stay first. Each later value is checked again because
    // a model write can replace effort choices.
    const settings = this.validatedConfig(targetOptions ?? session.configOptions, config);
    settings.sort((left, right) => (
      configRank(left.configId, session.configOptions) - configRank(right.configId, session.configOptions)
    ));
    for (let index = 0; index < settings.length; index += 1) {
      const setting = settings[index]!;
      const [approved] = this.validatedConfig(session.configOptions, {
        [setting.configId]: setting.value,
      });
      if (!approved) continue;
      const option = session.configOptions.find((item) => item.id === approved.configId);
      if (option?.type === 'select' && option.currentValue === approved.value) continue;
      let updated: unknown;
      try {
        updated = await this.runtime.setConfigOption({
          sessionId: session.nativeSessionId,
          configId: approved.configId,
          value: approved.value,
        });
      } catch (error) {
        throw error instanceof AntigravityProxyError
          ? error
          : wrapRuntime(error, `Setting config option "${approved.configId}" failed.`);
      }
      // A setter response must not resurrect state after cancellation/retirement.
      if (attaching) this.assertAttachCurrent(session);
      else if (turnId !== null) this.assertTurnCurrent(session, turnId);
      this.assertAdmitting();
      if (!this.adoptConfigResponse(session, updated)) {
        if ((targetOptions && configRank(approved.configId, session.configOptions) === 0)
          || (updated && typeof updated === 'object' && 'configOptions' in updated)) {
          throw this.error('RUNTIME_ERROR', 'The native runtime returned unreadable config options. The prompt was not sent.', false);
        }
        this.rememberSelectValue(session, approved.configId, approved.value);
      }
      const selected = session.configOptions.find(item => item.id === approved.configId);
      if (selected?.type !== 'select' || selected.currentValue !== approved.value) {
        throw this.error('CONFIG_VALUE_INVALID', 'The native runtime did not select the requested configuration. The prompt was not sent.', false, { configId: approved.configId });
      }
      if (targetOptions && configRank(approved.configId, session.configOptions) === 0) {
        // A fixed model can hide ACP's effort selector entirely. Translate the
        // pending canonical Thinking value only after ACP reveals its real id.
        const remaining = this.validatedConfig(session.configOptions, config)
          .filter(item => item.configId !== approved.configId);
        settings.splice(index + 1, settings.length, ...remaining);
      }
    }
    // A later setter may refresh/drop model choices. Recheck the original pair
    // against the final advertisement before admitting the prompt.
    for (const setting of this.validatedConfig(session.configOptions, config)) {
      const selected = session.configOptions.find(item => item.id === setting.configId);
      if (selected?.type !== 'select' || selected.currentValue !== setting.value) {
        throw this.error('CONFIG_VALUE_INVALID', 'The native configuration changed while applying settings. The prompt was not sent.', false, { configId: setting.configId });
      }
    }
  }

  private validatedConfig(
    options: SessionConfigOption[],
    values: ConfigValues,
  ): Array<{ configId: string; value: string }> {
    try {
      return validateConfigValues(options, values);
    } catch (error) {
      if (error instanceof ConfigValidationError) throw this.configValidationError(error);
      throw error;
    }
  }

  private configValidationError(error: ConfigValidationError): AntigravityProxyError {
    return new AntigravityProxyError(
      error.domainCode,
      error.message,
      error.retryable,
      error.configId.length > 0 ? { configId: error.configId } : undefined,
    );
  }

  private settlePermission(
    pending: PendingPermission,
    outcome: InteractionOutcome,
    response: RequestPermissionResponse,
    keepState = false,
  ): void {
    if (pending.settled) return;
    pending.settled = true;
    if (pending.timer) clearTimeout(pending.timer);
    this.permissions.delete(pending.interactionId);
    pending.resolve(response);
    const optionId = response.outcome.outcome === 'selected' ? response.outcome.optionId : undefined;
    this.emit(optionId === undefined
      ? {
        kind: 'permission.resolved',
        sessionId: pending.sessionId,
        turnId: pending.turnId,
        interactionId: pending.interactionId,
        outcome,
      }
      : {
        kind: 'permission.resolved',
        sessionId: pending.sessionId,
        turnId: pending.turnId,
        interactionId: pending.interactionId,
        outcome,
        optionId,
      });
    if (keepState) return;
    const session = this.sessions.get(pending.sessionId);
    if (!session || session.state !== 'waiting_interaction' || session.activeTurnId !== pending.turnId) return;
    const stillWaiting = [...this.permissions.values()].some((item) => (
      item.sessionId === session.id && item.turnId === pending.turnId
    ));
    if (stillWaiting) return;
    session.state = 'running';
    session.updatedAt = this.timestamp();
    this.emit({ kind: 'session.changed', session: this.snapshot(session) });
  }

  private settleTurnPermissions(session: InternalSession, turnId: string, outcome: InteractionOutcome): void {
    for (const pending of [...this.permissions.values()]) {
      if (pending.sessionId === session.id && pending.turnId === turnId) {
        this.settlePermission(pending, outcome, cancelledPermission(), true);
      }
    }
  }

  private publishUpdate(session: InternalSession, notification: SessionNotification, replay: boolean): void {
    if (isDead(session) || session.generation !== this.generation) return;
    if (notification.sessionId !== session.nativeSessionId) return;
    const update = notification.update;
    if (update.sessionUpdate === 'config_option_update' && this.adoptConfigOptions(session, update.configOptions)) {
      session.updatedAt = this.timestamp();
      if (session.phase === 'live') {
        this.emit({ kind: 'session.changed', session: this.snapshot(session) });
      }
    }
    const attributable = session.turnPhase === 'prompting' || session.turnPhase === 'cancelling';
    const turnId = !replay && attributable && session.activeTurnId !== null
      ? session.activeTurnId
      : undefined;
    this.emit(turnId === undefined
      ? { kind: 'native.update', sessionId: session.id, notification, replay }
      : { kind: 'native.update', sessionId: session.id, turnId, notification, replay });
  }

  private drainAttach(session: InternalSession): void {
    if (!session.nativeSessionId || isDead(session)) return;
    session.phase = 'flushing';
    this.pendingReplay.delete(session.nativeSessionId);
    this.drainNative(session, false);
    if (isDead(session)) return;
    session.phase = 'attaching';
  }

  private drainTurnUpdates(session: InternalSession): void {
    this.drainNative(session, true);
  }

  private drainNative(session: InternalSession, liveTurn: boolean): void {
    if (isDead(session)) return;
    if (this.overflowed.has(session.nativeSessionId)) {
      this.invalidateOverflow(session.nativeSessionId, 0, MAX_BUFFER_PER_NATIVE);
      return;
    }
    let guard = 0;
    while (guard < MAX_DRAIN_ROUNDS) {
      if (isDead(session)) return;
      const batch = this.takeBuffer(session.nativeSessionId, session.generation);
      if (batch.length === 0) return;
      for (const item of batch) {
        if (isDead(session)) return;
        const replay = liveTurn ? false : item.replay;
        this.publishUpdate(session, item.notification, replay);
      }
      guard += 1;
    }
    if (isDead(session)) return;
    const leftover = this.buffers.get(session.nativeSessionId);
    if (leftover && leftover.length > 0) {
      this.invalidateOverflow(session.nativeSessionId, leftover.length, MAX_DRAIN_ROUNDS);
    }
  }

  private pushBuffer(nativeId: string, item: BufferedUpdate): void {
    if (item.generation !== this.generation) return;
    if (this.overflowed.has(nativeId)) return;
    const queue = this.buffers.get(nativeId);
    const projectedQueue = (queue?.length ?? 0) + 1;
    const projectedTotal = this.bufferTotal + 1;
    if (projectedQueue > MAX_BUFFER_PER_NATIVE || projectedTotal > MAX_BUFFER_TOTAL) {
      const perNative = projectedQueue > MAX_BUFFER_PER_NATIVE;
      this.invalidateOverflow(
        nativeId,
        perNative ? projectedQueue : projectedTotal,
        perNative ? MAX_BUFFER_PER_NATIVE : MAX_BUFFER_TOTAL,
      );
      return;
    }
    const next = queue ?? [];
    if (!queue) this.buffers.set(nativeId, next);
    next.push(item);
    this.bufferTotal += 1;
  }

  private invalidateOverflow(nativeId: string, attempted: number, limit: number): void {
    this.overflowed.add(nativeId);
    this.discardNativeBuffer(nativeId);
    const session = this.findLiveNative(nativeId);
    if (!session || isDead(session) || session.generation !== this.generation) return;
    this.invalidateSession(session, this.overflowError(nativeId, attempted, limit));
  }

  private overflowError(nativeId: string, attempted: number, limit: number): AntigravityProxyError {
    return this.error(
      'RUNTIME_ERROR',
      'Buffered session updates exceeded a bounded queue. The transcript was invalidated instead of being truncated.',
      false,
      { nativeSessionId: nativeId, buffered: attempted, limit, resent: false },
    );
  }

  private invalidateSession(session: InternalSession, error: AntigravityProxyError): void {
    if (isDead(session) || this.runtimeStopped) return;
    session.invalidation = error;
    const turnId = session.activeTurnId;
    const nativeId = session.nativeSessionId;
    // Read this before failTurn clears it. A dispatched prompt can still be
    // executing after local tracking is dropped.
    const lostPrompt = session.nativePromptLive && !session.turnSettled && nativeId.length > 0;
    if (turnId && !session.turnSettled) this.failTurn(session.id, turnId, error, false);
    if (isDead(session) || this.runtimeStopped) return;
    session.phase = 'dead';
    session.state = 'error';
    session.lastError = error.message;
    session.activeTurnId = null;
    session.turnPhase = 'idle';
    session.cancelInFlight = false;
    session.nativePromptLive = false;
    session.turnSettled = true;
    session.updatedAt = this.timestamp();
    if (nativeId) {
      this.retained.set(nativeId, { uncertain: true });
      this.nativeOwners.set(nativeId, retainedKey(nativeId));
      this.pendingReplay.delete(nativeId);
      this.discardNativeBuffer(nativeId);
    }
    this.emit({ kind: 'session.changed', session: this.snapshot(session) });
    if (turnId) this.notifyTurnWaiter(session.id, turnId);
    // One bounded session/cancel for this native id only. Cancel RPC
    // acceptance is not a terminal result, so the id stays uncertain.
    if (lostPrompt && !this.runtimeStopped) this.cancelLostPrompt(nativeId);
  }

  private cancelLostPrompt(nativeId: string): void {
    if (!nativeId || this.runtimeStopped || this.lostCancels.has(nativeId)) return;
    this.lostCancels.add(nativeId);
    void this.boundedNativeCancel(nativeId);
  }

  /**
   * Asks one native session to stop. The timer is not unref'd.
   * Success only means the cancel RPC returned. It does not complete the
   * Gian turn, clear uncertain ownership, or stop any other session.
   * A late rejection or timeout from an older runtime generation is ignored.
   */
  private boundedNativeCancel(nativeId: string): Promise<void> {
    const generation = this.generation;
    return new Promise((resolve) => {
      let settled = false;
      let timer: ReturnType<typeof setTimeout> | undefined;
      const finish = () => {
        if (settled) return;
        settled = true;
        if (timer) clearTimeout(timer);
        resolve();
      };
      const unconfirmed = () => {
        if (settled || this.generation !== generation) return;
        this.noteLostCancelUnconfirmed(nativeId, generation);
      };
      timer = setTimeout(() => {
        if (settled) return;
        unconfirmed();
        finish();
      }, this.cancelTimeoutMs);
      let cancelResult: Promise<void>;
      try {
        cancelResult = this.runtime.cancel(nativeId);
      } catch (error) {
        cancelResult = Promise.reject(error);
      }
      void cancelResult.then(
        () => { finish(); },
        () => {
          unconfirmed();
          finish();
        },
      );
    });
  }

  private noteLostCancelUnconfirmed(nativeId: string, generation: number): void {
    if (this.generation !== generation || this.runtimeStopped) return;
    for (const session of this.sessions.values()) {
      if (session.generation !== generation) continue;
      if (session.nativeSessionId !== nativeId || session.state === 'closed') continue;
      if (session.lastError?.includes('not confirmed stopped')) continue;
      const prefix = session.lastError ?? 'The session lost its native prompt.';
      session.lastError = `${prefix} The native prompt was not confirmed stopped, was not marked cancelled, and was not resent.`;
      session.updatedAt = this.timestamp();
      this.retained.set(nativeId, { uncertain: true });
      this.nativeOwners.set(nativeId, retainedKey(nativeId));
      this.emit({ kind: 'session.changed', session: this.snapshot(session) });
    }
  }

  private assertAdmitting(): void {
    if (!this.admissionClosed) return;
    throw this.admissionError();
  }

  private admissionError(): AntigravityProxyError {
    return this.error(
      'RUNTIME_UNAVAILABLE',
      'The Antigravity service is closing. No session or turn was admitted and the prompt was not sent.',
      false,
      { resent: false },
    );
  }

  private discardNativeBuffer(nativeId: string): void {
    const queue = this.buffers.get(nativeId);
    if (!queue) return;
    this.bufferTotal -= queue.length;
    if (this.bufferTotal < 0) this.bufferTotal = 0;
    this.buffers.delete(nativeId);
  }

  private takeBuffer(nativeId: string, generation: number): BufferedUpdate[] {
    const queue = this.buffers.get(nativeId);
    if (!queue) return [];
    this.buffers.delete(nativeId);
    const kept: BufferedUpdate[] = [];
    for (const item of queue) {
      this.bufferTotal -= 1;
      if (item.generation === generation) kept.push(item);
    }
    if (this.bufferTotal < 0) this.bufferTotal = 0;
    return kept;
  }

  private clearBuffers(): void {
    this.historyCollectors.clear();
    this.buffers.clear();
    this.bufferTotal = 0;
    this.overflowed.clear();
    this.lostCancels.clear();
  }

  private detach(session: InternalSession, uncertain: boolean, nativeClosed = false): void {
    const nativeId = session.nativeSessionId;
    session.parked = false;
    session.phase = 'dead';
    session.state = 'closed';
    session.activeTurnId = null;
    session.turnPhase = 'idle';
    session.cancelInFlight = false;
    session.updatedAt = this.timestamp();
    const keepUncertain = uncertain || (nativeId
      ? this.retained.get(nativeId)?.uncertain === true || this.overflowed.has(nativeId)
      : false);
    if (nativeId && !this.runtimeStopped && (!nativeClosed || keepUncertain)) {
      this.retained.set(nativeId, { uncertain: keepUncertain });
      this.nativeOwners.set(nativeId, retainedKey(nativeId));
    } else if (nativeId) {
      const owner = this.nativeOwners.get(nativeId);
      if (owner === session.id || owner === retainedKey(nativeId)) {
        this.nativeOwners.delete(nativeId);
      }
      if (!keepUncertain) this.retained.delete(nativeId);
      this.discardNativeBuffer(nativeId);
    }
    this.pendingReplay.delete(nativeId);
    this.historyCollectors.delete(nativeId);
    this.histories.delete(session.id);
    this.emit({ kind: 'session.changed', session: this.snapshot(session) });
  }

  private abandonCreate(session: InternalSession, reservedNew: boolean, ownedNative: boolean, nativeClosed = false): void {
    this.pendingReplay.delete(session.nativeSessionId);
    this.historyCollectors.delete(session.nativeSessionId);
    this.histories.delete(session.id);
    if (session.nativeSessionId) this.takeBuffer(session.nativeSessionId, session.generation);
    if (reservedNew) this.reservations = Math.max(0, this.reservations - 1);
    if (ownedNative && session.nativeSessionId && !this.runtimeStopped && !nativeClosed) {
      this.retained.set(session.nativeSessionId, { uncertain: false });
      this.nativeOwners.set(session.nativeSessionId, retainedKey(session.nativeSessionId));
    } else if (session.nativeSessionId) {
      const owner = this.nativeOwners.get(session.nativeSessionId);
      if (owner === session.id || owner === retainedKey(session.nativeSessionId)) {
        this.nativeOwners.delete(session.nativeSessionId);
      }
      this.retained.delete(session.nativeSessionId);
    }
    session.parked = false;
    session.phase = 'dead';
    this.sessions.delete(session.id);
  }

  private canHibernate(): boolean {
    const caps = this.runtime.negotiated?.agentCapabilities?.sessionCapabilities;
    return caps?.close != null && caps?.resume != null;
  }

  private isSessionPinned(sessionId: string): boolean {
    try {
      return this.pinnedChecker?.(sessionId) === true;
    } catch {
      return true;
    }
  }

  private hasPendingPermission(sessionId: string): boolean {
    for (const pending of this.permissions.values()) {
      if (pending.sessionId === sessionId && !pending.settled) return true;
    }
    return false;
  }

  /**
   * Free a native slot at capacity by closing the least-recently-used idle
   * session in `agy` while keeping its Gian session attached. Active turns,
   * pending approvals, pinned parents (live Side Chats), and explicitly
   * excluded sessions are never parked.
   */
  private async ensureCapacity(excludeSessionId?: string, excludeNativeId?: string): Promise<void> {
    if (this.stopUncertain) throw this.stopUncertainError();
    while (this.nativeOwners.size + this.reservations >= this.maxSessions) {
      if (!this.canHibernate()) throw this.capacityError();
      const parked = await this.parkOneIdleSession(excludeSessionId, excludeNativeId);
      if (!parked) throw this.capacityError();
      if (this.runtimeStopped || this.admissionClosed) return;
      if (this.stopUncertain) throw this.stopUncertainError();
    }
  }

  private async parkOneIdleSession(excludeSessionId?: string, excludeNativeId?: string): Promise<boolean> {
    const candidate = this.findLruIdleSession(excludeSessionId, excludeNativeId);
    if (!candidate) return false;
    let released = false;
    const operation = (async () => {
      const closed = await this.closeNative(candidate);
      if (closed && !this.runtimeStopped && candidate.phase === 'live') {
        candidate.parked = true;
        if (this.nativeOwners.get(candidate.nativeSessionId) === candidate.id) {
          this.nativeOwners.delete(candidate.nativeSessionId);
        }
        this.discardNativeBuffer(candidate.nativeSessionId);
        released = true;
      }
    })();
    candidate.parking = operation;
    try {
      await operation;
    } finally {
      if (candidate.parking === operation) candidate.parking = null;
    }
    return released;
  }

  private findLruIdleSession(excludeSessionId?: string, excludeNativeId?: string): InternalSession | null {
    let oldest: InternalSession | null = null;
    for (const session of this.sessions.values()) {
      if (session.id === excludeSessionId) continue;
      if (!session.nativeSessionId || session.nativeSessionId === excludeNativeId) continue;
      if (session.phase !== 'live' || session.parked || session.parking || session.waking) continue;
      if (session.state !== 'idle' && session.state !== 'error') continue;
      if (session.activeTurnId !== null || !session.turnSettled || session.cancelInFlight || session.nativePromptLive) continue;
      if (session.invalidation || this.overflowed.has(session.nativeSessionId)) continue;
      if (this.nativeOwners.get(session.nativeSessionId) !== session.id) continue;
      if (this.hasPendingPermission(session.id) || this.isSessionPinned(session.id)) continue;
      if (!oldest || session.lastActivitySeq < oldest.lastActivitySeq) oldest = session;
    }
    return oldest;
  }

  /** Transparently re-open a parked session in `agy` via `session/resume`. */
  private async ensureNativeLive(session: InternalSession, skipModeRestore = false): Promise<void> {
    if (session.parking) await session.parking;
    if (!session.parked) return;
    if (session.waking) {
      await session.waking;
      return;
    }
    const operation = (async () => {
      this.assertAdmitting();
      if (this.runtimeStopped || isDead(session)) return;
      await this.ensureCapacity(session.id, session.nativeSessionId);
      this.assertAdmitting();
      if (this.runtimeStopped || isDead(session)) return;
      const previousMode = skipModeRestore
        ? undefined
        : session.configOptions.find((option) => option.id === 'mode' && option.type === 'select')?.currentValue;
      this.holdNative(session.nativeSessionId, session.id);
      let response;
      try {
        response = await this.runtime.resumeSession(
          resumeRequest(session.nativeSessionId, session.cwd, [...session.mcpServers]),
        );
      } catch (error) {
        if (this.nativeOwners.get(session.nativeSessionId) === session.id) {
          this.nativeOwners.delete(session.nativeSessionId);
        }
        throw wrapRuntime(error, 'Parked native session failed to resume.');
      }
      this.assertAdmitting();
      if (this.runtimeStopped || isDead(session)) {
        if (this.nativeOwners.get(session.nativeSessionId) === session.id) {
          this.nativeOwners.delete(session.nativeSessionId);
        }
        return;
      }
      session.parked = false;
      session.lastActivitySeq = ++this.activitySeq;
      if (response.configOptions && response.configOptions.length > 0) {
        this.adoptConfigOptions(session, response.configOptions);
      }
      if (typeof previousMode === 'string') {
        const resumedMode = session.configOptions.find((option) => option.id === 'mode' && option.type === 'select');
        if (resumedMode && resumedMode.currentValue !== previousMode) {
          await this.applyStringConfig(session, { mode: previousMode });
        }
      }
    })();
    session.waking = operation;
    try {
      await operation;
    } finally {
      if (session.waking === operation) session.waking = null;
    }
  }

  private holdNative(nativeId: string, gianId: string): void {
    if (this.stopUncertain) throw this.stopUncertainError();
    const existingLive = this.findLiveNative(nativeId);
    if (existingLive && existingLive.id !== gianId) {
      throw this.error(
        'CONFLICT',
        `Native session ${nativeId} is already owned by another Gian session.`,
        false,
        { nativeSessionId: nativeId, sessionId: gianId },
      );
    }
    const owner = this.nativeOwners.get(nativeId);
    const retained = this.retained.get(nativeId);
    if (owner && owner !== gianId) {
      if (retained && !retained.uncertain && owner === retainedKey(nativeId)) {
        this.retained.delete(nativeId);
        this.nativeOwners.set(nativeId, gianId);
        return;
      }
      throw this.error(
        'CONFLICT',
        `Native session ${nativeId} is already owned by another Gian session.`,
        false,
        { nativeSessionId: nativeId, sessionId: gianId },
      );
    }
    if (!owner && this.nativeOwners.size + this.reservations >= this.maxSessions) {
      throw this.capacityError();
    }
    this.nativeOwners.set(nativeId, gianId);
  }

  private reserveNewNative(): void {
    if (this.stopUncertain) throw this.stopUncertainError();
    if (this.nativeOwners.size + this.reservations >= this.maxSessions) throw this.capacityError();
    this.reservations += 1;
  }

  private stopUncertainError(): AntigravityProxyError {
    return this.error(
      'CONFLICT',
      'Antigravity runtime shutdown was not confirmed. Close the runtime before attaching another session.',
      false,
      { uncertain: true },
    );
  }

  private claimReservedNative(nativeId: string, gianId: string): void {
    const owner = this.nativeOwners.get(nativeId);
    if (owner && owner !== gianId) {
      throw this.error('CONFLICT', `Native session ${nativeId} is already owned.`, false, {
        nativeSessionId: nativeId,
        sessionId: gianId,
      });
    }
    this.reservations = Math.max(0, this.reservations - 1);
    this.nativeOwners.set(nativeId, gianId);
  }

  private capacityError(): AntigravityProxyError {
    return this.error(
      'CONFLICT',
      `Antigravity is already retaining ${this.maxSessions} native sessions. No running turn was killed. Close the shared runtime at an idle boundary before creating another.`,
      false,
      { maxSessions: String(this.maxSessions), retained: String(this.nativeOwners.size + this.reservations) },
    );
  }

  private async stopRuntime(): Promise<void> {
    if (this.runtimeStopped) return;
    if (this.stopInFlight) {
      await this.stopInFlight;
      return;
    }
    const operation = this.finishStop();
    this.stopInFlight = operation;
    try {
      await operation;
    } finally {
      if (this.stopInFlight === operation) this.stopInFlight = null;
    }
  }

  /**
   * Bounds `runtime.stop`. The timer is not unref'd: a hung stop must settle.
   * A resolved stop with no exit event is an expected stop. A rejection or
   * timeout with no exit event leaves retained ownership uncertain and throws.
   * A late resolution after that timeout must not invent a successful stop.
   */
  private finishStop(): Promise<void> {
    return new Promise((resolve, reject) => {
      let settled = false;
      let timer: ReturnType<typeof setTimeout> | undefined;
      const finish = (failure?: AntigravityProxyError) => {
        if (settled) return;
        settled = true;
        if (timer) clearTimeout(timer);
        if (failure) reject(failure);
        else resolve();
      };
      timer = setTimeout(() => {
        if (settled) return;
        if (this.runtimeStopped) {
          finish();
          return;
        }
        this.markStopUncertain();
        finish(this.stopFailure(new Error('Runtime stop timed out before the process exit was observed.')));
      }, this.cancelTimeoutMs);
      let stopResult: Promise<void>;
      try {
        stopResult = this.runtime.stop();
      } catch (error) {
        stopResult = Promise.reject(error);
      }
      void stopResult.then(
        () => {
          if (settled) return;
          if (!this.runtimeStopped) {
            this.onRuntimeStopped({ code: null, signal: null, expected: true });
          }
          finish();
        },
        (error: unknown) => {
          if (settled) return;
          if (!this.runtimeStopped) this.markStopUncertain();
          finish(this.stopFailure(error));
        },
      );
    });
  }

  private markStopUncertain(): void {
    this.stopUncertain = true;
    for (const nativeId of this.retained.keys()) {
      this.retained.set(nativeId, { uncertain: true });
    }
  }

  private stopFailure(error: unknown): AntigravityProxyError {
    if (error instanceof AntigravityProxyError) return error;
    const reason = error instanceof Error && error.message ? error.message : 'Runtime stop failed.';
    return this.error(
      'RUNTIME_ERROR',
      `${reason} Shutdown was not confirmed. Retained native sessions are uncertain and the prompt was not resent.`,
      true,
      { resent: false, uncertain: true },
    );
  }

  private shutdownFailure(failures: readonly unknown[]): Error {
    const first = failures[0];
    if (failures.length === 1 && first instanceof Error) return first;
    const messages = failures.slice(0, 5).map((failure) => (
      failure instanceof Error && failure.message ? failure.message : 'Unknown shutdown failure.'
    ));
    return this.error(
      'RUNTIME_ERROR',
      `Shutdown reported ${failures.length} failures. ${messages.join(' ')}`,
      true,
      { resent: false, uncertain: true, failures: failures.length },
    );
  }

  private invalidationError(session: InternalSession, fallback: string): AntigravityProxyError {
    const prior = session.invalidation;
    const details: AntigravityErrorDetails = {
      ...(prior?.details ?? {}),
      sessionId: session.id,
      resent: false,
    };
    if (session.nativeSessionId) details.nativeSessionId = session.nativeSessionId;
    return this.error(
      prior?.domainCode ?? 'RUNTIME_ERROR',
      prior?.message ?? session.lastError ?? fallback,
      prior?.retryable ?? false,
      details,
    );
  }

  private waitForTurn(sessionId: string, turnId: string): Promise<boolean> {
    const session = this.sessions.get(sessionId);
    if (!session || session.activeTurnId !== turnId || session.turnSettled) return Promise.resolve(true);
    return new Promise((resolve) => {
      let settled = false;
      const key = waiterKey(sessionId, turnId);
      const finish = (value: boolean) => {
        if (settled) return;
        settled = true;
        clearTimeout(timer);
        const waiters = this.turnWaiters.get(key);
        if (waiters) {
          const next = waiters.filter((item) => item !== onDone);
          if (next.length === 0) this.turnWaiters.delete(key);
          else this.turnWaiters.set(key, next);
        }
        resolve(value);
      };
      const onDone = () => finish(true);
      const existing = this.turnWaiters.get(key);
      if (existing) existing.push(onDone);
      else this.turnWaiters.set(key, [onDone]);
      const timer = setTimeout(() => finish(false), this.cancelTimeoutMs);
      unrefTimer(timer);
    });
  }

  private notifyTurnWaiter(sessionId: string, turnId: string): void {
    const key = waiterKey(sessionId, turnId);
    const waiters = this.turnWaiters.get(key);
    if (!waiters) return;
    this.turnWaiters.delete(key);
    for (const waiter of waiters) waiter();
  }

  private notifyAllWaiters(): void {
    const waiters = [...this.turnWaiters.values()].flat();
    this.turnWaiters.clear();
    for (const waiter of waiters) waiter();
  }

  private findLiveNative(nativeId: string): InternalSession | null {
    for (const session of this.sessions.values()) {
      if (session.nativeSessionId === nativeId && (session.phase === 'live' || session.phase === 'flushing' || session.phase === 'attaching')) {
        return session;
      }
    }
    return null;
  }

  private liveCount(): number {
    let count = 0;
    for (const session of this.sessions.values()) {
      if (session.phase === 'live' || session.phase === 'attaching' || session.phase === 'flushing') count += 1;
    }
    return count;
  }

  private markCancelUnconfirmed(session: InternalSession, error: unknown): void {
    if (isDead(session) || session.state === 'closed' || session.turnSettled) return;
    session.turnPhase = 'cancelling';
    session.cancelInFlight = false;
    session.state = 'running';
    session.lastError = error instanceof Error
      ? error.message
      : 'Cancel was not confirmed. The session stays attached.';
    session.updatedAt = this.timestamp();
    this.emit({ kind: 'session.changed', session: this.snapshot(session) });
  }

  private async ensureRuntime(): Promise<void> {
    // Protocol initialize is once per host. After the last live session stops
    // the shared process, an explicit create or list starts a new generation.
    // startTurn does not: restarting there would resend an uncertain prompt.
    // service.close keeps admission closed so this cannot restart underneath it.
    this.assertAdmitting();
    if (this.ready && !this.runtimeStopped) return;
    await this.initialize();
  }

  private assertAttachCurrent(session: InternalSession): void {
    if (this.runtimeStopped || session.generation !== this.generation) {
      throw this.error(
        'RUNTIME_UNAVAILABLE',
        'Runtime exited while attaching the session. The prompt was not sent.',
        true,
        { sessionId: session.id, resent: false },
      );
    }
    if (isDead(session)) {
      throw this.invalidationError(session, 'The session was invalidated while attaching. The prompt was not sent.');
    }
  }

  private assertTurnCurrent(session: InternalSession, turnId: string): void {
    if (this.runtimeStopped || session.generation !== this.generation) {
      throw this.error(
        'RUNTIME_UNAVAILABLE',
        'Runtime exited before the turn was dispatched. The prompt was not sent.',
        true,
        { sessionId: session.id, turnId, resent: false },
      );
    }
    if (isDead(session)) {
      throw this.invalidationError(session, 'The turn was invalidated before it was accepted. The prompt was not resent.');
    }
    if (session.phase !== 'live') {
      throw this.error('SESSION_STALE', `Session ${session.id} is not live.`, true, { sessionId: session.id });
    }
  }

  private requireOperable(sessionId: string): InternalSession {
    const session = this.requireKnown(sessionId);
    if (session.state === 'closed') {
      throw this.error('SESSION_CLOSED', `Session ${sessionId} is closed.`, false, { sessionId });
    }
    if (session.state === 'stale' || isDead(session)) {
      throw this.error('SESSION_STALE', `Session ${sessionId} is stale.`, true, { sessionId });
    }
    if (!this.ready || this.runtimeStopped) {
      throw this.error('RUNTIME_UNAVAILABLE', 'The Antigravity runtime is not available. No prompt was sent.', true, {
        sessionId,
        resent: false,
      });
    }
    return session;
  }

  private requireKnown(sessionId: string): InternalSession {
    const session = this.sessions.get(sessionId);
    if (!session) {
      throw this.error('SESSION_NOT_FOUND', `Session ${sessionId} is not attached.`, false, { sessionId });
    }
    return session;
  }

  private blankSession(id: string, cwd: string, mcpServers: readonly McpServer[]): InternalSession {
    const timestamp = this.timestamp();
    return {
      id,
      nativeSessionId: '',
      cwd,
      state: 'idle',
      activeTurnId: null,
      turnSettled: true,
      turnPhase: 'idle',
      cancelInFlight: false,
      nativePromptLive: false,
      phase: 'attaching',
      generation: this.generation,
      configOptions: [],
      lastError: null,
      invalidation: null,
      promptSeq: 0,
      promptOwner: 0,
      superseded: null,
      supersedeWaiters: new Map(),
      pendingSteer: 0,
      mcpServers: structuredClone(mcpServers),
      lastActivitySeq: ++this.activitySeq,
      parked: false,
      parking: null,
      waking: null,
      createdAt: timestamp,
      updatedAt: timestamp,
    };
  }

  private snapshot(session: InternalSession): ServiceSession {
    return {
      id: session.id,
      nativeSessionId: session.nativeSessionId,
      cwd: session.cwd,
      state: session.state,
      activeTurnId: session.activeTurnId,
      configOptions: cloneConfigOptions(session.configOptions),
      lastError: session.lastError,
      createdAt: session.createdAt,
      updatedAt: session.updatedAt,
    };
  }

  private adoptConfigResponse(session: InternalSession, response: unknown): boolean {
    if (!response || typeof response !== 'object') return false;
    const configOptions = (response as { configOptions?: unknown }).configOptions;
    if (!Array.isArray(configOptions)) return false;
    return this.adoptConfigOptions(session, configOptions);
  }

  private adoptConfigOptions(session: InternalSession, value: unknown): boolean {
    if (!Array.isArray(value)) return false;
    const next: SessionConfigOption[] = [];
    for (const entry of value) {
      if (!isSessionConfigOption(entry)) return false;
      next.push(entry);
    }
    const filtered = this.allowClaude ? next : restrictLegacyModels(next);
    // Do not drop an already-hydrated model selector if a partial update or
    // transient background refresh omits the model option altogether.
    if (hasUsableModelOption(session.configOptions, this.allowClaude) && !filtered.some(isModelConfigOption)) {
      const merged = mergePreservingModel(session.configOptions, filtered);
      session.configOptions = cloneConfigOptions(merged);
      return true;
    }
    session.configOptions = cloneConfigOptions(filtered);
    return true;
  }

  private shouldGuardColdStartConfig(): boolean {
    if (this.coldStartConfigGuard !== undefined) return this.coldStartConfigGuard;
    return this.runtime.negotiated?.agentInfo?.name === 'Antigravity ACP Server';
  }

  private async attachNative(
    session: InternalSession,
    params: {
      sessionId: string;
      cwd: string;
      restoring: boolean;
      nativeSessionId: string;
      mode: 'load' | 'resume' | undefined;
      collectHistory: boolean;
      forking: boolean;
      forkFrom: string;
      mcpServers: McpServer[] | undefined;
    },
    state: { reservedNew: boolean; ownedNative: boolean; timedOutInAttach: boolean },
    deadline: number | null = null,
  ): Promise<SessionConfigOption[] | null | undefined> {
    const attachGeneration = session.generation;
    if (params.restoring) {
      if (!this.nativeOwners.has(params.nativeSessionId)) {
        await this.ensureCapacity(params.sessionId, params.nativeSessionId);
        this.assertAttachCurrent(session);
        this.assertAdmitting();
      }
      this.assertWithinCreateDeadline(deadline);
      this.holdNative(params.nativeSessionId, params.sessionId);
      state.ownedNative = true;
      session.nativeSessionId = params.nativeSessionId;
      this.pendingReplay.add(params.nativeSessionId);
      const collect = params.mode === 'load' && params.collectHistory;
      if (collect) this.historyCollectors.set(params.nativeSessionId, { notifications: [], truncated: false, bytes: 0 });
      const onLateRestoreSettled = (succeeded: boolean) => {
        if (this.runtimeStopped || this.generation !== attachGeneration) return;
        const retained = retainedKey(params.nativeSessionId);
        const currentOwner = this.nativeOwners.get(params.nativeSessionId);
        // If a subsequent attach already reclaimed this native id, leave it alone.
        if (currentOwner !== undefined && currentOwner !== retained) return;
        this.pendingReplay.delete(params.nativeSessionId);
        this.historyCollectors.delete(params.nativeSessionId);
        this.discardNativeBuffer(params.nativeSessionId);
        if (!succeeded) {
          if (currentOwner === retained) this.nativeOwners.delete(params.nativeSessionId);
          this.retained.delete(params.nativeSessionId);
          return;
        }
        void this.runtime.closeSession(params.nativeSessionId).then((closed) => {
          if (!closed || this.runtimeStopped || this.generation !== attachGeneration) return;
          if (this.nativeOwners.get(params.nativeSessionId) === retained) {
            this.nativeOwners.delete(params.nativeSessionId);
            this.retained.delete(params.nativeSessionId);
          }
        }, () => undefined);
      };
      if (params.mode === 'resume') {
        const rpc = this.runtime.resumeSession(resumeRequest(params.nativeSessionId, params.cwd, params.mcpServers));
        const response = await this.awaitWithinCreateDeadline(
          rpc,
          deadline,
          () => { state.timedOutInAttach = true; },
          () => onLateRestoreSettled(true),
          () => onLateRestoreSettled(false),
        );
        return response.configOptions;
      }
      const rpc = this.runtime.loadSession(loadRequest(params.nativeSessionId, params.cwd, params.mcpServers));
      const response = await this.awaitWithinCreateDeadline(
        rpc,
        deadline,
        () => { state.timedOutInAttach = true; },
        () => onLateRestoreSettled(true),
        () => onLateRestoreSettled(false),
      );
      const collected = this.historyCollectors.get(params.nativeSessionId);
      this.historyCollectors.delete(params.nativeSessionId);
      if (collect && collected) {
        this.histories.set(params.sessionId, { notifications: collected.notifications, truncated: collected.truncated });
      }
      return response.configOptions;
    }
    const onLateCreated = (lateResponse: { sessionId?: unknown } | undefined) => {
      const lateId = typeof lateResponse?.sessionId === 'string' && lateResponse.sessionId.length > 0
        ? lateResponse.sessionId
        : '';
      if (!lateId || this.runtimeStopped || this.generation !== attachGeneration) return;
      if (this.nativeOwners.has(lateId)) return;
      this.discardNativeBuffer(lateId);
      void this.runtime.closeSession(lateId).catch(() => undefined);
    };
    if (params.forking) {
      const source = this.assertForkSourceIdle(params.forkFrom);
      await this.ensureNativeLive(source);
      this.assertAttachCurrent(session);
      this.assertAdmitting();
      this.assertForkSourceIdle(params.forkFrom);
      await this.ensureCapacity(params.sessionId, params.forkFrom);
      this.assertAttachCurrent(session);
      this.assertAdmitting();
      this.assertWithinCreateDeadline(deadline);
      this.reserveNewNative();
      state.reservedNew = true;
      const rpc = this.runtime.forkSession({
        sessionId: params.forkFrom,
        cwd: params.cwd,
        mcpServers: params.mcpServers ?? [],
      });
      const response = await this.awaitWithinCreateDeadline(
        rpc,
        deadline,
        () => { state.timedOutInAttach = true; },
        onLateCreated,
      );
      const createdId = nativeIdFromNew(response);
      this.claimReservedNative(createdId, params.sessionId);
      state.reservedNew = false;
      state.ownedNative = true;
      session.nativeSessionId = createdId;
      return response.configOptions;
    }
    await this.ensureCapacity(params.sessionId);
    this.assertAttachCurrent(session);
    this.assertAdmitting();
    this.assertWithinCreateDeadline(deadline);
    this.reserveNewNative();
    state.reservedNew = true;
    const rpc = this.runtime.newSession({
      cwd: params.cwd,
      mcpServers: params.mcpServers ?? [],
    });
    const response = await this.awaitWithinCreateDeadline(
      rpc,
      deadline,
      () => { state.timedOutInAttach = true; },
      onLateCreated,
    );
    const createdId = nativeIdFromNew(response);
    this.claimReservedNative(createdId, params.sessionId);
    state.reservedNew = false;
    state.ownedNative = true;
    session.nativeSessionId = createdId;
    return response.configOptions;
  }

  private sessionCreateTimeoutError(): AntigravityProxyError {
    return this.error(
      'RUNTIME_UNAVAILABLE',
      'Antigravity did not finish creating the session in time. Retry in a moment.',
      true,
      { reason: 'session_create_timeout', resent: false },
    );
  }

  private remainingCreateMs(deadline: number | null): number | null {
    if (deadline === null) return null;
    return Math.max(0, deadline - Date.now());
  }

  private assertWithinCreateDeadline(deadline: number | null): void {
    if (deadline !== null && Date.now() >= deadline) {
      throw this.sessionCreateTimeoutError();
    }
  }

  private async awaitWithinCreateDeadline<T>(
    promise: Promise<T>,
    deadline: number | null,
    onTimeout?: () => void,
    onLateResolve?: (value: T) => void,
    onLateReject?: () => void,
  ): Promise<T> {
    if (deadline === null) return promise;
    const remaining = deadline - Date.now();
    if (remaining <= 0) {
      onTimeout?.();
      void promise.then((value) => { onLateResolve?.(value); }, () => { onLateReject?.(); });
      throw this.sessionCreateTimeoutError();
    }
    let timedOut = false;
    let timer: NodeJS.Timeout | undefined;
    try {
      return await Promise.race([
        promise,
        new Promise<never>((_resolve, reject) => {
          timer = setTimeout(() => {
            timedOut = true;
            onTimeout?.();
            reject(this.sessionCreateTimeoutError());
          }, remaining);
          unrefTimer(timer);
        }),
      ]);
    } catch (error) {
      if (timedOut) {
        void promise.then((value) => { onLateResolve?.(value); }, () => { onLateReject?.(); });
      }
      throw error;
    } finally {
      if (timer) clearTimeout(timer);
    }
  }

  private async hydrateColdStartConfig(
    session: InternalSession,
    attachParams: Parameters<AntigravityProxyService['attachNative']>[1],
    attachState: { reservedNew: boolean; ownedNative: boolean; timedOutInAttach: boolean },
    requestedConfig: ConfigValues | undefined,
    deadline: number | null = null,
  ): Promise<void> {
    if (!this.shouldGuardColdStartConfig()) return;
    if (!hasUsableModelOption(session.configOptions, this.allowClaude)) {
      const hasMcp = (attachParams.mcpServers?.length ?? 0) > 0;
      const maxAttempts = 1 + this.coldStartMaxRetries;
      for (let attempt = 0; attempt < maxAttempts; attempt += 1) {
        const canRetryFreshWorker = attempt + 1 < maxAttempts;
        // When loadCodeAssist times out during cold boot, agy also treats
        // admin controls as disabled and skips MCP server preloading for that
        // worker. Recycle a degraded MCP session into a fresh worker before
        // falling back to in-worker polling so MCP tools are actually loaded.
        const deferWaitUntilFreshWorker = hasMcp && canRetryFreshWorker;
        if (!deferWaitUntilFreshWorker && this.coldStartModelWaitMs > 0) {
          const canProbe = selectConfigProbe(session.configOptions) !== null;
          const baseBudget = !canProbe && canRetryFreshWorker
            ? Math.min(this.coldStartModelWaitMs, this.coldStartPollIntervalMs * 2)
            : this.coldStartModelWaitMs;
          const remaining = this.remainingCreateMs(deadline);
          const waitBudget = remaining === null ? baseBudget : Math.min(baseBudget, remaining);
          if (waitBudget > 0) {
            await this.waitForConfigCondition(
              session,
              waitBudget,
              () => hasUsableModelOption(session.configOptions, this.allowClaude),
            );
          }
        }
        if (hasUsableModelOption(session.configOptions, this.allowClaude)) break;
        if (!canRetryFreshWorker) break;
        const remainingBeforeRetry = this.remainingCreateMs(deadline);
        if (remainingBeforeRetry !== null && remainingBeforeRetry < MIN_COLD_START_RETRY_BUDGET_MS) break;
        const closed = await this.closeNative(session);
        if (attachParams.restoring && !closed) break;
        this.releaseDegradedNativeForRetry(session, attachState, closed);
        this.assertAttachCurrent(session);
        this.assertAdmitting();
        this.assertWithinCreateDeadline(deadline);
        const retryConfig = await this.attachNative(session, attachParams, attachState, deadline);
        this.assertAttachCurrent(session);
        this.adoptConfigOptions(session, retryConfig ?? []);
        this.drainAttach(session);
        this.assertAttachCurrent(session);
        if (hasUsableModelOption(session.configOptions, this.allowClaude)) break;
      }
      if (!hasUsableModelOption(session.configOptions, this.allowClaude)) {
        throw this.error(
          'RUNTIME_UNAVAILABLE',
          'Antigravity did not finish loading available models during session startup. Retry in a moment.',
          true,
          { reason: 'cold_start_models_unavailable', resent: false },
        );
      }
    }
    if (this.coldStartModeWaitMs > 0 && needsModeHydration(session.configOptions, requestedConfig)) {
      const remaining = this.remainingCreateMs(deadline);
      const modeBudget = remaining === null
        ? this.coldStartModeWaitMs
        : Math.min(this.coldStartModeWaitMs, Math.max(0, remaining - MODE_HYDRATION_DEADLINE_RESERVE_MS));
      if (modeBudget > 0) {
        await this.waitForConfigCondition(
          session,
          modeBudget,
          () => !needsModeHydration(session.configOptions, requestedConfig),
        );
      }
    }
  }

  private releaseDegradedNativeForRetry(
    session: InternalSession,
    state: { reservedNew: boolean; ownedNative: boolean },
    nativeClosed: boolean,
  ): void {
    const oldId = session.nativeSessionId;
    if (oldId) {
      this.pendingReplay.delete(oldId);
      this.historyCollectors.delete(oldId);
      this.discardNativeBuffer(oldId);
      if (nativeClosed) {
        const owner = this.nativeOwners.get(oldId);
        if (owner === session.id || owner === retainedKey(oldId)) this.nativeOwners.delete(oldId);
        this.retained.delete(oldId);
      } else {
        this.retained.set(oldId, { uncertain: false });
        this.nativeOwners.set(oldId, retainedKey(oldId));
      }
    }
    this.histories.delete(session.id);
    state.ownedNative = false;
    session.nativeSessionId = '';
    session.configOptions = [];
  }

  private async waitForConfigCondition(
    session: InternalSession,
    budgetMs: number,
    satisfied: () => boolean,
  ): Promise<void> {
    const deadline = Date.now() + budgetMs;
    while (!satisfied()) {
      this.assertAttachCurrent(session);
      this.assertAdmitting();
      const remaining = deadline - Date.now();
      if (remaining <= 0) break;
      const stepMs = Math.min(remaining, this.coldStartPollIntervalMs);
      const notified = await this.waitForConfigUpdate(session.nativeSessionId, stepMs);
      this.assertAttachCurrent(session);
      this.assertAdmitting();
      this.drainAttach(session);
      this.assertAttachCurrent(session);
      if (satisfied()) break;
      if (!notified) {
        const probeBudget = Math.min(this.configRefreshTimeoutMs, Math.max(1, deadline - Date.now()));
        await this.probeConfigOptions(session, probeBudget);
        this.assertAttachCurrent(session);
        this.assertAdmitting();
        this.drainAttach(session);
        this.assertAttachCurrent(session);
        if (satisfied()) break;
      }
    }
  }

  private async probeConfigOptions(session: InternalSession, timeoutMs = this.configRefreshTimeoutMs): Promise<boolean> {
    const nativeId = session.nativeSessionId;
    if (!nativeId || isDead(session) || this.runtimeStopped || this.admissionClosed) return false;
    const probe = selectConfigProbe(session.configOptions);
    if (!probe) return false;
    const before = JSON.stringify(session.configOptions);
    let timer: NodeJS.Timeout | undefined;
    try {
      const call = this.runtime.setConfigOption({
        sessionId: nativeId,
        configId: probe.configId,
        value: probe.value,
      });
      void call.catch(() => undefined);
      const updated = timeoutMs > 0
        ? await Promise.race([
          call,
          new Promise<undefined>((resolve) => {
            timer = setTimeout(() => resolve(undefined), timeoutMs);
            unrefTimer(timer);
          }),
        ])
        : await call;
      if (timer) clearTimeout(timer);
      if (updated === undefined) return false;
      if (this.admissionClosed || this.runtimeStopped || isDead(session) || session.generation !== this.generation) {
        return false;
      }
      if (!this.adoptConfigResponse(session, updated)) return false;
      const changed = JSON.stringify(session.configOptions) !== before;
      if (changed && session.phase === 'live') {
        session.updatedAt = this.timestamp();
        this.emit({ kind: 'session.changed', session: this.snapshot(session) });
      }
      return changed;
    } catch {
      return false;
    } finally {
      if (timer) clearTimeout(timer);
    }
  }

  private shouldRefreshConfigOnTurnError(
    options: readonly SessionConfigOption[],
    config: ConfigValues | undefined,
    error: unknown,
  ): boolean {
    if (!config || !(error instanceof AntigravityProxyError) || error.domainCode !== 'CONFIG_VALUE_INVALID') {
      return false;
    }
    if (!hasUsableModelOption(options, this.allowClaude)) return true;
    const configId = typeof error.details?.configId === 'string' ? error.details.configId : '';
    if (configId === 'mode' && config.mode === 'auto' && !advertisedModeValues(options).includes('auto')) {
      return true;
    }
    if ((configId === 'model' || configId === 'mode' || configId === 'thinking') && error.message.startsWith('Unknown config id')) {
      return true;
    }
    return false;
  }

  private waitForConfigUpdate(nativeId: string, timeoutMs: number): Promise<boolean> {
    if (!nativeId || timeoutMs <= 0) return Promise.resolve(false);
    return new Promise((resolve) => {
      let settled = false;
      const finish = (notified: boolean) => {
        if (settled) return;
        settled = true;
        clearTimeout(timer);
        const waiters = this.configUpdateWaiters.get(nativeId);
        if (waiters) {
          const next = waiters.filter((item) => item !== onUpdate);
          if (next.length === 0) this.configUpdateWaiters.delete(nativeId);
          else this.configUpdateWaiters.set(nativeId, next);
        }
        resolve(notified);
      };
      const onUpdate = () => finish(true);
      const existing = this.configUpdateWaiters.get(nativeId);
      if (existing) existing.push(onUpdate);
      else this.configUpdateWaiters.set(nativeId, [onUpdate]);
      const timer = setTimeout(() => finish(false), timeoutMs);
      unrefTimer(timer);
    });
  }

  private notifyConfigWaiters(nativeId: string): void {
    const waiters = this.configUpdateWaiters.get(nativeId);
    if (!waiters) return;
    this.configUpdateWaiters.delete(nativeId);
    for (const waiter of waiters) waiter();
  }

  private notifyAllConfigWaiters(): void {
    const waiters = [...this.configUpdateWaiters.values()].flat();
    this.configUpdateWaiters.clear();
    for (const waiter of waiters) waiter();
  }

  private rememberSelectValue(session: InternalSession, configId: string, value: string): void {
    session.configOptions = session.configOptions.map((option) => (
      option.id === configId && option.type === 'select' ? { ...option, currentValue: value } : option
    ));
  }

  private timestamp(): string {
    return this.now().toISOString();
  }

  private emit(event: ServiceEvent): void {
    this.sink?.(event);
  }

  private error(
    domainCode: AntigravityProxyError['domainCode'],
    message: string,
    retryable: boolean,
    details?: AntigravityErrorDetails,
  ): AntigravityProxyError {
    return new AntigravityProxyError(domainCode, message, retryable, details);
  }
}

function cancelledPermission(): RequestPermissionResponse {
  return { outcome: { outcome: 'cancelled' } };
}

function annotateNative(error: AntigravityProxyError, nativeSessionId: string): AntigravityProxyError {
  if (!nativeSessionId || error.details?.nativeSessionId === nativeSessionId) return error;
  return new AntigravityProxyError(error.domainCode, error.message, error.retryable, {
    ...(error.details ?? {}),
    nativeSessionId,
  });
}

function retainedKey(nativeId: string): string {
  return `retained:${nativeId}`;
}

function waiterKey(sessionId: string, turnId: string): string {
  return `${sessionId}\0${turnId}`;
}

function requireText(value: unknown, name: string): string {
  if (typeof value !== 'string' || value.length === 0) {
    throw new AntigravityProxyError('CONFIG_VALUE_INVALID', `${name} must be a non-empty string.`, false, { configId: name });
  }
  return value;
}

function requireCwd(value: unknown): string {
  const cwd = requireText(value, 'cwd');
  if (!isAbsolute(cwd)) {
    throw new AntigravityProxyError('CONFIG_VALUE_INVALID', 'cwd must be an absolute path.', false, { configId: 'cwd' });
  }
  return cwd;
}

function assertMcpServers(value: McpServer[] | undefined): void {
  if (value !== undefined && !Array.isArray(value)) {
    throw new AntigravityProxyError('CONFIG_VALUE_INVALID', 'mcpServers must be an array.', false);
  }
}

function loadRequest(nativeId: string, cwd: string, mcpServers: McpServer[] | undefined): LoadSessionRequest {
  return { sessionId: nativeId, cwd, mcpServers: mcpServers ?? [] };
}

function resumeRequest(nativeId: string, cwd: string, mcpServers: McpServer[] | undefined): ResumeSessionRequest {
  const request: ResumeSessionRequest = { sessionId: nativeId, cwd };
  if (mcpServers !== undefined) request.mcpServers = mcpServers;
  return request;
}

function nativeIdFromNew(response: { sessionId?: unknown }): string {
  if (typeof response.sessionId !== 'string' || response.sessionId.length === 0) {
    throw new AntigravityProxyError('RUNTIME_ERROR', 'Runtime did not return a native session id.', false);
  }
  return response.sessionId;
}

function finiteDuration(value: number | undefined, fallback: number, name: string): number {
  if (value === undefined) return fallback;
  if (!Number.isFinite(value) || value < 0) {
    throw new AntigravityProxyError('CONFIG_VALUE_INVALID', `${name} must be a non-negative finite number.`, false, {
      configId: name,
    });
  }
  return value;
}

function positiveInteger(value: number | undefined, fallback: number, name: string): number {
  if (value === undefined) return fallback;
  if (!Number.isInteger(value) || value < 1) {
    throw new AntigravityProxyError('CONFIG_VALUE_INVALID', `${name} must be an integer of at least 1.`, false, {
      configId: name,
    });
  }
  return value;
}

function nonNegativeInteger(value: number | undefined, fallback: number, name: string): number {
  if (value === undefined) return fallback;
  if (!Number.isInteger(value) || value < 0) {
    throw new AntigravityProxyError('CONFIG_VALUE_INVALID', `${name} must be a non-negative integer.`, false, {
      configId: name,
    });
  }
  return value;
}

function isModelConfigOption(option: SessionConfigOption): boolean {
  return option.category === 'model' || (option.category === undefined && option.id === 'model');
}

function mergePreservingModel(
  previous: readonly SessionConfigOption[],
  incoming: readonly SessionConfigOption[],
): SessionConfigOption[] {
  const incomingById = new Map(incoming.map((option) => [option.id, option]));
  const merged: SessionConfigOption[] = [];
  const seen = new Set<string>();
  for (const option of previous) {
    const replacement = incomingById.get(option.id);
    merged.push(replacement ?? option);
    seen.add(option.id);
  }
  for (const option of incoming) {
    if (!seen.has(option.id)) merged.push(option);
  }
  return merged;
}

function selectConfigProbe(options: readonly SessionConfigOption[]): { configId: string; value: string } | null {
  const mode = options.find(
    (option) => option.id === 'mode' && option.type === 'select' && typeof option.currentValue === 'string' && option.currentValue.length > 0,
  );
  if (mode && mode.type === 'select') return { configId: mode.id, value: mode.currentValue };
  const fallback = options.find(
    (option) => option.type === 'select' && typeof option.currentValue === 'string' && option.currentValue.length > 0,
  );
  if (fallback && fallback.type === 'select') return { configId: fallback.id, value: fallback.currentValue };
  return null;
}

function needsModeHydration(options: readonly SessionConfigOption[], requestedConfig: ConfigValues | undefined): boolean {
  const values = advertisedModeValues(options);
  if (values.length === 0) return false;
  if (typeof requestedConfig?.mode === 'string' && KNOWN_AGY_MODES.has(requestedConfig.mode) && !values.includes(requestedConfig.mode)) {
    return true;
  }
  // agy's cold-start ListExperiments timeout advertises default/accept-edits/plan without auto.
  return values.includes('default') && values.includes('accept-edits') && values.includes('plan') && !values.includes('auto');
}

/** ACP reserves this JSON-RPC code for "Authentication required" (`RequestError.authRequired`). */
const ACP_AUTH_REQUIRED_CODE = -32000;
const RUNTIME_AUTH_REQUIRED_MESSAGE = 'Antigravity is not signed in. Run `agy` once in a terminal, '
  + 'or run `agy acp --login`, then retry.';

/**
 * ACP `-32000`, either on an SDK `RequestError` or on a plain `{ code, message }`
 * rejection, or an "Authentication required" message without a code.
 */
function isAuthRequired(error: unknown): boolean {
  if (error === null || typeof error !== 'object') return false;
  const { code, message } = error as { code?: unknown; message?: unknown };
  if (code === ACP_AUTH_REQUIRED_CODE) return true;
  return typeof message === 'string' && /authentication required/i.test(message);
}

function wrapRuntime(error: unknown, fallback: string): AntigravityProxyError {
  if (error instanceof AntigravityProxyError) return error;
  if (isAuthRequired(error)) {
    return new AntigravityProxyError('RUNTIME_AUTH_REQUIRED', RUNTIME_AUTH_REQUIRED_MESSAGE, false, { resent: false });
  }
  const message = error instanceof Error && error.message ? error.message : fallback;
  return new AntigravityProxyError('RUNTIME_ERROR', message, false, { resent: false });
}

function unexpectedExitMessage(event: RuntimeStopped): string {
  const signal = event.signal ? ` signal ${event.signal}` : '';
  const code = event.code === null ? '' : ` code ${event.code}`;
  return `Antigravity runtime exited${code}${signal}. Affected sessions are stale and uncertain prompts were not resent.`;
}

// Event callbacks can change phase across awaits and synchronous event emission.
function isDead(session: InternalSession): boolean {
  return session.phase === 'dead';
}

function configRank(configId: string, options: readonly SessionConfigOption[]): number {
  if (configId === 'model') return 0;
  return options.some((option) => option.id === configId && option.category === 'model') ? 0 : 1;
}

function isSessionConfigOption(value: unknown): value is SessionConfigOption {
  if (!value || typeof value !== 'object') return false;
  const record = value as Record<string, unknown>;
  if (typeof record.id !== 'string' || typeof record.name !== 'string') return false;
  if (record.type === 'select') return typeof record.currentValue === 'string' && Array.isArray(record.options);
  if (record.type === 'boolean') return typeof record.currentValue === 'boolean';
  return false;
}

function cloneConfigOptions(options: SessionConfigOption[]): SessionConfigOption[] {
  if (options.length === 0) return [];
  return structuredClone(options);
}

function unrefTimer(timer: ReturnType<typeof setTimeout>): void {
  if (typeof timer === 'object' && timer && 'unref' in timer && typeof timer.unref === 'function') timer.unref();
}
