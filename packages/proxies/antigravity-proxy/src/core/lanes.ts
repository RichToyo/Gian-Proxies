import type { InitializeResponse, ListSessionsRequest, ListSessionsResponse } from '@agentclientprotocol/sdk';

import type {
  AntigravityService,
  AutoAllowPolicy,
  CreateServiceSession,
  NativeHistory,
  ResolveTargetOptions,
  ServiceEvent,
  ServiceSession,
  StartServiceTurn,
} from '../contracts.js';
import { agyLaunchKey, PLAIN_AGY_LAUNCH_KEY, type AgyLaunchProfile } from './agy-options.js';
import { AntigravityProxyError } from './errors.js';

/** One agy process profile and the service in front of its process. */
export interface AgyLaneService extends AntigravityService {
  /** Stops the process when no session is attached to it. */
  releaseIdle?(): Promise<void>;
}

interface Lane {
  key: string;
  service: AgyLaneService;
  /** Gian sessions created in this lane (closed ones too, until re-created elsewhere). */
  sessions: Set<string>;
  /** Creates in flight. */
  pending: number;
}

/**
 * Runs each agy launch profile in an agy process of its own. agy reads its
 * permission settings once per process, so conversations that need
 * different ones cannot share a process: a bot's conversations and the
 * Workers they start run in a process that never asks, and the user's chats
 * run in a process per combination of the options chosen for them. Each
 * process has its own `AntigravityProxyService`; this routes every call to
 * the one that holds the session.
 *
 * A chat keeps the process it was created in. Choosing other options
 * affects the chats created after that and never restarts a running
 * process. A process stops when its last session closes, as before. A fork
 * or Side Chat runs in its parent's process (agy forks and shares MCP
 * connections only within one process); the caller passes the parent's
 * profile. Native session listing uses the plain process.
 */
export class AntigravityLaneRouter implements AntigravityService {
  private readonly lanes = new Map<string, Lane>();
  private readonly routes = new Map<string, Lane>();
  private sink: ((event: ServiceEvent) => void) | null = null;
  private autoAllow: AutoAllowPolicy | null = null;
  private pinnedChecker: ((sessionId: string) => boolean) | null = null;
  private closed = false;

  constructor(private readonly createLane: (profile: AgyLaunchProfile) => AgyLaneService) {}

  setEventSink(sink: (event: ServiceEvent) => void): void {
    this.sink = sink;
  }

  async approveRelayCall(id: string, tool: string, args: unknown, signal: AbortSignal): Promise<boolean> {
    return await this.routed(id).service.approveRelayCall?.(id, tool, args, signal) === true;
  }

  setAutoAllow(policy: AutoAllowPolicy | null): void {
    this.autoAllow = policy;
    for (const lane of this.lanes.values()) lane.service.setAutoAllow?.(policy);
  }

  setPinnedChecker(checker: ((sessionId: string) => boolean) | null): void {
    this.pinnedChecker = checker;
    for (const lane of this.lanes.values()) lane.service.setPinnedChecker?.(checker);
  }

  initialize(launch?: AgyLaunchProfile): Promise<InitializeResponse> {
    return this.lane(launch).service.initialize();
  }

  async createSession(params: CreateServiceSession, resolveTargetOptions?: ResolveTargetOptions): Promise<ServiceSession> {
    const lane = this.lane(params.launch);
    const { launch: _launch, ...rest } = params;
    // Routed before the create so a process exit during it names the session.
    this.route(params.sessionId, lane);
    lane.pending += 1;
    let failed = false;
    try {
      return await lane.service.createSession(rest, resolveTargetOptions);
    } catch (error) {
      failed = true;
      throw error;
    } finally {
      lane.pending -= 1;
      // A process started only for a session that could not attach does not
      // keep running. The plain one is the Proxy's own and stays.
      if (failed && lane.pending === 0 && lane.key !== PLAIN_AGY_LAUNCH_KEY) {
        await lane.service.releaseIdle?.().catch(() => undefined);
      }
    }
  }

  getSession(sessionId: string): ServiceSession {
    return this.routed(sessionId).service.getSession(sessionId);
  }

  refreshSessionConfig(sessionId: string): Promise<ServiceSession> {
    const service = this.routed(sessionId).service;
    return service.refreshSessionConfig
      ? service.refreshSessionConfig(sessionId)
      : Promise.resolve(service.getSession(sessionId));
  }

  startTurn(params: StartServiceTurn): Promise<{ turnId: string }> {
    return this.routed(params.sessionId).service.startTurn(params);
  }

  interruptTurn(sessionId: string, turnId?: string): Promise<void> {
    return this.routed(sessionId).service.interruptTurn(sessionId, turnId);
  }

  steerTurn(params: { sessionId: string; turnId: string; prompt: readonly unknown[] }): Promise<void> {
    return this.routed(params.sessionId).service.steerTurn(params);
  }

  respondPermission(params: { sessionId: string; interactionId: string; optionId?: string; cancelled?: boolean }): void {
    this.routed(params.sessionId).service.respondPermission(params);
  }

  closeSession(sessionId: string): Promise<void> {
    return this.routed(sessionId).service.closeSession(sessionId);
  }

  takeHistory(sessionId: string): NativeHistory | null {
    return this.routes.get(sessionId)?.service.takeHistory(sessionId) ?? null;
  }

  listNativeSessions(params?: ListSessionsRequest): Promise<ListSessionsResponse> {
    // agy keeps every process's conversations in one place.
    return this.lane(undefined).service.listNativeSessions(params);
  }

  async close(): Promise<void> {
    this.closed = true;
    const results = await Promise.allSettled([...this.lanes.values()].map(lane => lane.service.close()));
    const failures = results.flatMap(result => result.status === 'rejected' ? [result.reason as unknown] : []);
    if (failures.length === 1) throw failures[0];
    if (failures.length > 1) throw new AggregateError(failures, 'Antigravity runtime cleanup failed.');
  }

  /** The number of agy process profiles in use (tests). */
  get laneCount(): number {
    return this.lanes.size;
  }

  private lane(profile: AgyLaunchProfile | undefined): Lane {
    const key = agyLaunchKey(profile);
    const existing = this.lanes.get(key);
    if (existing) return existing;
    if (this.closed) {
      throw new AntigravityProxyError('RUNTIME_UNAVAILABLE', 'The Antigravity service is closing. No session was admitted.', false);
    }
    const service = this.createLane(structuredClone(profile ?? {}));
    const lane: Lane = { key, service, sessions: new Set(), pending: 0 };
    service.setEventSink(event => this.forward(lane, event));
    if (this.autoAllow) service.setAutoAllow?.(this.autoAllow);
    if (this.pinnedChecker) service.setPinnedChecker?.(this.pinnedChecker);
    this.lanes.set(key, lane);
    return lane;
  }

  private route(sessionId: string, lane: Lane): void {
    const previous = this.routes.get(sessionId);
    if (previous && previous !== lane) previous.sessions.delete(sessionId);
    lane.sessions.add(sessionId);
    this.routes.set(sessionId, lane);
  }

  private routed(sessionId: string): Lane {
    const lane = this.routes.get(sessionId);
    if (!lane) throw new AntigravityProxyError('SESSION_NOT_FOUND', `Session ${sessionId} is not attached.`, false, { sessionId });
    return lane;
  }

  private forward(lane: Lane, event: ServiceEvent): void {
    if (event.kind === 'session.changed' && this.routes.get(event.session.id) !== lane) return;
    if (event.kind !== 'session.changed' && event.kind !== 'runtime.stopped' && this.routes.get(event.sessionId) !== lane) return;
    this.sink?.(event.kind === 'runtime.stopped' ? { ...event, sessionIds: [...lane.sessions] } : event);
  }
}
