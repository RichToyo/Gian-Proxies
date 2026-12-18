import { botEvidencePageSchema, botEvidenceQuerySchema, botMemoryReadParamsSchema, botMemoryReadResultSchema, botMemorySearchResultSchema } from './bot-cost.js';
import type { z } from 'zod';
import { stagedBotWrites } from './conversations.js';
import { reactionEmojiSchema, type ChannelReaction, type ChannelPage, type ThreadPage } from './bot-channel.js';
import type {
  ApprovalCategory,
  ApprovalMode,
  ConfigOption,
  ConfigValue,
  Executor,
  NativeApprovalOption,
  Session,
  Task,
  Workspace,
} from './model.js';
import { isProxyPluginId } from './plugin-id.js';
import type { UserAgent } from './agents.js';
import type { ComposerDocument, MessageContextItem } from './context.js';
import type { InputItem } from './proxy.js';
import { isScheduleTrigger } from './schedule.js';
import type { GianBrowserTabSnapshot } from './browser.js';

export const GIAN_TOOL_METHODS = [
  'catalog.get_create_options',
  'workspace.list',
  'task.list',
  'task.get',
  'task.create',
  'task.update',
  'session.list',
  'session.get',
  'session.read',
  'session.fork',
  'session.create',
  'session.update',
  'session.assign_task',
  'session.set_subtask_state',
  'session.archive',
  'session.send',
  'session.cancel_delivery',
  'session.wait',
  'session.stop',
  'queue.update',
  'queue.remove',
  'queue.clear',
  'queue.send_now',
  'browser.tabs',
  'browser.open',
  'browser.snapshot',
  'browser.scroll',
  'browser.batch',
  'browser.diagnostics',
  'browser.click',
  'browser.fill',
  'browser.press',
  'browser.wait',
  'browser.evaluate',
  'browser.screenshot',
  'browser.go_back',
  'browser.reload',
  'browser.close',
  'computer.status',
  'computer.screenshot',
  'computer.mouse',
  'computer.keyboard',
  'computer.windows',
  'computer.wait',
  'interaction.list',
  'interaction.respond',
  'pa.routes',
  'pa.status',
  'pa.delegate',
  'pa.progress',
  'pa.connectors.list',
  'pa.connectors.create',
  'pa.connectors.rotate',
  'pa.connectors.revoke',
  'pa.deadline',
  'pa.finish',
  'pa.work',
  'pa.ask',
  'pa.channel.read',
  'pa.channel.react',
  'pa.channel.reply',
  'pa.channel.post',
  'pa.search',
  'pa.bot.update',
  'pa.bots.list',
  'pa.job.cancel',
  'pa.memory.list',
  'pa.memory.write',
  'pa.memory.read',
  'schedule.preview',
  'schedule.create',
  'schedule.list',
  'schedule.get',
  'schedule.update',
  'schedule.pause',
  'schedule.resume',
  'schedule.run_now',
  'schedule.archive',
  'im.messages.send',
  'im.messages.read',
  'im.messages.search',
  'im.messages.manage',
  'im.conversations.list',
  'im.conversations.manage',
] as const;

export type GianToolMethod = (typeof GIAN_TOOL_METHODS)[number];

export const GIAN_TOOL_MUTATION_METHODS = [
  'task.create',
  'task.update',
  'session.fork',
  'session.create',
  'session.update',
  'session.assign_task',
  'session.set_subtask_state',
  'session.archive',
  'session.send',
  'session.cancel_delivery',
  'session.stop',
  'queue.update',
  'queue.remove',
  'queue.clear',
  'queue.send_now',
  'browser.open',
  'browser.click',
  'browser.fill',
  'browser.press',
  'browser.go_back',
  'browser.reload',
  'browser.close',
  'computer.mouse',
  'computer.keyboard',
  'computer.windows',
  'interaction.respond',
  'pa.delegate',
  'pa.progress',
  'pa.connectors.create',
  'pa.connectors.rotate',
  'pa.connectors.revoke',
  'pa.deadline',
  'pa.finish',
  'pa.work',
  'pa.ask',
  'pa.channel.react',
  'pa.channel.reply',
  'pa.channel.post',
  'pa.bot.update',
  'pa.job.cancel',
  'pa.memory.write',
  'schedule.create',
  'schedule.update',
  'schedule.pause',
  'schedule.resume',
  'schedule.run_now',
  'schedule.archive',
  'im.messages.send',
  'im.messages.manage',
  'im.conversations.manage',
] as const satisfies readonly GianToolMethod[];

export type GianToolMutationMethod = (typeof GIAN_TOOL_MUTATION_METHODS)[number];

export const GIAN_TOOL_ERROR_CODES = [
  'INVALID_ARGUMENT',
  'PERMISSION_DENIED',
  'NOT_FOUND',
  'CONFLICT',
  'SESSION_BUSY',
  'SESSION_CLOSED',
  'TASK_NOT_OPEN',
  'TASK_HAS_ACTIVE_SUBTASKS',
  'EXECUTOR_NOT_READY',
  'AGENT_NOT_READY',
  'AGENT_DELETED',
  'CAPABILITY_NOT_SUPPORTED',
  'INTERACTION_ALREADY_RESOLVED',
  'INVALID_INTERACTION_RESPONSE',
  'DELIVERY_NOT_CANCELABLE',
  'IDEMPOTENCY_CONFLICT',
  'PRECONDITION_FAILED',
  'UNKNOWN_OUTCOME',
  'COMMAND_EXPIRED',
  'SCHEDULE_CREATE_REJECTED',
  'TIMEOUT',
  'INTERNAL_ERROR',
] as const;

export type GianToolErrorCode = (typeof GIAN_TOOL_ERROR_CODES)[number];

export interface GianToolCall<P = Record<string, unknown>> {
  request_id: string;
  caller_id: string;
  method: GianToolMethod;
  params: P;
  idempotency_key?: string;
}

export interface GianToolError {
  code: GianToolErrorCode;
  message: string;
  retryable: boolean;
  details?: Record<string, unknown>;
}

export interface GianToolResult<T = unknown> {
  ok: boolean;
  request_id: string;
  data?: T;
  error?: GianToolError;
}

export interface GianToolSessionConfigInput {
  model?: string | null;
  thinking_effort?: string | null;
  approval_mode?: ApprovalMode | null;
  service_tier?: 'fast' | null;
  session?: Record<string, ConfigValue>;
  turn?: Record<string, ConfigValue>;
}

export interface GianToolResolvedSessionConfig {
  agent_id: string | null;
  agent_name: string | null;
  proxy: Executor;
  model: string | null;
  thinking_effort: string | null;
  approval_mode: ApprovalMode | null;
  service_tier: 'fast' | 'flex' | null;
  session: Record<string, ConfigValue>;
  turn: Record<string, ConfigValue>;
}

export interface GianToolCatalogAgent {
  id: string;
  name: string;
  /** Live identity: the open plugin id every realtime entry keys on. */
  plugin_id: string;
  /** Legacy official-kind alias; null for pure-plugin Agents. Never means
   *  "not ready" — readiness is the `ready` field. */
  proxy: UserAgent['proxy'];
  ready: boolean;
  defaults: {
    model: string | null;
    thinking: string | null;
    mode: string | null;
    /** Agent defaults for role-less catalog options; `null` deletes a key
     *  when echoed back in a defaults patch. */
    option_defaults: Record<string, ConfigValue | null>;
  };
  models: Array<{
    id: string;
    label: string;
    is_default: boolean;
    supported_thinking: string[];
  }>;
  modes: Array<{ id: string; label: string; is_default: boolean }>;
  config_kind: 'gian' | 'executor-native';
  session_config: ConfigOption[];
  turn_config: ConfigOption[];
}

export interface GianPaRouteInput {
  difficulty: 'simple' | 'standard' | 'complex';
  agent_id?: string;
  model?: string;
  effort?: string;
  required_capabilities?: string[];
  deadline_at?: string;
  estimated_minutes?: number;
}

export type GianToolAgentSnapshot = Pick<UserAgent, 'id' | 'name' | 'proxy' | 'defaults'>;

export interface GianToolCreateOptions {
  workspaces: Array<Pick<Workspace, 'id' | 'name' | 'path'>>;
  agents: GianToolCatalogAgent[];
}

export interface GianToolMessage {
  role: 'user' | 'assistant';
  text: string;
  created_at?: string;
}

export interface GianToolTurn {
  id: string;
  turn_number: number;
  status: 'running' | 'completed' | 'error' | 'stopped';
  created_at: string;
  completed_at: string | null;
  config_snapshot?: GianToolResolvedSessionConfig;
  messages?: GianToolMessage[];
  interactions?: GianToolTurnInteraction[];
}

export interface GianToolTurnInteraction {
  id: string;
  kind: 'approval' | 'question' | 'exit_plan_mode' | 'native_choice';
  description: string;
  status: 'pending' | 'resolved';
  decision?: string;
}

export interface GianToolInteractionQuestion {
  id: string;
  prompt: string;
  multiple: boolean;
  input_type?: 'text' | 'multiline_text' | 'single_select' | 'multi_select' | 'boolean';
  options: Array<{ value: string; label: string; description?: string }>;
}

export interface GianToolInteraction {
  id: string;
  session_id: string;
  turn_id: string;
  kind: 'approval' | 'question' | 'exit_plan_mode' | 'native_choice';
  category: ApprovalCategory;
  risk: 'low' | 'medium' | 'high';
  description: string;
  subject?: string;
  questions?: GianToolInteractionQuestion[];
  native_options?: NativeApprovalOption[];
  /** Standard decisions only. Empty for native_choice; use native_options instead. */
  allowed_decisions: string[];
  created_at: string;
}

export interface GianToolDelivery {
  delivery_id: string;
  state: 'started' | 'queued' | 'steered' | 'completed' | 'error' | 'stopped' | 'cancelled' | 'unknown';
  session_id: string;
  turn_id?: string;
  turn_number?: number;
  queue_id?: string;
  config_snapshot?: GianToolResolvedSessionConfig;
}

export interface GianToolQueueEntry {
  id: string;
  session_id: string;
  text: string;
  items?: InputItem[];
  context_items?: MessageContextItem[];
  composer_document?: ComposerDocument;
  created_at: string;
  delivery_id?: string;
}

export interface GianToolQueueReplacement {
  queue: GianToolQueueEntry[];
  queue_revision: string;
}

export interface GianToolSendQueuedNowReceipt extends GianToolQueueReplacement {
  mode: 'noop' | 'started' | 'steered';
  affected: Array<{
    queue_id: string;
    delivery_id?: string;
    state: 'started' | 'steered';
    turn_id: string;
    turn_number: number;
  }>;
}

export interface GianToolMethodParams {
  'catalog.get_create_options': { refresh?: boolean };
  'workspace.list': Record<string, never>;
  'task.list': { statuses?: Array<'open' | 'done' | 'archived'>; include_sessions?: boolean };
  'task.get': { task_id: string };
  'task.create': { name: string; description?: string | null };
  'task.update': {
    task_id: string;
    name?: string;
    description?: string | null;
    status?: 'open' | 'done' | 'archived';
    pinned?: boolean;
  };
  'session.list': {
    task_id?: string | null;
    workspace_id?: string | null;
    agent_id?: string | null;
    proxy?: Executor;
    status?: Array<'new' | 'running' | 'pending' | 'error' | 'done'>;
    archived?: 'active' | 'archived' | 'all';
    limit?: number;
  };
  'pa.routes': GianPaRouteInput;
  'pa.status': { mode?: 'full' | 'summary' } | z.infer<typeof botEvidenceQuerySchema>;
  /** `job_id`: the bot's work item the Worker belongs to (optional). */
  'pa.delegate': GianPaRouteInput & { title: string; spec: string; reason: string; job_id?: string;
    /** Optional existing DM thread root ID to bind a background turn and Worker to. */
    root_id?: string;
    /** The plan step (0-based index or its title) the Worker works on. */
    step?: number | string };
  'pa.connectors.list': Record<string, never>;
  'pa.connectors.create': { name: string; description?: string; wake?: boolean };
  'pa.connectors.rotate': { binding_id: string };
  'pa.connectors.revoke': { binding_id: string };
  'pa.deadline': { due_at: string; note: string; assignment_id?: string; job_id?: string };
  'pa.progress': { note: string };
  /** Without `job_id`, closes the bot's only open work item. */
  'pa.finish': { summary: string; job_id?: string; outcome?: 'succeeded' | 'failed' };
  /** Opens a work item (title, goal) inside the bot; it has no chat. */
  'pa.work': { title: string; goal?: string };
  /** A Needs-you item for the owner; the answer returns to the bot. */
  'pa.ask': { question: string; options?: string[]; job_id?: string; session_id?: string; interaction_id?: string };
  /** Searches the bot's own history: its conversation, its Workers'
   *  transcripts and its pre-0.7 job chats. */
  'pa.memory.read': z.infer<typeof botMemoryReadParamsSchema>;
  'pa.bot.update': {
    bot_id?: string;
    name?: string;
    instructions?: string;
    workspace_id?: string;
    dm_visibility?: 'private' | 'public';
    allow_external_channels?: boolean;
    paused?: boolean;
    look?: { kind?: string; letter?: string; color?: string; image?: string; dataUrl?: string };
    avatar_path?: string;
  };
  'pa.bots.list': Record<string, never>;
  'pa.job.cancel': { job_id: string };
  'pa.memory.list': Record<string, never>;
  'pa.memory.write': { path: string; content: string; mode?: 'overwrite' | 'append' };
  'pa.search': { query: string; limit?: number; scope?: 'memory' };
  'pa.channel.read': { channel_id?: string; epoch?: string; root_id?: string; cursor?: string; around?: string; limit?: number };
  'pa.channel.reply': z.input<(typeof stagedBotWrites)['pa.channel.reply']['params']>;
  'pa.channel.post': z.input<(typeof stagedBotWrites)['pa.channel.post']['params']>;
  'pa.channel.react': { entry_id:string; emoji:ChannelReaction['emoji']; present:boolean };
  'session.get': { session_id: string };
  'session.read': {
    session_id: string;
    before_turn?: number | null;
    turns?: number;
    view?: 'messages' | 'events';
  };
  'session.fork': { session_id: string; name?: string; turn_id?: string };
  'session.create': {
    workspace_id: string;
    task_id?: string;
    agent_id: string;
    name?: string;
    config?: GianToolSessionConfigInput;
  };
  'session.update': {
    session_id: string;
    name?: string;
    config?: GianToolSessionConfigInput;
    expected_session_revision?: string;
  };
  'session.assign_task': { session_id: string; task_id: string };
  'session.set_subtask_state': { session_id: string; state: 'completed' | 'open' };
  'session.archive': { session_id: string; archived: boolean };
  'session.send': {
    session_id: string;
    text: string;
    busy?: 'queue' | 'fail' | 'steer';
    items?: InputItem[];
    context_items?: MessageContextItem[];
    composer_document?: ComposerDocument;
    /** Prepared send-translation receipt id (TranslationService record), or
     *  'original' for an explicit untranslated send. Revalidated Host-side
     *  against the exact source text/document before dispatch. */
    translation_id?: string;
  };
  'session.cancel_delivery': { delivery_id: string };
  'session.wait': {
    session_id: string;
    delivery_id?: string;
    until?: Array<'interaction' | 'turn_terminal'>;
    timeout_ms?: number;
  };
  'session.stop': { session_id: string; expected_session_revision?: string };
  'queue.update': {
    session_id: string;
    queue_id: string;
    text: string;
    expected_queue_revision?: string;
  };
  'queue.remove': { session_id: string; queue_id: string; expected_queue_revision?: string };
  'queue.clear': { session_id: string; expected_queue_revision?: string };
  'queue.send_now': { session_id: string; expected_queue_revision?: string };
  'browser.tabs': Record<string, never>;
  'browser.open': { url: string; tab_id?: string; activate?: boolean };
  'browser.snapshot': {
    tab_id: string;
    max_nodes?: number;
    interactive_only?: boolean;
    max_depth?: number;
    subtree?: string;
    diff?: boolean;
  };
  'browser.scroll': { tab_id: string; delta_x?: number; delta_y?: number; ref?: string };
  'browser.batch': {
    tab_id: string;
    operations: Array<{
      method: 'browser.snapshot' | 'browser.click' | 'browser.fill' | 'browser.press' | 'browser.wait' | 'browser.evaluate' | 'browser.screenshot' | 'browser.scroll' | 'browser.diagnostics';
      params?: Record<string, unknown>;
    }>;
    stop_on_error?: boolean;
  };
  'browser.diagnostics': {
    tab_id: string;
    kind?: 'console' | 'network' | 'errors';
    clear?: boolean;
    limit?: number;
  };
  'browser.click': { tab_id: string; snapshot_id: string; ref: string };
  'browser.fill': { tab_id: string; snapshot_id: string; ref: string; text: string };
  'browser.press': { tab_id: string; key: string; snapshot_id?: string; ref?: string };
  'browser.wait': {
    tab_id: string;
    condition?: 'load' | 'text';
    text?: string;
    timeout_ms?: number;
  };
  'browser.evaluate': { tab_id: string; expression: string };
  'browser.screenshot': { tab_id: string; max_width?: number };
  'browser.go_back': { tab_id: string };
  'browser.reload': { tab_id: string; ignore_cache?: boolean };
  'browser.close': { tab_id: string };
  'computer.status': Record<string, never>;
  'computer.screenshot': { display_id?: number; region?: { x: number; y: number; width: number; height: number } };
  'computer.mouse': { action: 'move' | 'click' | 'double_click' | 'right_click' | 'drag' | 'scroll'; x: number; y: number; to_x?: number; to_y?: number; delta_x?: number; delta_y?: number; display_id?: number };
  'computer.keyboard': { action: 'type' | 'key_combo'; text?: string; keys?: string[] };
  'computer.windows': { action: 'list' | 'focus'; app_name?: string; window_title?: string };
  'computer.wait': { ms: number };
  'interaction.list': { session_id?: string };
  'interaction.respond': {
    session_id: string;
    interaction_id: string;
    expected_interaction_revision?: string;
    decision?:
      | 'allow_once'
      | 'allow_session'
      | 'decline'
      | 'accept_with_auto'
      | 'accept_with_ask'
      | 'keep_planning';
    answers?: Record<string, string | boolean | string[]>;
    native_option_id?: string;
  };
  'schedule.preview': {
    trigger: import('./schedule.js').ScheduleTrigger;
    timezone: string;
    after?: string;
    limit?: number;
  };
  'schedule.create': {
    name: string;
    prompt: string;
    trigger: import('./schedule.js').ScheduleTrigger;
    timezone: string;
    misfire_policy?: 'skip' | 'run_once';
    /** How long the Tool call waits for the user's decision (5 min default). */
    confirmation_timeout_ms?: number;
  };
  'schedule.list': {
    status?: Array<'active' | 'paused' | 'completed' | 'archived'>;
    limit?: number;
    cursor?: string;
    /** Host-internal: the access controller forces this onto the caller's
     *  own Session. Explicit values from actors are denied before here. */
    control_session_id?: string;
  };
  'schedule.get': { schedule_id: string; include_runs?: boolean };
  'schedule.update': {
    schedule_id: string;
    expected_revision: number;
    name?: string;
    prompt?: string;
    trigger?: import('./schedule.js').ScheduleTrigger;
    timezone?: string;
    misfire_policy?: 'skip' | 'run_once';
  };
  'schedule.pause': { schedule_id: string; expected_revision?: number };
  'schedule.resume': { schedule_id: string; expected_revision?: number };
  'schedule.run_now': { schedule_id: string };
  'schedule.archive': { schedule_id: string; expected_revision?: number };
  'im.messages.send': { conversation_id?: string; text: string; root_id?: string; also_send?: boolean; mentioned_bot_ids?: string[]; attachment_paths?: string[] };
  'im.messages.read': { conversation_id?: string; root_id?: string; cursor?: string; limit?: number };
  'im.messages.search': { conversation_id?: string; query: string; limit?: number };
  'im.messages.manage': { conversation_id?: string; message_id: string; action: 'edit' | 'delete' | 'react' | 'pin' | 'unpin' | 'later' | 'done' | 'forward'; text?: string; emoji?: string; present?: boolean; target_conversation_id?: string };
  'im.conversations.list': { query?: string; kind?: 'all' | 'dm' | 'channel'; include_discoverable?: boolean };
  'im.conversations.manage': { action: 'create_channel' | 'update_channel' | 'join' | 'leave' | 'add_members' | 'remove_member' | 'open_dm'; conversation_id?: string; name?: string; topic?: string; discoverable?: boolean; member_ids?: string[]; target_bot_id?: string; target_member_id?: string };
}

export interface GianBotConnector {
  managed: boolean;
  send_command?: string;
  id: string;
  name: string;
  description: string;
  wake: boolean;
  createdAt: number;
  lastEventAt: number | null;
  creatorBotId: string | null;
}
export interface GianConnectorSender {
  binding: GianBotConnector;
  send_command: string;
  example: string;
}
export interface GianToolMethodData {
  'pa.connectors.list': { bindings: GianBotConnector[] };
  'pa.connectors.create': GianConnectorSender;
  'pa.connectors.rotate': GianConnectorSender;
  'pa.connectors.revoke': { revoked: boolean };
  'catalog.get_create_options': GianToolCreateOptions;
  'workspace.list': Record<string, unknown>;
  'task.list': { tasks: Array<Task & { sessions?: Session[] }> };
  'task.get': { task: Task; sessions: Session[] };
  'task.create': { task: Task };
  'task.update': { task: Task; sessions: Session[] };
  'session.list': { sessions: Session[] };
  'session.get': Record<string, unknown>;
  'session.read': Record<string, unknown>;
  'session.fork': Record<string, unknown>;
  'session.create': {
    session: Session;
    agent: GianToolAgentSnapshot;
    resolved_config: GianToolResolvedSessionConfig;
  };
  'session.update': Record<string, unknown>;
  'session.assign_task': { session: Session };
  'session.set_subtask_state': { session: Session };
  'session.archive': { session: Session };
  'session.send': GianToolDelivery;
  'session.cancel_delivery': GianToolDelivery;
  'session.wait': Record<string, unknown>;
  'session.stop': { already_idle: boolean };
  'queue.update': { entry: GianToolQueueEntry } & GianToolQueueReplacement;
  'queue.remove': { removed: GianToolQueueEntry } & GianToolQueueReplacement;
  'queue.clear': { removed: GianToolQueueEntry[] } & GianToolQueueReplacement;
  'queue.send_now': GianToolSendQueuedNowReceipt;
  'browser.tabs': { revision: number; tabs: GianBrowserTabSnapshot[]; driver?: 'agent-browser' | 'legacy-cdp'; driver_note?: string };
  'browser.open': { tab: GianBrowserTabSnapshot; driver?: 'agent-browser' | 'legacy-cdp' };
  'browser.snapshot': {
    tab_id: string;
    page_generation: number;
    snapshot_id: string;
    url: string;
    title: string;
    tree: string;
    truncated: boolean;
    driver?: 'agent-browser' | 'legacy-cdp';
    diff?: boolean;
  };
  'browser.scroll': { tab_id: string; delta_x: number; delta_y: number; url: string; status: string; driver?: 'agent-browser' | 'legacy-cdp' };
  'browser.batch': { tab_id: string; results: Array<{ method: string; ok: boolean; data?: unknown; error?: { code: string; message: string } }>; driver?: 'agent-browser' | 'legacy-cdp' };
  'browser.diagnostics': { tab_id: string; diagnostics: Record<string, unknown>; driver?: 'agent-browser' | 'legacy-cdp' };
  'browser.click': { tab_id: string; clicked: true; url?: string; status?: string; driver?: 'agent-browser' | 'legacy-cdp' };
  'browser.fill': { tab_id: string; filled: true; url?: string; status?: string; driver?: 'agent-browser' | 'legacy-cdp' };
  'browser.press': { tab_id: string; pressed: string; url?: string; status?: string; driver?: 'agent-browser' | 'legacy-cdp' };
  'browser.wait': { tab_id: string; condition: 'load' | 'text'; satisfied: true };
  'browser.evaluate': { tab_id: string; value: unknown };
  'browser.screenshot': {
    tab_id: string;
    mime?: 'image/png';
    path?: string;
    mime_type?: 'image/png';
    base64?: string;
    width: number;
    height: number;
    driver?: 'agent-browser' | 'legacy-cdp';
  };
  'browser.go_back': { tab: GianBrowserTabSnapshot };
  'browser.reload': { tab: GianBrowserTabSnapshot };
  'browser.close': { tab_id: string; closed: true };
  'computer.status': Record<string, unknown>;
  'computer.screenshot': Record<string, unknown>;
  'computer.mouse': Record<string, unknown>;
  'computer.keyboard': Record<string, unknown>;
  'computer.windows': Record<string, unknown>;
  'computer.wait': Record<string, unknown>;
  'interaction.list': { interactions: GianToolInteraction[] };
  'interaction.respond': { interaction_id: string; resolved: true };
  'schedule.preview': import('./schedule.js').SchedulePreviewResponse;
  'pa.routes': { candidates: Array<{agentId:string; agentName:string; model:string|null; effort:string|null; reasons:string[]}> };
  'pa.delegate': { assignment_id:string; session_id:string; delivery_id:string; agent_id:string; model:string|null; effort:string|null };
  /** `automation_id`: the one-shot Automation carrying the follow-up. */
  'pa.deadline': { timer_id:string; due_at:string; automation_id?:string };
  'pa.finish': { job_id:string; status:'done' };
  'pa.work': { job_id:string; status:string };
  'pa.ask': { ask_id:string; status:string };
  'pa.channel.read': ChannelPage | ThreadPage | import('./conversations.js').ConversationHistory | import('./conversations.js').ConversationThread;
  'pa.channel.reply': z.infer<(typeof stagedBotWrites)['pa.channel.reply']['result']>;
  'pa.channel.post': z.infer<(typeof stagedBotWrites)['pa.channel.post']['result']>;
  'pa.channel.react': {version:1;entryId:string;revision:number;reactions:ChannelReaction[]};
  'pa.memory.read': z.infer<typeof botMemoryReadResultSchema>;
  'pa.search': z.infer<typeof botMemorySearchResultSchema> | { scope?: 'history'; results: Array<{ session_id:string; scope:'bot'|'worker'|'history'; title:string; turn:number|null;
    role:string; excerpt:string; at:string }>; complete:boolean };
  /** Bot-level since 0.7: `job_id` is the only open work item, if exactly
   *  one is open, and `status` the bot's activity. */
  'pa.status': z.infer<typeof botEvidencePageSchema> | import('./bot-cost.js').BotStatusSummary | {mode?:'full'; job_id:string|null; status:string; bot_id?:string;
    work_items?:Array<{job_id:string; title:string; goal:string; status:string}>;
    open_questions?:Array<{ask_id:string; question:string; session_id:string|null; interaction_id:string|null}>;
    follow_ups?:Array<{timer_id:string; due_at:string; note:string; job_id:string|null; assignment_id:string|null; status:string}>;
    connector_facts:Array<{source:'connector';kind:string;at:number;data_excerpt:string}>;
    assignments:Array<{assignment_id:string; session_id:string; delivery_id:string; status:string; title:string; agent_id:string|null; model:string|null; effort:string|null; recent_note:string|null; note_at:number|null; job_id?:string|null;
      /** The Worker's last turn ended by asking something; it waits. */
      awaiting_reply?:boolean}>};
  'pa.progress': { assignment_id:string; event_id:string };
  'pa.bot.update': Record<string, unknown>;
  'pa.bots.list': Record<string, unknown>;
  'pa.job.cancel': Record<string, unknown>;
  'pa.memory.list': Record<string, unknown>;
  'pa.memory.write': Record<string, unknown>;
  'schedule.create': {
    schedule: import('./schedule.js').Schedule;
    confirmation_id: string;
  };
  'schedule.list': import('./schedule.js').ScheduleListResponse;
  'schedule.get': {
    schedule: import('./schedule.js').Schedule;
    runs?: import('./schedule.js').ScheduleRun[];
  };
  'schedule.update': { schedule: import('./schedule.js').Schedule };
  'schedule.pause': { schedule: import('./schedule.js').Schedule };
  'schedule.resume': { schedule: import('./schedule.js').Schedule };
  'schedule.run_now': { run: import('./schedule.js').ScheduleRun };
  'schedule.archive': { schedule: import('./schedule.js').Schedule };
  'im.messages.send': Record<string, unknown>;
  'im.messages.read': Record<string, unknown>;
  'im.messages.search': Record<string, unknown>;
  'im.messages.manage': Record<string, unknown>;
  'im.conversations.list': Record<string, unknown>;
  'im.conversations.manage': Record<string, unknown>;
}

const METHODS = new Set<string>(GIAN_TOOL_METHODS);
const MUTATIONS = new Set<string>(GIAN_TOOL_MUTATION_METHODS);
const ERROR_CODES = new Set<string>(GIAN_TOOL_ERROR_CODES);
const TASK_STATUSES = new Set(['open', 'done', 'archived']);
const SESSION_STATUSES = new Set(['new', 'running', 'pending', 'error', 'done']);
const APPROVAL_MODES = new Set(['plan', 'ask', 'auto', 'custom', 'full-access']);
const DECISIONS = new Set([
  'allow_once',
  'allow_session',
  'decline',
  'accept_with_auto',
  'accept_with_ask',
  'keep_planning',
]);

function invalid(message: string): never {
  throw new Error(message);
}

function record(value: unknown, label: string): Record<string, unknown> {
  if (!value || typeof value !== 'object' || Array.isArray(value)) invalid(`${label} must be an object`);
  return value as Record<string, unknown>;
}

function exact(value: Record<string, unknown>, allowed: readonly string[], label: string): void {
  const allowedSet = new Set(allowed);
  const unknown = Object.keys(value).filter(key => !allowedSet.has(key));
  if (unknown.length > 0) invalid(`${label} has unknown field: ${unknown[0]}`);
}

function string(value: unknown, label: string, nonEmpty = true): string {
  if (typeof value !== 'string' || (nonEmpty && value.trim().length === 0)) {
    invalid(`${label} must be ${nonEmpty ? 'a non-empty ' : ''}string`);
  }
  return value as string;
}

function optionalString(value: unknown, label: string, nullable = false): void {
  if (value === undefined || (nullable && value === null)) return;
  string(value, label, false);
}

function optionalBoolean(value: unknown, label: string): void {
  if (value !== undefined && typeof value !== 'boolean') invalid(`${label} must be a boolean`);
}

function paInstant(value: unknown): void {
  if (typeof value !== 'string' || !/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}(?::\d{2}(?:\.\d+)?)?(?:Z|[+-]\d{2}:\d{2})$/i.test(value)
    || !Number.isFinite(Date.parse(value))) invalid('PA deadline must be an ISO instant with a timezone');
}

function finiteInteger(value: unknown, label: string, min: number, max: number): void {
  if (!Number.isInteger(value) || (value as number) < min || (value as number) > max) {
    invalid(`${label} must be an integer from ${min} to ${max}`);
  }
}

function enumValue(value: unknown, values: Set<string>, label: string): void {
  if (typeof value !== 'string' || !values.has(value)) invalid(`${label} is invalid`);
}

function enumArray(value: unknown, values: Set<string>, label: string): void {
  if (!Array.isArray(value) || value.length === 0) invalid(`${label} must be a non-empty array`);
  for (const item of value) enumValue(item, values, `${label} item`);
}

function configValues(value: unknown, label: string): void {
  if (value === undefined) return;
  const input = record(value, label);
  for (const [key, item] of Object.entries(input)) {
    string(key, `${label} key`);
    if (item !== null && typeof item !== 'string' && typeof item !== 'boolean' && typeof item !== 'number') {
      invalid(`${label}.${key} has an unsupported value`);
    }
    if (typeof item === 'number' && !Number.isFinite(item)) invalid(`${label}.${key} must be finite`);
  }
}

function sessionConfig(value: unknown, label: string): void {
  if (value === undefined) return;
  const input = record(value, label);
  exact(input, ['model', 'thinking_effort', 'approval_mode', 'service_tier', 'session', 'turn'], label);
  optionalString(input['model'], `${label}.model`, true);
  optionalString(input['thinking_effort'], `${label}.thinking_effort`, true);
  if (input['approval_mode'] !== undefined && input['approval_mode'] !== null) {
    enumValue(input['approval_mode'], APPROVAL_MODES, `${label}.approval_mode`);
  }
  if (input['service_tier'] !== undefined && input['service_tier'] !== null && input['service_tier'] !== 'fast') {
    invalid(`${label}.service_tier is invalid`);
  }
  configValues(input['session'], `${label}.session`);
  configValues(input['turn'], `${label}.turn`);
}

function requireId(input: Record<string, unknown>, key: string, label = 'params'): void {
  string(input[key], `${label}.${key}`);
}

function inputItems(value: unknown, label: string): void {
  if (value === undefined) return;
  if (!Array.isArray(value) || value.length > 32) invalid(`${label} must be an array of at most 32 items`);
  for (const [index, item] of value.entries()) {
    const entry = record(item, `${label}[${index}]`);
    const type = entry['type'];
    if (type === 'text') {
      exact(entry, ['type', 'text'], `${label}[${index}]`);
      string(entry['text'], `${label}[${index}].text`, false);
    } else if (type === 'localImage' || type === 'localFile') {
      exact(entry, ['type', 'path', 'name', 'mime', 'size'], `${label}[${index}]`);
      string(entry['path'], `${label}[${index}].path`);
      optionalString(entry['name'], `${label}[${index}].name`);
      optionalString(entry['mime'], `${label}[${index}].mime`);
      if (entry['size'] !== undefined && (!Number.isInteger(entry['size']) || (entry['size'] as number) < 0)) {
        invalid(`${label}[${index}].size must be a non-negative integer`);
      }
    } else if (type === 'skill') {
      exact(entry, ['type', 'name', 'path'], `${label}[${index}]`);
      string(entry['name'], `${label}[${index}].name`);
      string(entry['path'], `${label}[${index}].path`);
    } else {
      invalid(`${label}[${index}].type is invalid`);
    }
  }
}

function contextItems(value: unknown, label: string): void {
  if (value === undefined) return;
  if (!Array.isArray(value) || value.length > 16) invalid(`${label} must be an array of at most 16 items`);
  for (const [index, item] of value.entries()) {
    const entry = record(item, `${label}[${index}]`);
    const type = entry['type'];
    if (type === 'pastedText') {
      exact(entry, ['type', 'id', 'text', 'lineCount', 'byteSize', 'origin'], `${label}[${index}]`);
      string(entry['id'], `${label}[${index}].id`);
      string(entry['text'], `${label}[${index}].text`, false);
      finiteInteger(entry['lineCount'], `${label}[${index}].lineCount`, 0, Number.MAX_SAFE_INTEGER);
      finiteInteger(entry['byteSize'], `${label}[${index}].byteSize`, 0, Number.MAX_SAFE_INTEGER);
      if (entry['origin'] !== undefined && entry['origin'] !== 'selection') {
        invalid(`${label}[${index}].origin is invalid`);
      }
    } else if (type === 'folder' || type === 'file') {
      exact(entry, ['type', 'id', 'path', 'name'], `${label}[${index}]`);
      string(entry['id'], `${label}[${index}].id`);
      string(entry['path'], `${label}[${index}].path`);
      string(entry['name'], `${label}[${index}].name`);
    } else if (type === 'session') {
      exact(entry, ['type', 'id', 'sessionId', 'title', 'workspaceName'], `${label}[${index}]`);
      string(entry['id'], `${label}[${index}].id`);
      string(entry['sessionId'], `${label}[${index}].sessionId`);
      string(entry['title'], `${label}[${index}].title`);
      if (entry['workspaceName'] !== undefined) {
        string(entry['workspaceName'], `${label}[${index}].workspaceName`);
      }
    } else if (type === 'browserElement') {
      if (typeof entry['id'] !== 'string') invalid(`${label}[${index}].id must be a string`);
    } else {
      invalid(`${label}[${index}].type is invalid`);
    }
  }
}

function composerDocument(value: unknown, label: string): void {
  if (value === undefined) return;
  const entry = record(value, label);
  exact(entry, ['version', 'segments'], label);
  if (entry['version'] !== 1) invalid(`${label}.version is invalid`);
  if (!Array.isArray(entry['segments'])) invalid(`${label}.segments must be an array`);
}

const TRIGGER_INVALID = 'params.trigger is invalid: use exactly {kind:"once", at} or {kind:"cron", expression} '
  + 'or {kind:"interval", every_ms (300000 to 31536000000), anchor_at}, with RFC 3339 instants and no other fields';

export function isGianToolMutation(method: GianToolMethod): method is GianToolMutationMethod {
  return MUTATIONS.has(method);
}

export function validateGianToolParams<M extends GianToolMethod>(
  method: M,
  value: unknown,
): GianToolMethodParams[M] {
  const input = record(value, 'params');
  switch (method) {
    case 'catalog.get_create_options':
      exact(input, ['refresh'], 'params');
      optionalBoolean(input['refresh'], 'params.refresh');
      break;
    case 'task.list':
      exact(input, ['statuses', 'include_sessions'], 'params');
      if (input['statuses'] !== undefined) enumArray(input['statuses'], TASK_STATUSES, 'params.statuses');
      optionalBoolean(input['include_sessions'], 'params.include_sessions');
      break;
    case 'task.get':
      exact(input, ['task_id'], 'params'); requireId(input, 'task_id');
      break;
    case 'task.create':
      exact(input, ['name', 'description'], 'params'); requireId(input, 'name');
      optionalString(input['description'], 'params.description', true);
      break;
    case 'task.update':
      exact(input, ['task_id', 'name', 'description', 'status', 'pinned'], 'params');
      requireId(input, 'task_id');
      if (input['name'] !== undefined) string(input['name'], 'params.name');
      optionalString(input['description'], 'params.description', true);
      if (input['status'] !== undefined) enumValue(input['status'], TASK_STATUSES, 'params.status');
      optionalBoolean(input['pinned'], 'params.pinned');
      if (Object.keys(input).length === 1) invalid('task.update requires at least one of name, description, status or pinned besides task_id');
      break;
    case 'session.list':
      exact(input, ['task_id', 'workspace_id', 'agent_id', 'proxy', 'status', 'archived', 'limit'], 'params');
      optionalString(input['task_id'], 'params.task_id', true);
      optionalString(input['workspace_id'], 'params.workspace_id', true);
      optionalString(input['agent_id'], 'params.agent_id', true);
      if (input['proxy'] !== undefined && !isProxyPluginId(input['proxy'])) {
        invalid('params.proxy must be a valid pluginId');
      }
      if (input['status'] !== undefined) enumArray(input['status'], SESSION_STATUSES, 'params.status');
      if (input['archived'] !== undefined) enumValue(input['archived'], new Set(['active', 'archived', 'all']), 'params.archived');
      if (input['limit'] !== undefined) finiteInteger(input['limit'], 'params.limit', 1, 200);
      break;
    case 'session.get':
      exact(input, ['session_id'], 'params'); requireId(input, 'session_id');
      break;
    case 'session.read':
      exact(input, ['session_id', 'before_turn', 'turns', 'view'], 'params'); requireId(input, 'session_id');
      if (input['before_turn'] !== undefined && input['before_turn'] !== null) finiteInteger(input['before_turn'], 'params.before_turn', 1, Number.MAX_SAFE_INTEGER);
      if (input['turns'] !== undefined) finiteInteger(input['turns'], 'params.turns', 1, 10);
      if (input['view'] !== undefined) enumValue(input['view'], new Set(['messages', 'events']), 'params.view');
      break;
    case 'session.create':
      exact(input, ['workspace_id', 'task_id', 'agent_id', 'name', 'config'], 'params');
      requireId(input, 'workspace_id'); requireId(input, 'agent_id');
      optionalString(input['task_id'], 'params.task_id');
      optionalString(input['name'], 'params.name');
      sessionConfig(input['config'], 'params.config');
      break;
    case 'session.update':
      exact(input, ['session_id', 'name', 'config', 'expected_session_revision'], 'params'); requireId(input, 'session_id');
      optionalString(input['name'], 'params.name');
      sessionConfig(input['config'], 'params.config');
      optionalString(input['expected_session_revision'], 'params.expected_session_revision');
      if (Object.keys(input).filter(key => key !== 'expected_session_revision').length === 1) {
        invalid('session.update requires name, config or both besides session_id');
      }
      break;
    case 'session.assign_task':
      exact(input, ['session_id', 'task_id'], 'params'); requireId(input, 'session_id'); requireId(input, 'task_id');
      break;
    case 'session.set_subtask_state':
      exact(input, ['session_id', 'state'], 'params'); requireId(input, 'session_id');
      enumValue(input['state'], new Set(['completed', 'open']), 'params.state');
      break;
    case 'session.archive':
      exact(input, ['session_id', 'archived'], 'params'); requireId(input, 'session_id');
      if (typeof input['archived'] !== 'boolean') invalid('params.archived must be a boolean');
      break;
    case 'session.send':
      exact(input, ['session_id', 'text', 'busy', 'items', 'context_items', 'composer_document', 'translation_id'], 'params');
      requireId(input, 'session_id');
      string(input['text'], 'params.text', false);
      if (input['busy'] !== undefined) enumValue(input['busy'], new Set(['queue', 'fail', 'steer']), 'params.busy');
      inputItems(input['items'], 'params.items');
      contextItems(input['context_items'], 'params.context_items');
      composerDocument(input['composer_document'], 'params.composer_document');
      optionalString(input['translation_id'], 'params.translation_id');
      if (
        (input['text'] as string).trim().length === 0
        && !(Array.isArray(input['items']) && input['items'].length > 0)
        && !(Array.isArray(input['context_items']) && input['context_items'].length > 0)
      ) {
        invalid('params.text must be a non-empty string');
      }
      break;
    case 'session.cancel_delivery':
      exact(input, ['delivery_id'], 'params'); requireId(input, 'delivery_id');
      break;
    case 'session.wait':
      exact(input, ['session_id', 'delivery_id', 'until', 'timeout_ms'], 'params'); requireId(input, 'session_id');
      optionalString(input['delivery_id'], 'params.delivery_id');
      if (input['until'] !== undefined) enumArray(input['until'], new Set(['interaction', 'turn_terminal']), 'params.until');
      if (input['timeout_ms'] !== undefined) finiteInteger(input['timeout_ms'], 'params.timeout_ms', 0, 45_000);
      break;
    case 'session.stop':
      exact(input, ['session_id', 'expected_session_revision'], 'params'); requireId(input, 'session_id');
      optionalString(input['expected_session_revision'], 'params.expected_session_revision');
      break;
    case 'queue.update':
      exact(input, ['session_id', 'queue_id', 'text', 'expected_queue_revision'], 'params');
      requireId(input, 'session_id'); requireId(input, 'queue_id'); requireId(input, 'text');
      optionalString(input['expected_queue_revision'], 'params.expected_queue_revision');
      break;
    case 'queue.remove':
      exact(input, ['session_id', 'queue_id', 'expected_queue_revision'], 'params');
      requireId(input, 'session_id'); requireId(input, 'queue_id');
      optionalString(input['expected_queue_revision'], 'params.expected_queue_revision');
      break;
    case 'queue.clear':
      exact(input, ['session_id', 'expected_queue_revision'], 'params'); requireId(input, 'session_id');
      optionalString(input['expected_queue_revision'], 'params.expected_queue_revision');
      break;
    case 'queue.send_now':
      exact(input, ['session_id', 'expected_queue_revision'], 'params'); requireId(input, 'session_id');
      optionalString(input['expected_queue_revision'], 'params.expected_queue_revision');
      break;
    case 'pa.status':
      if (input.mode === 'detail') {
        if (!botEvidenceQuerySchema.safeParse(input).success) invalid('Invalid evidence detail request');
        break;
      }
      exact(input, ['mode'], 'params');
      if (input.mode !== undefined) enumValue(input.mode, new Set(['full', 'summary']), 'params.mode');
      break;
    case 'browser.tabs':
      exact(input, [], 'params');
      break;
    case 'browser.open':
      exact(input, ['url', 'tab_id', 'activate'], 'params');
      string(input['url'], 'params.url');
      optionalString(input['tab_id'], 'params.tab_id');
      optionalBoolean(input['activate'], 'params.activate');
      if ((input['url'] as string).length > 8_192) invalid('params.url must be at most 8192 characters');
      break;
    case 'browser.snapshot':
      exact(input, ['tab_id', 'max_nodes', 'interactive_only', 'max_depth', 'subtree', 'diff'], 'params');
      requireId(input, 'tab_id');
      if (input['max_nodes'] !== undefined) finiteInteger(input['max_nodes'], 'params.max_nodes', 20, 1_000);
      optionalBoolean(input['interactive_only'], 'params.interactive_only');
      if (input['max_depth'] !== undefined) finiteInteger(input['max_depth'], 'params.max_depth', 1, 100);
      optionalString(input['subtree'], 'params.subtree');
      optionalBoolean(input['diff'], 'params.diff');
      break;
    case 'browser.scroll':
      exact(input, ['tab_id', 'delta_x', 'delta_y', 'ref'], 'params');
      requireId(input, 'tab_id');
      if (input['delta_x'] !== undefined) finiteInteger(input['delta_x'], 'params.delta_x', -100_000, 100_000);
      if (input['delta_y'] !== undefined) finiteInteger(input['delta_y'], 'params.delta_y', -100_000, 100_000);
      optionalString(input['ref'], 'params.ref');
      break;
    case 'browser.batch': {
      exact(input, ['tab_id', 'operations', 'stop_on_error'], 'params');
      requireId(input, 'tab_id');
      if (!Array.isArray(input['operations']) || input['operations'].length < 1 || input['operations'].length > 32) {
        invalid('browser.batch requires 1 to 32 operations');
      }
      const methods = new Set(['browser.snapshot', 'browser.click', 'browser.fill', 'browser.press', 'browser.wait', 'browser.evaluate', 'browser.screenshot', 'browser.scroll', 'browser.diagnostics']);
      for (const operation of input['operations'] as unknown[]) {
        if (!operation || typeof operation !== 'object' || Array.isArray(operation)) invalid('Invalid browser.batch operation');
        const item = operation as Record<string, unknown>;
        exact(item, ['method', 'params'], 'operation');
        if (typeof item['method'] !== 'string' || !methods.has(item['method'])) invalid('Unsupported browser.batch method');
        if (item['params'] !== undefined && (!item['params'] || typeof item['params'] !== 'object' || Array.isArray(item['params']))) {
          invalid('browser.batch operation params must be an object');
        }
        validateGianToolParams(item['method'] as GianToolMethod, { ...(item['params'] as Record<string, unknown> ?? {}), tab_id: input['tab_id'] });
      }
      optionalBoolean(input['stop_on_error'], 'params.stop_on_error');
      break;
    }
    case 'browser.diagnostics':
      exact(input, ['tab_id', 'kind', 'clear', 'limit'], 'params');
      requireId(input, 'tab_id');
      if (input['kind'] !== undefined) enumValue(input['kind'], new Set(['console', 'network', 'errors']), 'params.kind');
      optionalBoolean(input['clear'], 'params.clear');
      if (input['limit'] !== undefined) finiteInteger(input['limit'], 'params.limit', 1, 500);
      break;
    case 'browser.click':
      exact(input, ['tab_id', 'snapshot_id', 'ref'], 'params');
      requireId(input, 'tab_id'); requireId(input, 'snapshot_id'); requireId(input, 'ref');
      break;
    case 'browser.fill':
      exact(input, ['tab_id', 'snapshot_id', 'ref', 'text'], 'params');
      requireId(input, 'tab_id'); requireId(input, 'snapshot_id'); requireId(input, 'ref');
      string(input['text'], 'params.text', false);
      if ((input['text'] as string).length > 100_000) invalid('params.text must be at most 100000 characters');
      break;
    case 'browser.press': {
      exact(input, ['tab_id', 'key', 'snapshot_id', 'ref'], 'params');
      requireId(input, 'tab_id'); requireId(input, 'key');
      optionalString(input['snapshot_id'], 'params.snapshot_id');
      optionalString(input['ref'], 'params.ref');
      if ((input['snapshot_id'] === undefined) !== (input['ref'] === undefined)) {
        invalid('browser.press requires snapshot_id and ref together');
      }
      if ((input['key'] as string).length > 100) invalid('params.key must be at most 100 characters');
      break;
    }
    case 'browser.wait':
      exact(input, ['tab_id', 'condition', 'text', 'timeout_ms'], 'params');
      requireId(input, 'tab_id');
      if (input['condition'] !== undefined) enumValue(input['condition'], new Set(['load', 'text']), 'params.condition');
      optionalString(input['text'], 'params.text');
      if ((input['condition'] ?? 'load') === 'text' && input['text'] === undefined) {
        invalid('browser.wait with condition=text requires text');
      }
      if (input['timeout_ms'] !== undefined) finiteInteger(input['timeout_ms'], 'params.timeout_ms', 100, 30_000);
      break;
    case 'browser.evaluate':
      exact(input, ['tab_id', 'expression'], 'params');
      requireId(input, 'tab_id');
      string(input['expression'], 'params.expression');
      if ((input['expression'] as string).length > 100_000) invalid('params.expression must be at most 100000 characters');
      break;
    case 'browser.screenshot':
      exact(input, ['tab_id', 'max_width'], 'params');
      requireId(input, 'tab_id');
      if (input['max_width'] !== undefined) finiteInteger(input['max_width'], 'params.max_width', 320, 2_000);
      break;
    case 'browser.go_back':
    case 'browser.close':
      exact(input, ['tab_id'], 'params');
      requireId(input, 'tab_id');
      break;
    case 'browser.reload':
      exact(input, ['tab_id', 'ignore_cache'], 'params');
      requireId(input, 'tab_id');
      optionalBoolean(input['ignore_cache'], 'params.ignore_cache');
      break;
    case 'interaction.list':
      exact(input, ['session_id'], 'params'); optionalString(input['session_id'], 'params.session_id');
      break;
    case 'interaction.respond': {
      exact(input, ['session_id', 'interaction_id', 'decision', 'answers', 'native_option_id', 'expected_interaction_revision'], 'params');
      requireId(input, 'session_id'); requireId(input, 'interaction_id');
      optionalString(input['expected_interaction_revision'], 'params.expected_interaction_revision');
      if (input['decision'] !== undefined) enumValue(input['decision'], DECISIONS, 'params.decision');
      optionalString(input['native_option_id'], 'params.native_option_id');
      if (input['answers'] !== undefined) {
        const answers = record(input['answers'], 'params.answers');
        for (const [key, answer] of Object.entries(answers)) {
          string(key, 'params.answers key');
          if (typeof answer !== 'string' && typeof answer !== 'boolean'
            && (!Array.isArray(answer) || answer.some(item => typeof item !== 'string'))) {
            invalid(`params.answers.${key} must be a string, boolean, or string array`);
          }
        }
      }
      if (input['decision'] === undefined && input['answers'] === undefined && input['native_option_id'] === undefined) {
        invalid('interaction.respond requires decision, answers or native_option_id, using the choices interaction.list advertises');
      }
      break;
    }
    case 'pa.routes':
    case 'pa.delegate': {
      const fields = ['difficulty', 'agent_id', 'model', 'effort', 'required_capabilities', 'deadline_at', 'estimated_minutes'];
      if (method === 'pa.delegate') fields.push('title', 'spec', 'reason', 'job_id', 'root_id', 'step');
      exact(input, fields, 'params');
      if (input['root_id'] !== undefined) {
        if (string(input['root_id'], 'params.root_id').length > 128) invalid('params.root_id exceeds 128 characters');
      }
      if (input['step'] !== undefined) {
        if (typeof input['step'] === 'number') finiteInteger(input['step'], 'params.step', 0, 99);
        else if (typeof input['step'] !== 'string' || !input['step'].trim() || input['step'].length > 300) invalid('params.step must be a step index or title');
      }
      enumValue(input['difficulty'], new Set(['simple', 'standard', 'complex']), 'params.difficulty');
      for (const key of fields.filter(k => !['difficulty','estimated_minutes','required_capabilities','step'].includes(k))) {
        if (input[key] !== undefined || ['title','spec','reason'].includes(key)) {
          if (string(input[key], 'params.' + key).length > (key === 'spec' ? 32_000 : 2048)) invalid('PA input is too long');
        }
      }
      if (input['required_capabilities'] !== undefined && (!Array.isArray(input['required_capabilities'])
        || input['required_capabilities'].length > 64 || input['required_capabilities'].some(v => typeof v !== 'string' || !v.trim()))) invalid('Invalid capabilities');
      if (input['estimated_minutes'] !== undefined) finiteInteger(input['estimated_minutes'], 'params.estimated_minutes', 1, 525600);
      if (input['deadline_at'] !== undefined) paInstant(input['deadline_at']);
      break;
    }
    case 'pa.connectors.list':
      exact(input, [], 'params');
      break;
    case 'pa.connectors.create':
      exact(input, ['name', 'description', 'wake'], 'params');
      if (string(input['name'], 'params.name').length > 120) invalid('Connector name exceeds 120 characters');
      if (input['description'] !== undefined && string(input['description'], 'params.description').length > 512)
        invalid('Connector description exceeds 512 characters');
      optionalBoolean(input['wake'], 'params.wake');
      break;
    case 'pa.connectors.rotate':
    case 'pa.connectors.revoke':
      exact(input, ['binding_id'], 'params');
      requireId(input, 'binding_id');
      break;
    case 'pa.deadline':
      exact(input, ['due_at','note','assignment_id','job_id'], 'params');
      paInstant(input['due_at']);
      if (string(input['note'], 'params.note').length > 4096) invalid('PA note is too long');
      optionalString(input['assignment_id'], 'params.assignment_id');
      optionalString(input['job_id'], 'params.job_id');
      break;
    case 'pa.progress':
      exact(input,['note'],'params');
      if (string(input['note'],'params.note').length > 2048) invalid('PA progress note is too long');
      break;
    case 'pa.finish':
      exact(input, ['summary', 'job_id', 'outcome'], 'params');
      if (string(input['summary'], 'params.summary').length > 16384) invalid('PA summary is too long');
      optionalString(input['job_id'], 'params.job_id');
      if (input['outcome'] !== undefined) enumValue(input['outcome'], new Set(['succeeded', 'failed']), 'params.outcome');
      break;
    case 'pa.work':
      exact(input, ['title', 'goal'], 'params');
      if (string(input['title'], 'params.title').length > 240) invalid('PA work title is too long');
      if (input['goal'] !== undefined && string(input['goal'], 'params.goal').length > 8000) invalid('PA work goal is too long');
      break;
    case 'pa.channel.read':
      exact(input,['channel_id','epoch','root_id','cursor','around','limit'],'params');
      if (input.channel_id !== undefined || input.epoch !== undefined) {
        requireId(input, 'channel_id'); requireId(input, 'epoch');
      }
      for (const k of ['root_id','cursor','around']) optionalString(input[k],'params.'+k);
      if (input.cursor && input.around) invalid('Use one channel page position');
      if (input.limit !== undefined) finiteInteger(input.limit,'params.limit',1,100);
      break;
    case 'pa.channel.reply':
      if (!stagedBotWrites['pa.channel.reply'].params.safeParse(input).success) invalid('Invalid bot channel reply');
      break;
    case 'pa.channel.post':
      if (!stagedBotWrites['pa.channel.post'].params.safeParse(input).success) invalid('Invalid bot channel post');
      break;
    case 'pa.channel.react':
      exact(input,['entry_id','emoji','present'],'params');
      string(input.entry_id,'params.entry_id');
      if (typeof input.present !== 'boolean' || !reactionEmojiSchema.safeParse(input.emoji).success) invalid('Invalid channel reaction');
      break;
    case 'pa.memory.read':
      if (!botMemoryReadParamsSchema.safeParse(input).success) invalid('Invalid private memory locator or read budget');
      break;
    case 'pa.search':
      exact(input, ['query', 'limit', 'scope'], 'params');
      if (input.scope !== undefined && input.scope !== 'memory') invalid('Unsupported search scope');
      if (string(input['query'], 'params.query').trim().length < 2 || (input['query'] as string).length > 200) invalid('params.query must be 2 to 200 characters');
      if (input['limit'] !== undefined) finiteInteger(input['limit'], 'params.limit', 1, 50);
      break;
    case 'pa.ask':
      exact(input, ['question', 'options', 'job_id', 'session_id', 'interaction_id'], 'params');
      if (string(input['question'], 'params.question').length > 8000) invalid('PA question is too long');
      if (input['options'] !== undefined && (!Array.isArray(input['options']) || input['options'].length > 12
        || input['options'].some(v => typeof v !== 'string' || !v.trim() || v.length > 500))) invalid('Invalid PA question options');
      optionalString(input['job_id'], 'params.job_id');
      optionalString(input['session_id'], 'params.session_id');
      optionalString(input['interaction_id'], 'params.interaction_id');
      if (input['interaction_id'] !== undefined && input['session_id'] === undefined) invalid('params.interaction_id requires params.session_id');
      break;
    case 'pa.bot.update': {
      exact(input, ['bot_id', 'name', 'instructions', 'workspace_id', 'dm_visibility', 'allow_external_channels', 'paused', 'look', 'avatar_path'], 'params');
      for (const key of ['bot_id', 'name', 'instructions', 'workspace_id', 'avatar_path']) optionalString(input[key], `params.${key}`);
      if (input['dm_visibility'] !== undefined) enumValue(input['dm_visibility'], new Set(['private', 'public']), 'params.dm_visibility');
      optionalBoolean(input['allow_external_channels'], 'params.allow_external_channels');
      optionalBoolean(input['paused'], 'params.paused');
      if (input['look'] !== undefined) {
        const look = record(input['look'], 'params.look');
        exact(look, ['kind', 'letter', 'color', 'image', 'dataUrl'], 'params.look');
        for (const key of Object.keys(look)) optionalString(look[key], `params.look.${key}`);
      }
      break;
    }
    case 'pa.job.cancel':
      exact(input, ['job_id'], 'params');
      requireId(input, 'job_id');
      break;
    case 'pa.memory.write':
      exact(input, ['path', 'content', 'mode'], 'params');
      requireId(input, 'path');
      string(input['content'], 'params.content', false);
      if (input['mode'] !== undefined) enumValue(input['mode'], new Set(['overwrite', 'append']), 'params.mode');
      break;
    case 'im.messages.send':
      exact(input, ['conversation_id', 'text', 'root_id', 'also_send', 'mentioned_bot_ids', 'attachment_paths'], 'params');
      optionalString(input['conversation_id'], 'params.conversation_id');
      requireId(input, 'text');
      optionalString(input['root_id'], 'params.root_id');
      optionalBoolean(input['also_send'], 'params.also_send');
      for (const key of ['mentioned_bot_ids', 'attachment_paths']) {
        if (input[key] !== undefined && (!Array.isArray(input[key]) || input[key].some((item: unknown) => typeof item !== 'string'))) invalid(`params.${key} is invalid`);
      }
      break;
    case 'im.messages.read':
      exact(input, ['conversation_id', 'root_id', 'cursor', 'limit'], 'params');
      for (const key of ['conversation_id', 'root_id', 'cursor']) optionalString(input[key], `params.${key}`);
      if (input['limit'] !== undefined) finiteInteger(input['limit'], 'params.limit', 1, 100);
      break;
    case 'im.messages.search':
      exact(input, ['conversation_id', 'query', 'limit'], 'params');
      optionalString(input['conversation_id'], 'params.conversation_id');
      requireId(input, 'query');
      if (input['limit'] !== undefined) finiteInteger(input['limit'], 'params.limit', 1, 100);
      break;
    case 'im.messages.manage':
      exact(input, ['conversation_id', 'message_id', 'action', 'text', 'emoji', 'present', 'target_conversation_id'], 'params');
      requireId(input, 'message_id');
      enumValue(input['action'], new Set(['edit', 'delete', 'react', 'pin', 'unpin', 'later', 'done', 'forward']), 'params.action');
      for (const key of ['conversation_id', 'text', 'emoji', 'target_conversation_id']) optionalString(input[key], `params.${key}`);
      optionalBoolean(input['present'], 'params.present');
      break;
    case 'im.conversations.list':
      exact(input, ['query', 'kind', 'include_discoverable'], 'params');
      optionalString(input['query'], 'params.query');
      if (input['kind'] !== undefined) enumValue(input['kind'], new Set(['all', 'dm', 'channel']), 'params.kind');
      optionalBoolean(input['include_discoverable'], 'params.include_discoverable');
      break;
    case 'im.conversations.manage':
      exact(input, ['action', 'conversation_id', 'name', 'topic', 'discoverable', 'member_ids', 'target_bot_id', 'target_member_id'], 'params');
      enumValue(input['action'], new Set(['create_channel', 'update_channel', 'join', 'leave', 'add_members', 'remove_member', 'open_dm']), 'params.action');
      for (const key of ['conversation_id', 'name', 'topic', 'target_bot_id', 'target_member_id']) optionalString(input[key], `params.${key}`);
      optionalBoolean(input['discoverable'], 'params.discoverable');
      if (input['member_ids'] !== undefined && (!Array.isArray(input['member_ids']) || input['member_ids'].some((item: unknown) => typeof item !== 'string'))) invalid('params.member_ids is invalid');
      break;
    case 'schedule.preview': {
      exact(input, ['trigger', 'timezone', 'after', 'limit'], 'params');
      isScheduleTrigger(input['trigger']) || invalid(TRIGGER_INVALID);
      string(input['timezone'], 'params.timezone');
      optionalString(input['after'], 'params.after');
      if (input['limit'] !== undefined) finiteInteger(input['limit'], 'params.limit', 3, 10);
      break;
    }
    case 'schedule.create': {
      exact(input, ['name', 'prompt', 'trigger', 'timezone', 'misfire_policy', 'confirmation_timeout_ms'], 'params');
      string(input['name'], 'params.name');
      string(input['prompt'], 'params.prompt');
      isScheduleTrigger(input['trigger']) || invalid(TRIGGER_INVALID);
      string(input['timezone'], 'params.timezone');
      if (input['misfire_policy'] !== undefined) {
        enumValue(input['misfire_policy'], new Set(['skip', 'run_once']), 'params.misfire_policy');
      }
      if (input['confirmation_timeout_ms'] !== undefined) {
        finiteInteger(input['confirmation_timeout_ms'], 'params.confirmation_timeout_ms', 5_000, 1_800_000);
      }
      break;
    }
    case 'schedule.list':
      exact(input, ['status', 'limit', 'cursor', 'control_session_id'], 'params');
      if (input['status'] !== undefined) {
        enumArray(input['status'], new Set(['active', 'paused', 'completed', 'archived']), 'params.status');
      }
      if (input['limit'] !== undefined) finiteInteger(input['limit'], 'params.limit', 1, 200);
      optionalString(input['cursor'], 'params.cursor');
      optionalString(input['control_session_id'], 'params.control_session_id');
      break;
    case 'schedule.get':
      exact(input, ['schedule_id', 'include_runs'], 'params');
      requireId(input, 'schedule_id');
      optionalBoolean(input['include_runs'], 'params.include_runs');
      break;
    case 'schedule.update': {
      exact(input, ['schedule_id', 'expected_revision', 'name', 'prompt', 'trigger', 'timezone', 'misfire_policy'], 'params');
      requireId(input, 'schedule_id');
      finiteInteger(input['expected_revision'], 'params.expected_revision', 1, Number.MAX_SAFE_INTEGER);
      if (input['name'] !== undefined) string(input['name'], 'params.name');
      if (input['prompt'] !== undefined) string(input['prompt'], 'params.prompt');
      if (input['trigger'] !== undefined) isScheduleTrigger(input['trigger']) || invalid(TRIGGER_INVALID);
      optionalString(input['timezone'], 'params.timezone');
      if (input['misfire_policy'] !== undefined) {
        enumValue(input['misfire_policy'], new Set(['skip', 'run_once']), 'params.misfire_policy');
      }
      if (Object.keys(input).length === 2) invalid('schedule.update requires at least one of name, prompt, trigger, timezone or misfire_policy besides schedule_id and expected_revision');
      break;
    }
    case 'schedule.pause':
    case 'schedule.resume':
    case 'schedule.run_now':
    case 'schedule.archive': {
      exact(input, ['schedule_id', 'expected_revision'], 'params');
      requireId(input, 'schedule_id');
      if (input['expected_revision'] !== undefined) {
        finiteInteger(input['expected_revision'], 'params.expected_revision', 1, Number.MAX_SAFE_INTEGER);
      }
      break;
    }
  }
  return input as GianToolMethodParams[M];
}

export function validateGianToolCall(value: unknown): GianToolCall {
  const input = record(value, 'call');
  exact(input, ['request_id', 'caller_id', 'method', 'params', 'idempotency_key'], 'call');
  string(input['request_id'], 'call.request_id');
  string(input['caller_id'], 'call.caller_id');
  if (typeof input['method'] !== 'string' || !METHODS.has(input['method'])) invalid('call.method is invalid');
  const method = input['method'] as GianToolMethod;
  validateGianToolParams(method, input['params']);
  optionalString(input['idempotency_key'], 'call.idempotency_key');
  if (isGianToolMutation(method) && typeof input['idempotency_key'] !== 'string') {
    invalid(`call.idempotency_key is required for ${method}`);
  }
  if (method === 'pa.channel.reply' || method === 'pa.channel.post') string(input.idempotency_key, 'call.idempotency_key');
  return input as unknown as GianToolCall;
}

export function validateGianToolResult(value: unknown, call?: { method: GianToolMethod; params: unknown }): GianToolResult {
  const input = record(value, 'result');
  exact(input, ['ok', 'request_id', 'data', 'error'], 'result');
  if (typeof input['ok'] !== 'boolean') invalid('result.ok must be a boolean');
  string(input['request_id'], 'result.request_id', false);
  if (input['ok']) {
    if (!Object.hasOwn(input, 'data')) invalid('successful result requires data');
    if (input['error'] !== undefined) invalid('successful result must not contain error');
    if (call?.method === 'pa.channel.reply' || call?.method === 'pa.channel.post') {
      if (!stagedBotWrites[call.method].result.safeParse(input.data).success) invalid('Invalid channel write receipt');
    }
    if (call?.method === 'pa.status' && record(call.params, 'params').mode === 'detail') {
      const query = botEvidenceQuerySchema.parse(call.params);
      const page = botEvidencePageSchema.safeParse(input.data);
      if (!page.success || page.data.detail_id !== query.detail_id) invalid('Invalid evidence detail page');
    }
    if (call?.method === 'pa.memory.read') {
      const request = botMemoryReadParamsSchema.parse(call.params);
      const page = botMemoryReadResultSchema.safeParse(input.data);
      if (!page.success || page.data.path !== request.path || page.data.line !== request.line ||
          page.data.column !== (request.column ?? 0) || page.data.text.length > (request.max_chars ?? 2048)) {
        invalid('Memory read result differs from the requested locator or budget');
      }
    }
    if (call?.method === 'pa.search' && record(call.params, 'params').scope === 'memory') {
      if (!botMemorySearchResultSchema.safeParse(input.data).success) invalid('Invalid memory search result');
    }
  } else {
    if (input['data'] !== undefined) invalid('failed result must not contain data');
    const error = record(input['error'], 'result.error');
    exact(error, ['code', 'message', 'retryable', 'details'], 'result.error');
    enumValue(error['code'], ERROR_CODES, 'result.error.code');
    string(error['message'], 'result.error.message');
    if (typeof error['retryable'] !== 'boolean') invalid('result.error.retryable must be a boolean');
    if (error['details'] !== undefined) record(error['details'], 'result.error.details');
  }
  return input as unknown as GianToolResult;
}
