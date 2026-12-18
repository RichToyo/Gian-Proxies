import { z } from 'zod';
import type { ConversationOrigin } from './conversations.js';

export interface CompactWorkerEvent {
  assignmentId: string;
  taskId: string;
  status: string;
  blocker: string | null;
  awaitingReply: boolean;
  summary: string;
  nextStep: string | null;
  detailId: string;
}

export interface BotStatusSummary {
  mode: 'summary';
  counts: Record<string, number>;
  blockers: Array<{ taskId: string; assignmentId: string | null; text: string; progressAt: number | null }>;
  overflowCount: number;
}

export type BotSeedScope =
  | { kind: 'dm'; channelId: string; privateMemory: string; continuation: string }
  | { kind: 'group'; origin: ConversationOrigin; channelSessionId?: string; authorizedRoomSummary: string }
  | { kind: 'external_group'; origin: ConversationOrigin; controllerDeviceId: string; channelSessionId: string; authorizedRoomSummary: string };

/** Conversation-scoped history and Worker evidence boundary for `pa.search` and `pa.status`.
 *  Channel turns (local or external) must NEVER search the bot's DM session (`bot.sessionId`),
 *  DM Workers, or other channels' sessions/Workers. */
export type BotSearchScope =
  | { kind: 'dm'; botId: string; sessionId: string; workerSessionIds: readonly string[]; historySessionIds: readonly string[] }
  | { kind: 'group' | 'external_group'; botId: string; channelId: string; epoch: string; membershipGeneration: number; channelSessionId: string; workerSessionIds: readonly string[] };

export function allowedSearchSessionIds(scope: BotSearchScope): ReadonlySet<string> {
  if (scope.kind === 'dm') {
    return new Set([scope.sessionId, ...scope.workerSessionIds, ...scope.historySessionIds]);
  }
  return new Set([scope.channelSessionId, ...scope.workerSessionIds]);
}

/** Native filesystem restriction applied to channel/external-channel provider sessions. */
export const channelNativeFilePolicySchema = z.strictObject({
  scopeKind: z.enum(['group', 'external_group']),
  denyPaths: z.array(z.string().min(1).max(2048)).min(1).max(64),
});
export type ChannelNativeFilePolicy = z.infer<typeof channelNativeFilePolicySchema>;

export interface BotCostDelegates {
  rulesPrefix(version: string): string;
  sessionStartSeed(input: { nativeId: string; rulesVersion: string; scope: BotSeedScope }): string;
  compactEvent(event: CompactWorkerEvent): string;
  summarizeStatus(scope: { botId: string; authorizedOrigin: ConversationOrigin | null }): BotStatusSummary;
  rotation(input: { nativeId: string; freshContextTokens: number | null; estimatedTokens: number;
    windowSafetyLimit: number | null; dispatchActive: boolean }): {
    basis: 'measured' | 'estimated'; threshold: number; action: 'continue' | 'rotate_when_idle' | 'rotate_now' };
}
export const botCostDefaults = { contextBudget: 100_000, compactEventChars: 1000, summaryChars: 1600 } as const;

export type BotRotationInput = Parameters<BotCostDelegates['rotation']>[0];

export function decideBotRotation(input: BotRotationInput): ReturnType<BotCostDelegates['rotation']> {
  const threshold = Math.min(botCostDefaults.contextBudget, input.windowSafetyLimit ?? Infinity);
  const occupancy = input.freshContextTokens ?? input.estimatedTokens;
  return {
    basis: input.freshContextTokens === null ? 'estimated' : 'measured',
    threshold,
    action: occupancy < threshold ? 'continue' : input.dispatchActive ? 'rotate_when_idle' : 'rotate_now',
  };
}

/** File locators are relative to the authenticated bot's memory directory.
 * The Host also rechecks the resolved path, including symlinks, when accessing disk. */
export const botMemoryPathSchema = z.string().min(1).max(1024).refine(path =>
      !/[\\\u0000-\u001f]/u.test(path) && !path.split('/').some(part => !part || part === '.' || part === '..') &&
      (path === 'MEMORY.md' || /^journal\/\d{4}-\d{2}-\d{2}\.md$/u.test(path) ||
        (path.startsWith('notes/') && path.endsWith('.md'))));

export const botMemorySearchResultSchema = z.strictObject({
  scope: z.literal('memory'), complete: z.boolean(),
  results: z.array(z.strictObject({
    path: botMemoryPathSchema,
    start_line: z.int().positive(), end_line: z.int().positive(), excerpt: z.string().max(2048),
  }).refine(hit => hit.start_line <= hit.end_line)).max(50),
});

// Line numbers are one-based. Columns count UTF-16 code units from zero.
const memoryPosition = { line: z.int().positive(), column: z.int().nonnegative() };
export const botMemoryReadParamsSchema = z.strictObject({
  path: botMemoryPathSchema, line: memoryPosition.line, column: memoryPosition.column.optional(),
  max_chars: z.int().min(1).max(8192).optional(),
});
export const botMemoryReadResultSchema = z.strictObject({
  path: botMemoryPathSchema, ...memoryPosition, text: z.string().max(8192),
  next: z.strictObject(memoryPosition).nullable(),
}).refine(page => {
  if (!page.next) return true;
  if (!page.text.length) return false;
  const lines = page.text.split('\n');
  return page.next.line === page.line + lines.length - 1 &&
    page.next.column === (lines.length === 1 ? page.column : 0) + lines[lines.length - 1]!.length;
});

export const botEvidenceQuerySchema = z.strictObject({
  mode: z.literal('detail'), detail_id: z.string().min(1).max(128),
  cursor: z.string().min(1).max(2048).optional(),
});
export const botEvidencePageSchema = z.strictObject({
  mode: z.literal('detail'), detail_id: z.string().min(1).max(128), text: z.string().max(8192),
  next_cursor: z.string().min(1).max(2048).nullable(),
});

/** Host constructs this from the current authenticated dispatch, independently
 * of tool params. Missing, superseded, or channel/external-channel dispatches have no private-memory scope. */
export function privateMemoryBotId(active: { kind: 'dm' | 'group' | 'external_group'; botId: string } | null, callerBotId: string): string {
  if (active?.kind !== 'dm' || active.botId !== callerBotId) throw new Error('Private bot memory unavailable');
  return active.botId;
}
