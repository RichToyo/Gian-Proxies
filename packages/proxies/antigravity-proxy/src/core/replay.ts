import { createHash } from 'node:crypto';

import type { SessionNotification } from '@agentclientprotocol/sdk';
import { replayEventSchemaUnion, type ReplayEvent } from '@gian/proxy-protocol';

import type { JsonRecord } from '../contracts.js';
import { completeTurnProjection, createProjectionContext, projectSessionUpdate } from './events.js';

/** The Host reads at most 100 pages of 500; keep the newest whole turns
 *  that fit, with headroom. */
export const MAX_REPLAY_EVENTS = 49_000;

/** The update kinds that make up agy's replayed conversation. */
export const HISTORY_UPDATE_KINDS: ReadonlySet<string> = new Set([
  'user_message_chunk',
  'agent_message_chunk',
  'agent_thought_chunk',
  'tool_call',
  'tool_call_update',
  'plan',
]);

/** Turn events a replay carries (the live log adds `turn.failed`). */
export const REPLAY_METHODS: ReadonlySet<string> = new Set([
  'turn.started', 'input.recorded', 'content.delta', 'content.completed', 'turn.completed',
  'activity.updated', 'plan.updated', 'diff.updated',
]);

export interface NativeReplay {
  streamId: string;
  events: ReplayEvent[];
  /** Older turns did not fit and were left out. */
  truncated: boolean;
}

type Draft = { method: string; data: JsonRecord };

function hash(value: unknown): string {
  return createHash('sha256').update(JSON.stringify(value)).digest('hex').slice(0, 24);
}

function userText(update: SessionNotification['update']): string {
  const content = (update as { content?: unknown }).content;
  const blocks = Array.isArray(content) ? content : [content];
  return blocks.map((block) => {
    if (!block || typeof block !== 'object') return '';
    const value = block as { type?: unknown; text?: unknown; name?: unknown };
    if (value.type === 'text' && typeof value.text === 'string') return value.text;
    // agy replays attachments as links; keep their names in the visible input.
    if (value.type === 'resource_link' && typeof value.name === 'string') return `[${value.name}]`;
    return '';
  }).join('');
}

/**
 * Project agy's replayed history (the updates `session/load` streams before
 * it answers) into Gian replay events. A run of user message chunks opens a
 * turn; everything until the next run belongs to it and goes through the
 * same projection as a live turn, then the turn is closed as completed.
 * Ids are stable for the same history, so the Host de-duplicates a reload.
 */
export function buildNativeReplay(input: {
  sessionId: string;
  nativeSessionId: string;
  cwd?: string;
  emittedAt: string;
  notifications: readonly SessionNotification[];
  /** Defaults to MAX_REPLAY_EVENTS. */
  maxEvents?: number;
}): NativeReplay {
  const maxEvents = input.maxEvents ?? MAX_REPLAY_EVENTS;
  const groups: Array<{ text: string; updates: SessionNotification['update'][] }> = [];
  let current: { text: string; updates: SessionNotification['update'][] } | null = null;
  let lastWasUser = false;
  for (const notification of input.notifications) {
    const update = notification.update;
    const kind = String(update.sessionUpdate);
    if (!HISTORY_UPDATE_KINDS.has(kind)) continue;
    if (kind === 'user_message_chunk') {
      if (!current || !lastWasUser) {
        current = { text: '', updates: [] };
        groups.push(current);
      }
      current.text += userText(update);
      lastWasUser = true;
      continue;
    }
    if (!current) {
      current = { text: '', updates: [] };
      groups.push(current);
    }
    current.updates.push(update);
    lastWasUser = false;
  }

  const turns: Array<{ sourceTurnId: string; drafts: Draft[] }> = groups.map((group, index) => {
    const sourceTurnId = `replay-turn-${hash([input.nativeSessionId, index, group.text])}`;
    const context = createProjectionContext(input.sessionId, sourceTurnId, input.cwd);
    const drafts: Draft[] = [{ method: 'turn.started', data: {} }];
    if (group.text.trim()) drafts.push({ method: 'input.recorded', data: { input: [{ type: 'text', text: group.text }] } });
    for (const update of group.updates) drafts.push(...projectSessionUpdate(update, context));
    drafts.push(...completeTurnProjection(context, 'completed'));
    drafts.push({ method: 'turn.completed', data: { stopReason: 'completed' } });
    return { sourceTurnId, drafts: drafts.filter((draft) => REPLAY_METHODS.has(draft.method)) };
  });

  let kept = turns.length;
  let total = 0;
  for (let index = turns.length - 1; index >= 0; index -= 1) {
    if (total + turns[index]!.drafts.length > maxEvents) break;
    total += turns[index]!.drafts.length;
    kept = index;
  }
  const selected = turns.slice(kept);
  const streamId = `replay-${hash([input.nativeSessionId, groups.length, input.notifications.length,
    hash(input.notifications.at(-1)?.update ?? null)])}`;
  const events: ReplayEvent[] = [];
  for (const turn of selected) {
    turn.drafts.forEach((draft, position) => {
      const candidate = {
        method: draft.method,
        eventId: `replay-${hash([input.nativeSessionId, turn.sourceTurnId, draft.method, position])}`,
        sessionId: input.sessionId,
        replayStreamId: streamId,
        sequence: events.length + 1,
        sourceTurnId: turn.sourceTurnId,
        emittedAt: input.emittedAt,
        data: draft.data,
      };
      // Anything the projection made that a replay cannot carry is left out
      // rather than failing the whole history.
      const parsed = replayEventSchemaUnion.safeParse(candidate);
      if (parsed.success) events.push(parsed.data);
    });
  }
  return { streamId, events, truncated: kept > 0 };
}
