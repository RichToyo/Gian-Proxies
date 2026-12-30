/** Local PA channel projection, version 1. Times are epoch milliseconds. */
import { isProxyPluginId } from './plugin-id.js';
import { z } from 'zod';
import type { InputItem } from './proxy.js';
import { MAX_MESSAGE_CONTEXT_ITEMS, normalizeComposerDocument, type MessageContextItem } from './context.js';
import { isMessageContextItem } from './runtime-contracts.js';

const v = z.literal(1);
const id = z.string().min(1).max(128);
const count = z.int().nonnegative();
const label = z.string().min(1).max(512);
const text = z.string().max(262144);
const base = { id, seq: z.int().positive(), revision: count, createdAt: count };
const channel = z.strictObject({ scope: z.literal('channel'), botId: id });
const thread = z.strictObject({ scope: z.literal('thread'), botId: id, rootId: id });
const background = z.strictObject({ scope: z.literal('background'), botId: id });
export const destinationSchema = z.discriminatedUnion('scope', [channel, thread, background]);
export type MessageDestination = z.infer<typeof destinationSchema>;
export const reactionEmojiSchema = z.enum(['👍', '👎', '✅', '❌', '👀', '🙏', '🎉', '❤️', '😂', '🚀', '⏸️', '🔁', '❓']);
/** A reaction as it is read: some Hosts take any emoji (`features.agentSwitch`, v0.8.5), so a page has to take one it doesn't know. Never words. */
export const reactionSchema = z.strictObject({ emoji: z.string().regex(/^[^\p{L}\s<>&"']{1,36}$/u), actorId: id });
export type ChannelReaction = z.infer<typeof reactionSchema>;
const agentKind = id.refine(isProxyPluginId, 'Expected a Catalog plugin ID');
const worker = z.strictObject({ kind: z.literal('worker'), agentKind, name: label });
const bot = z.strictObject({ kind: z.literal('bot'), agentKind: agentKind.optional(), name: label });
const owner = z.strictObject({ kind: z.literal('owner'), name: label });
const summary = z.strictObject({
  replyCount: count, newCount: count, questionCount: count, participants: z.array(z.discriminatedUnion('kind', [owner, bot, worker])),
  lastReplyAt: count.nullable(), questionEntryId: id.nullable(),
});
/** The bot conversation's transcript message a row shows: `messageId` is
 *  the transcript identity `${turn}:${kind}:${itemId}` that conversation Find
 *  matches carry, and the turn holds the message's tool and reasoning
 *  history. Absent when the Host cannot tie the row to one message. */
const transcriptSource = z.strictObject({
  turnId: id, turn: count, messageId: z.string().min(1).max(1024).nullable(),
});
export const composerFields = {
  context_items: z.array(z.custom<MessageContextItem>(isMessageContextItem)).max(MAX_MESSAGE_CONTEXT_ITEMS).optional(),
  composer_document: z.unknown().transform((value, ctx) => {
    const document = normalizeComposerDocument(value);
    if (document) return document;
    ctx.addIssue({code: 'custom', message: 'Invalid composer_document'});
    return z.NEVER;
  }).optional(),
};
const body = {
  ...composerFields,
  author: z.enum(['owner', 'bot']), text, source: transcriptSource.optional(),
  attachments: z.array(z.strictObject({ ref: id, name: label, kind: z.enum(['image', 'file']) })),
  reactions: z.array(reactionSchema), receiptDetail: text.nullable(), receipt: z.enum(['pending', 'picked_up', 'done', 'failed']).nullable(),
};
function validReceipt(row: { author: string; receipt: string | null; receiptDetail: string | null }) {
  return (row.receipt === null || row.author === 'owner') && (row.receipt === 'failed' || row.receiptDetail === null);
}
export const messageSchema = z.strictObject({
  ...base, kind: z.literal('message'), destination: channel, ...body, summary,
  attention: z.enum(['none', 'channel']),
}).refine(validReceipt).refine(message => message.author !== 'owner' || message.attention === 'none',
  'Only owner sends have receipts and owner sends never request attention');
export const replySchema = z.strictObject({
  ...base, kind: z.literal('reply'), destination: thread, ...body, attention: z.enum(['none', 'thread']),
}).refine(validReceipt).refine(message => message.author !== 'owner' || message.attention === 'none',
  'Only owner sends have receipts and owner sends never request attention');
export type ThreadReply = z.infer<typeof replySchema>;
const step = z.strictObject({ index: z.int().positive(), total: z.int().positive(), title: label })
  .refine(s => s.index <= s.total);
export const jobCardSchema = z.strictObject({
  ...base, kind: z.literal('job'), destination: channel, attention: z.literal('none'),
  jobId: id, title: label, state: z.enum(['working', 'needs_you', 'waiting', 'done', 'failed', 'cancelled']),
  startedAt: count, closedAt: count.nullable(), latestUpdateAt: count.nullable(),
  step: step.nullable(), latestUpdate: text, summary,
  workers: z.array(z.strictObject({ sessionId: id, agentKind, agent: label, title: label,
    state: z.enum(['working', 'done', 'failed', 'stopped', 'denied', 'waiting']) })),
}).refine(job => !['done', 'failed', 'cancelled'].includes(job.state) || job.step === null,
  'Terminal cards omit step progress');
export type JobCard = z.infer<typeof jobCardSchema>;
const outcome = z.enum(['done', 'failed', 'cancelled']);
const quiet = { attention: z.literal('none'), countsAsUnread: z.literal(false) };
export const terminalReplySchema = z.strictObject({
  ...base, ...quiet, kind: z.literal('result'), destination: thread, jobId: id, outcome, text,
  source: transcriptSource.optional(),
});
const source = { originTitle: label, originRootId: id, originEntryId: id };
export const excerptSchema = z.strictObject({
  ...base, ...quiet, ...source, kind: z.literal('excerpt'), destination: channel, jobId: id, outcome, text,
});
export const mirrorSchema = z.strictObject({
  ...base, ...quiet, ...source, kind: z.literal('mirror'), destination: channel, ...body,
}).refine(validReceipt);
const approvalDecision = z.enum(['allow_once', 'allow_session', 'decline', 'accept_with_auto', 'accept_with_ask', 'keep_planning']);
const optionValue = z.string().min(1);
export const questionResponseSchema = z.strictObject({
  choices: z.array(z.discriminatedUnion('kind', [
    z.strictObject({ kind: z.literal('ask'), optionId: optionValue, label }),
    z.strictObject({ kind: z.literal('native'), optionId: optionValue, decision: approvalDecision, label }),
    z.strictObject({ kind: z.literal('decision'), decision: approvalDecision, label }),
  ])),
  inputs: z.array(z.strictObject({
    id: optionValue, label: z.string(), type: z.enum(['text', 'multiline_text', 'single_select', 'multi_select', 'boolean']),
    required: z.boolean(), choices: z.array(z.strictObject({ value: z.string(), displayName: z.string() })).optional(),
    sensitive: z.boolean().optional(),
  })),
});
export type QuestionResponse = z.infer<typeof questionResponseSchema>;

/** A PA ask's option list is immutable for the lifetime of its ask ID. */
export function askQuestionResponse(askId: string, labels: readonly string[]): QuestionResponse {
  return { choices: labels.map((label, index) => ({ kind: 'ask', optionId: askId + '/' + index, label })), inputs: [] };
}

const questionFields = {
  ...base, kind: z.literal('question'), text, options: z.array(label), response: questionResponseSchema.optional(),
  target: z.discriminatedUnion('type', [
    z.strictObject({ type: z.literal('ask'), askId: id }),
    z.strictObject({ type: z.literal('approval'), sessionId: id, interactionId: id }),
  ]),
  resolution: text.nullable(), resolvedAt: count.nullable(), freeText: z.boolean(),
};
const timeline = z.strictObject({
  ...base, kind: z.literal('timeline'), destination: thread, attention: z.enum(['none', 'thread']),
  actor: z.discriminatedUnion('kind', [bot, worker]),
  tone: z.enum(['started', 'progress', 'done', 'failed', 'allowed', 'denied', 'info']),
  event: z.enum(['worker', 'progress', 'decision', 'artifact', 'follow_up']), text, workerSessionId: id.nullable(),
});
export const backgroundSchema = z.strictObject({
  ...base, ...quiet, kind: z.literal('background'), destination: background,
  category: z.enum(['memory_prompt', 'automation', 'connector_event']),
  sourceId: id, sourceName: label, title: label, subtitle: z.string().max(1024), hasDetail: z.boolean(),
});
export const backgroundDetailSchema = z.strictObject({ version: v, entry: backgroundSchema, safeDetail: text });
function validResolution(question: {
  resolution: string | null; resolvedAt: number | null; target: { type: 'ask' | 'approval' }; response?: QuestionResponse;
}) {
  if ((question.resolution === null) !== (question.resolvedAt === null)) return false;
  return question.response?.choices.every(choice => (choice.kind === 'ask') === (question.target.type === 'ask')) ?? true;
}
export const channelQuestionSchema = z.strictObject({
  ...questionFields, destination: channel, attention: z.enum(['channel', 'none']), summary,
}).refine(validResolution);
const threadQuestionSchema = z.strictObject({
  ...questionFields, destination: thread, attention: z.enum(['thread', 'none']),
}).refine(validResolution);
export const questionSchema = z.union([channelQuestionSchema, threadQuestionSchema]);
const rootSchema = z.union([messageSchema, jobCardSchema, channelQuestionSchema]);
export const channelRowSchema = z.union([rootSchema, excerptSchema, mirrorSchema]);
export const threadRowSchema = z.union([replySchema, terminalReplySchema, timeline, threadQuestionSchema]);
const cursor = z.string().min(1).max(2048);
export const pageQuerySchema = z.strictObject({
  cursor: cursor.optional(), around: id.optional(), limit: z.int().min(1).max(100).optional(),
}).refine(q => !(q.cursor && q.around));
const window = { version: v, revision: count, epoch: id, nextCursor: cursor.nullable(),
  newerCursor: cursor.nullable() };
const page = { ...window, viewerActorId: id, readThrough: count, deliveredThrough: count };
export const channelPageSchema = z.strictObject({ ...page, items: z.array(channelRowSchema).max(100) });
export const threadPageSchema = z.strictObject({ ...page, root: rootSchema,
  items: z.array(threadRowSchema).max(100) });
export const backgroundPageSchema = z.strictObject({ ...window, items: z.array(backgroundSchema).max(100) });
export type ChannelPage = z.infer<typeof channelPageSchema>;
export type ThreadPage = z.infer<typeof threadPageSchema>;
export type BackgroundPage = z.infer<typeof backgroundPageSchema>;

export const focusSchema = z.discriminatedUnion('kind', [
  z.strictObject({ kind: z.literal('channel_question'), botId: id, entryId: id }),
  z.strictObject({ kind: z.literal('job'), botId: id, rootId: id }),
  z.strictObject({ kind: z.literal('job_question'), botId: id, rootId: id, questionEntryId: id }),
  z.strictObject({ kind: z.literal('message_question'), botId: id, rootId: id, questionEntryId: id }),
]);
export type ChannelFocus = z.infer<typeof focusSchema>;
const fileInput = { path: z.string().min(1), name: z.string().optional(), mime: z.string().optional(), size: count.optional() };
const inputItemSchema = z.discriminatedUnion('type', [
  z.strictObject({ type: z.literal('text'), text }),
  z.strictObject({ type: z.literal('localImage'), ...fileInput }),
  z.strictObject({ type: z.literal('localFile'), ...fileInput }),
  z.strictObject({ type: z.literal('skill'), name: label, path: z.string().min(1) }),
]) satisfies z.ZodType<InputItem>;
export const threadReplyRequestSchema = z.strictObject({
  clientKey: z.string().min(1).max(192), text: z.string().max(32000),
  ...composerFields,
  items: z.array(inputItemSchema).max(32).optional(),
  contextItems: z.array(z.custom<MessageContextItem>(isMessageContextItem)).max(MAX_MESSAGE_CONTEXT_ITEMS).optional(),
  alsoSendToChannel: z.boolean().optional(),
}).refine(input => Boolean(input.text.trim() || input.items?.length || input.contextItems?.length || input.context_items?.length),
  'A reply requires text, an attachment or context');
export type ThreadReplyRequest = z.infer<typeof threadReplyRequestSchema>;
export const replyResultSchema = z.strictObject({
  version: v, entry: replySchema, deliveryId: id, mirror: mirrorSchema.nullable(),
});
export const reactionResultSchema = z.strictObject({ version: v, entryId: id, revision: count, reactions: z.array(reactionSchema) });
export const readRequestSchema = z.strictObject({ epoch: id, throughSeq: count, deliveredThrough: count })
  .refine(r => r.throughSeq <= r.deliveredThrough, 'Read exceeds the delivered fence');
export const readResultSchema = z.strictObject({ version: v, epoch: id, readThrough: count });
export const subscribeSchema = z.strictObject({
  type: z.literal('bot.channel.subscribe'), version: v, botId: id, epoch: id.nullable(), lastRevision: count,
});
export const changedSchema = z.strictObject({
  type: z.literal('bot.channel.changed'), version: v, botId: id, epoch: id,
  baseRevision: count, revision: count, changedEntryIds: z.array(id).max(100),
  rootIds: z.array(id).max(100), scopes: z.array(z.enum(['channel', 'thread', 'background'])).max(3), reset: z.boolean(),
});
export const entriesQuerySchema = z.strictObject({ ids: z.array(id).min(1).max(100) });
export const entriesResultSchema = z.strictObject({ version: v, revision: count, epoch: id,
  items: z.array(z.union([channelRowSchema, threadRowSchema])).max(100) });
export const retryRequestSchema = z.strictObject({ clientKey: z.string().min(1).max(192), expectedRevision: count });
export const retryResultSchema = z.strictObject({ version: v, entry: z.union([messageSchema, replySchema]), deliveryId: id });
/** Where a conversation Find match (a transcript message) shows in the
 *  channel: its row, and the thread root when the row is in a thread. */
export const locateQuerySchema = z.strictObject({ turnId: id, messageId: z.string().min(1).max(1024) });
export const locateResultSchema = z.strictObject({ version: v, entryId: id, rootId: id.nullable() });

/** Method bodies exclude the authenticated actor. Paths are relative to /api/pa/bots/:id. */
export interface BotChannelApiV1 {
  'GET /entries': { query: z.infer<typeof entriesQuerySchema>; result: z.infer<typeof entriesResultSchema> };
  'POST /entries/:entry/retry': { body: z.infer<typeof retryRequestSchema>; result: z.infer<typeof retryResultSchema> };
  'GET /channel': { query: z.infer<typeof pageQuerySchema>; result: ChannelPage };
  'GET /channel/locate': { query: z.infer<typeof locateQuerySchema>; result: z.infer<typeof locateResultSchema> };
  'GET /threads/:root': { query: z.infer<typeof pageQuerySchema>; result: ThreadPage };
  'GET /background': { query: z.infer<typeof pageQuerySchema>; result: BackgroundPage };
  'GET /background/:entry': { result: z.infer<typeof backgroundDetailSchema> };
  'POST /threads/:root/replies': { body: ThreadReplyRequest; result: z.infer<typeof replyResultSchema> };
  'PUT /entries/:entry/reactions/:emoji': { result: z.infer<typeof reactionResultSchema> };
  'DELETE /entries/:entry/reactions/:emoji': { result: z.infer<typeof reactionResultSchema> };
  'PUT /reads/:scopeKey': { body: z.infer<typeof readRequestSchema>; result: z.infer<typeof readResultSchema> };
}
export type BotChannelSubscribe = z.infer<typeof subscribeSchema>;
export type BotChannelChanged = z.infer<typeof changedSchema>;
