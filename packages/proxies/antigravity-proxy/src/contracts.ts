import type {
  AuthenticateRequest,
  AuthenticateResponse,
  ContentBlock,
  ForkSessionRequest,
  ForkSessionResponse,
  InitializeResponse,
  ListSessionsRequest,
  ListSessionsResponse,
  LoadSessionRequest,
  LoadSessionResponse,
  McpServer,
  NewSessionRequest,
  NewSessionResponse,
  PromptRequest,
  PromptResponse,
  RequestPermissionRequest,
  RequestPermissionResponse,
  ResumeSessionRequest,
  ResumeSessionResponse,
  SessionConfigOption,
  SessionNotification,
} from '@agentclientprotocol/sdk';

import type { AgyLaunchProfile } from './core/agy-options.js';

export type ConfigValue = string | number | boolean | null;
export type ConfigValues = Record<string, ConfigValue>;
export type JsonRecord = Record<string, unknown>;

export interface RuntimeStopped {
  code: number | null;
  signal: NodeJS.Signals | null;
  expected: boolean;
  error?: Error;
}

export type PermissionHandler = (
  request: RequestPermissionRequest,
) => Promise<RequestPermissionResponse>;

export interface AntigravityRuntimeClient {
  readonly negotiated: InitializeResponse | null;
  ensureStarted(): Promise<InitializeResponse>;
  setPermissionHandler(handler: PermissionHandler | null): void;
  on(event: 'sessionUpdate', listener: (notification: SessionNotification) => void): this;
  on(event: 'runtimeStopped', listener: (event: RuntimeStopped) => void): this;
  newSession(params: NewSessionRequest): Promise<NewSessionResponse>;
  loadSession(params: LoadSessionRequest): Promise<LoadSessionResponse>;
  resumeSession(params: ResumeSessionRequest): Promise<ResumeSessionResponse>;
  listSessions(params?: ListSessionsRequest): Promise<ListSessionsResponse>;
  /** ACP session/close on a live runtime that advertises it; false when it
   *  does not (nothing is sent and no runtime is started). */
  closeSession(sessionId: string): Promise<boolean>;
  /** ACP session/fork (agy 1.5.23+): a new native session with the whole
   *  conversation, ready for prompts, without replaying history. */
  forkSession(params: ForkSessionRequest): Promise<ForkSessionResponse>;
  dispatchPrompt(params: PromptRequest): Promise<{ response: Promise<PromptResponse> }>;
  cancel(sessionId: string): Promise<void>;
  setConfigOption(params: { sessionId: string; configId: string; value: string }): Promise<unknown>;
  authenticate(params: AuthenticateRequest): Promise<AuthenticateResponse>;
  stop(): Promise<void>;
}

export type SessionState = 'idle' | 'running' | 'waiting_interaction' | 'stale' | 'closed' | 'error';

export interface ServiceSession {
  id: string;
  nativeSessionId: string;
  cwd: string;
  state: SessionState;
  activeTurnId: string | null;
  configOptions: SessionConfigOption[];
  lastError: string | null;
  createdAt: string;
  updatedAt: string;
}

export interface CreateServiceSession {
  sessionId: string;
  cwd: string;
  nativeSessionId?: string;
  resumeMode?: 'load' | 'resume';
  /** With `resumeMode: 'load'`: keep the history agy replays while loading,
   *  for `takeHistory`, instead of the bounded live update buffer. */
  collectHistory?: boolean;
  /** Create the session as an ACP fork of this native session (whole
   *  conversation). Excludes `nativeSessionId`. */
  forkFromNativeSessionId?: string;
  mcpServers?: McpServer[];
  config?: ConfigValues;
  /** The agy process this session runs in (see `core/lanes.ts`). A service
   *  with one agy process ignores it. */
  launch?: AgyLaunchProfile;
}

export type ResolveTargetOptions = (native: SessionConfigOption[], config: ConfigValues) => Promise<SessionConfigOption[]>;

/** The conversation agy replayed while loading a native session. */
export interface NativeHistory {
  notifications: SessionNotification[];
  /** The oldest updates did not fit the history bound. */
  truncated: boolean;
}

export interface StartServiceTurn {
  sessionId: string;
  turnId: string;
  prompt: ContentBlock[];
  config?: ConfigValues;
  /** Read-only target-model options for preflight; ACP must confirm them after selection. */
  targetOptions?: SessionConfigOption[];
}

export type InteractionOutcome = 'submitted' | 'cancelled' | 'expired' | 'turn_ended' | 'runtime_ended';

export type ServiceEvent =
  | { kind: 'session.changed'; session: ServiceSession }
  | {
    kind: 'native.update';
    sessionId: string;
    turnId?: string;
    notification: SessionNotification;
    replay: boolean;
  }
  | { kind: 'turn.started'; sessionId: string; turnId: string }
  | { kind: 'turn.completed'; sessionId: string; turnId: string; response: PromptResponse }
  | { kind: 'turn.failed'; sessionId: string; turnId: string; error: Error }
  | {
    kind: 'permission.requested';
    sessionId: string;
    turnId: string;
    interactionId: string;
    request: RequestPermissionRequest;
  }
  | {
    kind: 'permission.resolved';
    sessionId: string;
    turnId: string;
    interactionId: string;
    outcome: InteractionOutcome;
    optionId?: string;
  }
  | {
    kind: 'runtime.stopped';
    event: RuntimeStopped;
    /** The Gian sessions of the agy process that stopped, when the service
     *  runs more than one; absent means every session. */
    sessionIds?: string[];
  };

/** True when the Proxy itself answers a permission request with allow once
 *  and no card is shown. `sessionId` is the Gian session id. */
export type AutoAllowPolicy = (sessionId: string, request: RequestPermissionRequest) => boolean;

export interface AntigravityService {
  setEventSink(sink: (event: ServiceEvent) => void): void;
  approveRelayCall?(sessionId: string, tool: string, args: unknown, signal: AbortSignal): Promise<boolean>;
  setAutoAllow?(policy: AutoAllowPolicy | null): void;
  /** True when an attached session should not be hibernated at capacity (e.g. a parent with a live Side Chat). */
  setPinnedChecker?(checker: ((sessionId: string) => boolean) | null): void;
  /** Starts the agy process for `launch` (by default the plain one). */
  initialize(launch?: AgyLaunchProfile): Promise<InitializeResponse>;
  createSession(params: CreateServiceSession, resolveTargetOptions?: ResolveTargetOptions): Promise<ServiceSession>;
  getSession(sessionId: string): ServiceSession;
  /** Re-sync the live session's configOptions from the native runtime (bounded, no-op probe). */
  refreshSessionConfig?(sessionId: string): Promise<ServiceSession>;
  startTurn(params: StartServiceTurn): Promise<{ turnId: string }>;
  interruptTurn(sessionId: string, turnId?: string): Promise<void>;
  /** Send a message into the running turn (`turn.steer`). */
  steerTurn(params: { sessionId: string; turnId: string; prompt: readonly unknown[] }): Promise<void>;
  respondPermission(params: {
    sessionId: string;
    interactionId: string;
    optionId?: string;
    cancelled?: boolean;
  }): void;
  closeSession(sessionId: string): Promise<void>;
  /** The history collected for this session's load, once; null otherwise. */
  takeHistory(sessionId: string): NativeHistory | null;
  listNativeSessions(params?: ListSessionsRequest): Promise<ListSessionsResponse>;
  close(): Promise<void>;
}

export interface WireEventDraft {
  method: string;
  data: JsonRecord;
}

export interface ProjectionContext {
  sessionId: string;
  turnId: string;
  /** The session's workspace, for tool titles that name files. */
  cwd?: string;
  text: Map<string, string>;
  activities: Map<string, JsonRecord>;
  usage: JsonRecord;
}

export interface GianConfigOption {
  id: string;
  displayName: string;
  description?: string;
  binding: 'session' | 'turn';
  role?: string;
  modeKind?: 'gian-preset' | 'provider-native';
  control: 'select' | 'boolean' | 'number' | 'text';
  required: boolean;
  defaultValue: ConfigValue;
  choices?: Array<{ value: ConfigValue; displayName: string; description?: string }>;
}
