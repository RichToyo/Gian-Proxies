/**
 * One Gian turn over a Kimi ACP `session/prompt`.
 *
 * Kimi's ACP server (acp-server events-map.ts) reports a turn as
 * `session/update` notifications: `agent_message_chunk` and
 * `agent_thought_chunk` text deltas, `tool_call` / `tool_call_update` for
 * tools (MCP tools included), `plan` for its todo list and `usage_update` for
 * context occupancy; the `session/prompt` result carries the stop reason.
 * Approvals and questions arrive as `session/request_permission` requests.
 *
 * Text is one content stream until a tool call, reasoning, a permission
 * request or the end of a native prompt interrupts it.
 * A turn never ends with work open: it closes what Kimi left open right
 * before its terminal (succeeded when it completed, cancelled when it was
 * interrupted, failed when it failed), as the Host requires.
 */

import { createHash } from 'node:crypto';

type Json = Record<string, unknown>;
type Notification = { method: string; params: Json };
type ActivityStatus = 'pending' | 'running' | 'succeeded' | 'failed' | 'cancelled';
type ContentKind = 'text' | 'reasoning';

export interface GianTurnError { domainCode: string; message: string; retryable: boolean; details: Json }

export interface AcpTurnContext {
  sessionId: string;
  nativeSessionId: string;
  streamId: string;
  turnId: string;
  sourceTurnId: string;
  nextSequence: () => number;
  emit: (notification: Notification) => void;
}

export interface AcpPermissionOption { optionId: string; name: string; kind: string }

const BOUND_BYTES = 64 * 1024;
const TERMINAL: ReadonlySet<ActivityStatus> = new Set(['succeeded', 'failed', 'cancelled']);

function object(value: unknown): Json | null {
  return value !== null && typeof value === 'object' && !Array.isArray(value) ? value as Json : null;
}
function text(value: unknown): string | null { return typeof value === 'string' && value !== '' ? value : null; }
function digest(value: unknown): string { return createHash('sha256').update(JSON.stringify(value)).digest('hex').slice(0, 20); }

function bounded(value: unknown): unknown {
  const json = JSON.stringify(value ?? null);
  const bytes = Buffer.byteLength(json, 'utf8');
  return bytes <= BOUND_BYTES ? value : { truncated: true, originalBytes: bytes, preview: json.slice(0, 2_000) };
}

function activityStatus(value: unknown): ActivityStatus | null {
  switch (value) {
    case 'pending': return 'pending';
    case 'in_progress': return 'running';
    case 'completed': return 'succeeded';
    case 'failed': return 'failed';
    default: return null;
  }
}

/** Text of ACP tool content (`{type:'content', content:{type:'text'}}`). */
function contentText(value: unknown): string | null {
  if (!Array.isArray(value)) return null;
  const parts = value.map(item => {
    const block = object(object(item)?.content);
    return object(item)?.type === 'content' && block?.type === 'text' && typeof block.text === 'string' ? block.text : null;
  }).filter((part): part is string => part !== null);
  return parts.length > 0 ? parts.join('\n') : null;
}

export function gianStopReason(stopReason: unknown): string {
  switch (stopReason) {
    case 'end_turn': return 'completed';
    case 'cancelled': return 'interrupted';
    case 'max_tokens':
    case 'max_turn_requests': return 'limit_reached';
    case 'refusal': return 'refused';
    default: return 'other';
  }
}

interface Activity { title: string; kind: string; status: ActivityStatus; input?: unknown; output?: unknown; emitted: string }

export class KimiAcpTurn {
  private finished = false;
  private events = 0;
  private open: { contentId: string; kind: ContentKind; text: string } | null = null;
  private streams = 0;
  private readonly activities = new Map<string, Activity>();
  private readonly pending = new Map<string, { requestId: number | string; options: AcpPermissionOption[] }>();
  private readonly responding = new Set<string>();
  private lastPlan: string | null = null;
  private lastUsage: string | null = null;

  constructor(private readonly context: AcpTurnContext) {}

  get isFinished(): boolean { return this.finished; }
  get sourceTurnId(): string { return this.context.sourceTurnId; }
  hasPendingInteractions(): boolean { return this.pending.size > 0; }

  started(): void { this.emit('turn.started', {}); }

  /** One `session/update` payload of this session while the turn runs. */
  update(update: Json): void {
    if (this.finished) return;
    switch (update.sessionUpdate) {
      case 'agent_message_chunk':
      case 'agent_thought_chunk': {
        const block = object(update.content);
        if (block?.type !== 'text' || typeof block.text !== 'string' || block.text === '') return;
        this.append(update.sessionUpdate === 'agent_message_chunk' ? 'text' : 'reasoning', block.text);
        return;
      }
      case 'tool_call':
      case 'tool_call_update':
        this.tool(update);
        return;
      case 'plan':
        this.plan(update);
        return;
      case 'usage_update': {
        const used = update.used, size = update.size;
        if (!Number.isSafeInteger(used) || (used as number) < 0) return;
        const window = Number.isSafeInteger(size) && (size as number) > 0 ? size as number : undefined;
        const data = { context: { used: used as number, ...(window !== undefined ? { window } : {}) } };
        const key = JSON.stringify(data);
        if (key === this.lastUsage) return;
        this.lastUsage = key;
        this.emit('usage.updated', data);
        return;
      }
      default:
        return;
    }
  }

  private append(kind: ContentKind, delta: string): void {
    if (this.open !== null && this.open.kind !== kind) this.closeContent();
    if (this.open === null) {
      this.streams += 1;
      this.open = { contentId: `kimi-acp:${this.context.sourceTurnId}:${kind}:${this.streams}`, kind, text: '' };
    }
    this.open.text += delta;
    this.emit('content.delta', { contentId: this.open.contentId, kind, ...(kind === 'text' ? { format: 'markdown' } : {}), delta });
  }

  private closeContent(): void {
    const open = this.open;
    if (open === null) return;
    this.open = null;
    this.emit('content.completed', { contentId: open.contentId, kind: open.kind,
      ...(open.kind === 'text' ? { format: 'markdown' } : {}), content: open.text });
  }

  private tool(update: Json): void {
    const toolCallId = text(update.toolCallId);
    if (toolCallId === null) return;
    let activity = this.activities.get(toolCallId);
    if (activity !== undefined && TERMINAL.has(activity.status)) return;
    this.closeContent();
    if (activity === undefined) {
      activity = { title: text(update.title) ?? 'Tool', kind: `tool:${text(update.kind) ?? 'other'}`, status: 'running', emitted: '' };
      this.activities.set(toolCallId, activity);
    }
    const status = activityStatus(update.status);
    if (status !== null) activity.status = status;
    if (update.rawInput !== undefined) activity.input = update.rawInput;
    if (update.rawOutput !== undefined) activity.output = update.rawOutput;
    else if (TERMINAL.has(activity.status)) {
      const output = contentText(update.content);
      if (output !== null) activity.output = output;
    }
    this.emitActivity(toolCallId, activity);
  }

  private emitActivity(toolCallId: string, activity: Activity): void {
    const failed = activity.status === 'failed';
    const data = {
      activityId: `kimi-acp:${this.context.sourceTurnId}:${toolCallId}`,
      kind: activity.kind,
      title: activity.title,
      status: activity.status,
      presentation: { type: 'tool', data: { name: activity.title,
        ...(activity.input !== undefined ? { input: bounded(activity.input) } : {}),
        ...(activity.output !== undefined && !failed ? { output: bounded(activity.output) } : {}),
        ...(failed && activity.output !== undefined
          ? { error: typeof activity.output === 'string' ? activity.output.slice(0, BOUND_BYTES) : JSON.stringify(bounded(activity.output)) }
          : {}) } },
    };
    const key = JSON.stringify(data);
    if (key === activity.emitted) return;
    activity.emitted = key;
    this.emit('activity.updated', data);
  }

  private plan(update: Json): void {
    if (!Array.isArray(update.entries)) return;
    const steps = update.entries.flatMap((entry, index) => {
      const item = object(entry);
      const content = text(item?.content);
      if (item === null || content === null) return [];
      const status = item.status === 'completed' ? 'completed' : item.status === 'in_progress' ? 'in_progress' : 'pending';
      return [{ id: `step-${index + 1}`, text: content, status }];
    });
    const data = { planId: `kimi-acp:${this.context.sourceTurnId}:plan`, title: 'Plan', steps };
    const key = JSON.stringify(data);
    if (key === this.lastPlan) return;
    this.lastPlan = key;
    this.emit('plan.updated', data);
  }

  /** A `session/request_permission` of this turn becomes an explicit Gian
   *  card. Every native option is offered as-is; nothing is chosen here. */
  requestPermission(requestId: number | string, params: Json): boolean {
    if (this.finished) return false;
    const options = (Array.isArray(params.options) ? params.options : []).flatMap(option => {
      const item = object(option);
      const optionId = text(item?.optionId), name = text(item?.name);
      return item !== null && optionId !== null && name !== null ? [{ optionId, name, kind: String(item.kind ?? '') }] : [];
    });
    if (options.length === 0 || new Set(options.map(option => option.optionId)).size !== options.length) return false;
    this.closeContent();
    const toolCall = object(params.toolCall) ?? {};
    const interactionId = `perm:${this.context.sourceTurnId}:${digest([requestId, toolCall.toolCallId ?? null])}`;
    if (this.pending.has(interactionId)) return false;
    this.pending.set(interactionId, { requestId, options });
    const title = text(toolCall.title) ?? 'Permission';
    const question = contentText(toolCall.content);
    this.emit('interaction.requested', {
      interactionId,
      title,
      ...(question !== null ? { description: question.slice(0, 4_000) } : {}),
      presentation: { kind: 'permission', tone: 'warning' },
      inputs: [],
      actions: options.map(option => ({ id: option.optionId, label: option.name,
        style: option.kind.startsWith('reject') ? 'danger' : option.kind.startsWith('allow') ? 'primary' : 'secondary' })),
      context: {
        ...(typeof toolCall.toolCallId === 'string' ? { toolCallId: toolCall.toolCallId } : {}),
        ...(toolCall.rawInput !== undefined ? { input: bounded(toolCall.rawInput) } : {}),
      },
    });
    return true;
  }

  /** One native prompt of this turn ended and the next one (steered input)
   *  follows: its text starts a new content stream. */
  promptBoundary(): void {
    if (!this.finished) this.closeContent();
  }

  /** Validate an explicit Host answer; the caller answers Kimi, then calls
   *  `acknowledge` once Kimi has it. */
  beginResponse(interactionId: string, actionId: string): { requestId: number | string; optionId: string } {
    const entry = this.pending.get(interactionId);
    if (entry === undefined || this.responding.has(interactionId)) throw new Error('not-pending');
    const option = entry.options.find(candidate => candidate.optionId === actionId);
    if (option === undefined) throw new Error('unknown-action');
    this.responding.add(interactionId);
    return { requestId: entry.requestId, optionId: option.optionId };
  }

  acknowledge(interactionId: string, actionId: string): void {
    this.responding.delete(interactionId);
    if (!this.pending.delete(interactionId)) return;
    this.emit('interaction.resolved', { interactionId, outcome: 'submitted', actionId });
  }

  hasInteraction(interactionId: string): boolean { return this.pending.has(interactionId); }

  /** Settle every open card; returns the native requests still to answer
   *  as cancelled. */
  cancelInteractions(outcome: 'cancelled' | 'turn_ended' | 'runtime_ended'): Array<number | string> {
    const requests: Array<number | string> = [];
    for (const [interactionId, entry] of this.pending) {
      requests.push(entry.requestId);
      this.emit('interaction.resolved', { interactionId, outcome });
    }
    this.pending.clear();
    this.responding.clear();
    return requests;
  }

  /** The prompt ended with an ACP stop reason. */
  complete(stopReason: unknown): Array<number | string> {
    if (this.finished) return [];
    const reason = gianStopReason(stopReason);
    const requests = this.cancelInteractions('turn_ended');
    this.closeOpenWork(reason === 'completed' ? 'succeeded' : reason === 'interrupted' ? 'cancelled' : 'failed');
    this.finished = true;
    this.emit('turn.completed', { stopReason: reason });
    return requests;
  }

  fail(error: GianTurnError, outcome: 'runtime_ended' | 'turn_ended' = 'runtime_ended'): Array<number | string> {
    if (this.finished) return [];
    const requests = this.cancelInteractions(outcome);
    this.closeOpenWork('failed');
    this.finished = true;
    this.emit('turn.failed', { error });
    return requests;
  }

  private closeOpenWork(status: 'succeeded' | 'failed' | 'cancelled'): void {
    this.closeContent();
    for (const [toolCallId, activity] of this.activities) {
      if (TERMINAL.has(activity.status)) continue;
      activity.status = status;
      this.emitActivity(toolCallId, activity);
    }
  }

  private emit(method: string, data: Json): void {
    this.events += 1;
    this.context.emit({ method, params: {
      eventId: `evt-${digest([this.context.nativeSessionId, this.context.sourceTurnId, this.events, method])}`,
      sessionId: this.context.sessionId,
      streamId: this.context.streamId,
      sequence: this.context.nextSequence(),
      turnId: this.context.turnId,
      sourceTurnId: this.context.sourceTurnId,
      emittedAt: new Date().toISOString(),
      data,
    } });
  }
}
