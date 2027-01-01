import { z } from 'zod';
import { composerFields, channelQuestionSchema, questionResponseSchema, reactionSchema, threadReplyRequestSchema } from './bot-channel.js';
import { channelDispatchStateSchema, channelMemberStatusSchema, remoteMemberOriginSchema } from './im.js';
import { NOTIFICATION_LEVELS } from './messages-badge.js';

const id = z.string().min(1).max(128);
const label = z.string().min(1).max(512);
const count = z.int().nonnegative();
const text = z.string().min(1).max(262144);
const actor = z.strictObject({ kind: z.enum(['owner', 'bot', 'human']), id, name: label, remote: remoteMemberOriginSchema.optional(),
  avatarUrl: z.string().max(2048).startsWith('https://').optional() });
const scope = { channelId: id, epoch: id };
const position = { ...scope, revision: count };
export const conversationEntryTargetSchema = z.strictObject({
  kind: z.literal('channel_entry'), ...scope, rootId: id, entryId: id,
});
export type ConversationEntryTarget = z.infer<typeof conversationEntryTargetSchema>;
const card = { occurrenceId: id, response: questionResponseSchema };
const publicDecision = z.strictObject({ ...card, workerName: label.optional(), target: conversationEntryTargetSchema.optional() });
const decision = z.strictObject({ ...card, sessionId: id, interactionId: id, target: conversationEntryTargetSchema.optional() });
const deliveryStatus = z.strictObject({
  botId: id,
  dispatchId: id.optional(),
  state: channelDispatchStateSchema,
  queuePosition: z.int().positive().optional(),
  error: z.string().max(2048).optional(),
});
export const conversationDeliveryStateSchema = z.enum(['pending', 'sent', 'failed']);
export type ConversationDeliveryState = z.infer<typeof conversationDeliveryStateSchema>;
const message = { ...composerFields, id, seq: z.int().positive(), createdAt: count, author: actor, text: z.string().max(262144),
  decision: publicDecision.optional(), mentionedBotIds: z.array(id), attachments: z.array(z.strictObject({ ref: id, name: label, kind: z.enum(['image', 'file']) })),
  /** Emoji reactions (0.7.6), set through the bot's reaction route. Absent:
   *  the message takes none there (a question) or the Host predates them. */
  reactions: z.array(reactionSchema).optional(),
  deliveries: z.array(deliveryStatus).max(64).optional(),
  /** IM V2 additive metadata (backward-compatible with V1 payloads). */
  editedAt: count.nullable().optional(),
  deletedAt: count.nullable().optional(),
  deliveryState: conversationDeliveryStateSchema.optional(),
  deliveryError: z.string().max(2048).nullable().optional(),
  clientMsgId: z.string().max(256).nullable().optional() };
const summary = z.strictObject({ replyCount: count, latestReply: z.strictObject({
  id, author: actor, at: count,
}).nullable(), hasUnreadReplies: z.boolean() });
export const conversationRootSchema = z.strictObject({ ...message, kind: z.literal('post'), summary });
export const conversationReplySchema = z.strictObject({ ...message, kind: z.literal('reply'), rootId: id, alsoSend: z.boolean(), rootExcerpt: z.string().max(120).optional(), rootReplyCount: count.optional() });
const sharedReply = conversationReplySchema.extend({ alsoSend: z.literal(true) });
const cursor = z.string().min(1).max(2048);
const page = { ...position, readThrough: count, deliveredThrough: count, visibleFence: z.string().max(8192).nullable(), nextCursor: cursor.nullable(), newerCursor: cursor.nullable(), historyTruncated: z.boolean().optional(), canSendOffline: z.boolean().optional() };
export const conversationHistorySchema = z.strictObject({ ...page, items: z.array(z.union([
  conversationRootSchema, sharedReply,
])).max(100) });
export const conversationThreadSchema = z.strictObject({ ...page, root: conversationRootSchema,
  items: z.array(conversationReplySchema).max(100),
}).refine(p => p.items.every(row => row.rootId === p.root.id));
export const conversationDirectorySchema = z.strictObject({ nextCursor: cursor.nullable(), items: z.array(
  z.strictObject({ ...position, title: label, kind: z.enum(['dm', 'group']), members: z.array(actor),
    busy: z.boolean(), unread: count, needsYou: count, canSendOffline: z.boolean().optional(),
    // Since v0.8.7, for a page that asks (`?notifications=1`): the unread messages addressed to the
    // owner, how many of them are in threads only, the level the owner chose here, and the one that
    // the settings amount to.
    badge: count.optional(), threadBadge: count.optional(),
    notificationLevel: z.enum(NOTIFICATION_LEVELS).nullable().optional(), notificationDefault: z.enum(NOTIFICATION_LEVELS).optional() }),
).max(100) });
export const conversationEventSchema = z.strictObject({ ...position,
  reason: z.enum(['messages', 'attention', 'membership', 'revoked', 'tasks', 'hints']), rootId: id.optional() });
export const conversationOriginSchema = z.strictObject({ ...scope, rootId: id, triggerId: id,
  botId: id, membershipGeneration: count, dispatchId: id });
export const conversationReceiptSchema = z.strictObject({ ...position, entryId: id, rootId: id });
const { clientKey, items, contextItems, text: ownerText } = threadReplyRequestSchema.shape;
const ownerBody = { ...composerFields, clientKey, items, contextItems, text: ownerText, mentionedBotIds: z.array(id) };
export const conversationOwnerSendSchema = z.discriminatedUnion('action', [
  z.strictObject({ ...scope, action: z.literal('post'), ...ownerBody }),
  z.strictObject({ ...scope, action: z.literal('reply'), ...ownerBody,
    rootId: id, alsoSend: z.boolean().default(false) }),
]).refine(input => Boolean(input.text.trim() || input.items?.length || input.contextItems?.length || input.context_items?.length),
  'A message requires text, an attachment or context');

// The authenticated active dispatch supplies bot identity and reply destination.
// Background DM turns (connector or reminder) may bind to an existing DM thread root via optional root_id.
const mentionedBots = z.array(id).max(100).optional();
export const botReplyInputSchema = z.strictObject({ text, root_id: id.optional(), mentioned_bot_ids: mentionedBots, also_send: z.boolean().default(false) });
export const botNewPostInputSchema = z.strictObject({ channel_id: id, text, mentioned_bot_ids: mentionedBots });
export const stagedBotWrites = {
  'pa.channel.reply': { params: botReplyInputSchema, result: conversationReceiptSchema },
  'pa.channel.post': { params: botNewPostInputSchema, result: conversationReceiptSchema },
} as const;

export const hintQuietMs = 600_000;
export const defaultBotExchangeCap = 3;
export const globalConversationSettingsSchema = z.strictObject({
  botExchangeCap: z.int().positive().default(defaultBotExchangeCap),
});
const hintScope = { ...scope, rootId: id.nullable() }; // null is the entire top level
export const conversationHintSchema = z.strictObject({ ...hintScope, dismissed: z.boolean(),
  lastShownAt: count.nullable(), messageId: id, candidateBotIds: z.array(id) });
export function canShowConversationHint(state: { dismissed: boolean; lastShownAt: number | null }, now: number) {
  return !state.dismissed && (state.lastShownAt === null || now - state.lastShownAt >= hintQuietMs);
}
const hintReadRequest = z.strictObject({ ...hintScope, messageIds: z.array(id).min(1).max(100) })
  .refine(request => new Set(request.messageIds).size === request.messageIds.length);
const hintReadResult = z.strictObject({ ...position, rootId: id.nullable(), hints: z.array(conversationHintSchema).max(100) })
  .refine(page => new Set(page.hints.map(h => h.messageId)).size === page.hints.length &&
    page.hints.every(h => h.channelId === page.channelId && h.epoch === page.epoch && h.rootId === page.rootId));

export const groupOperationSchemas = {
  resolveTask: z.discriminatedUnion('action', [
    z.strictObject({ action: z.literal('cancel'), assignmentId: id, taskId: id, clientKey: id }),
    z.strictObject({ action: z.literal('reassign'), assignmentId: id, taskId: id, clientKey: id, toBotId: id }),
  ]),
  readHints: hintReadRequest,
  readVisibility: z.strictObject({ ...scope, deviceId: id }),
  readSettings: z.strictObject({}),
  updateSettings: z.strictObject({ botExchangeCap: z.int().positive(), clientKey: id }),
  create: z.strictObject({ title: label, clientKey: id, memberIds: z.array(id).max(100).optional() }),
  requestInvite: z.strictObject({ ...scope, botId: id, clientKey: id }),
  membership: z.strictObject({ ...scope, botId: id, action: z.enum(['add', 'remove']), clientKey: id }),
  visibility: z.strictObject({ ...scope, deviceId: id, visible: z.boolean(), clientKey: id }),
  selectHint: z.strictObject({ ...hintScope, messageId: id, botId: id, clientKey: id }),
  dismissHint: z.strictObject(hintScope),
  retryDispatch: z.strictObject({ ...scope, dispatchId: id, clientKey: id }),
} as const;
export const workerProjectionSchema = z.strictObject({ assignmentId: id, sessionId: id, botId: id,
  origin: conversationOriginSchema.nullable(), detailId: id, title: label, status: label, readOnly: z.literal(true), latestProgress: text.nullable(), progressAt: count.nullable() });
// Private owner projection. Stable task-local sequence numbers order both sides of the exchange.
export const taskActivityEntrySchema = z.strictObject({
  id, seq: z.int().positive(), at: count, assignmentId: id, workerSessionId: id,
  from: z.strictObject({ kind: z.enum(['bot', 'worker']), id, name: label }),
  tone: z.enum(['started', 'progress', 'done', 'failed', 'allowed', 'denied', 'info']),
  text: z.string().min(1).max(8192),
});
export const taskActivityPageSchema = z.strictObject({
  botId: id, taskId: id, revision: count, items: z.array(taskActivityEntrySchema).max(100), nextCursor: cursor.nullable(),
}).refine(page => new Set(page.items.map(row => row.id)).size === page.items.length &&
  page.items.every((row, i) => (i === 0 || page.items[i - 1]!.seq < row.seq) &&
    row.from.id === (row.from.kind === 'bot' ? page.botId : row.workerSessionId)));
export type TaskActivityPage = z.infer<typeof taskActivityPageSchema>;
export const taskProjectionSchema = z.strictObject({ taskId: id, title: label, status: label,
  origin: conversationOriginSchema.nullable(), workers: z.array(workerProjectionSchema),
  activity: taskActivityPageSchema.optional(),
  decision: decision.nullable(),
  ownerDecision: publicDecision.extend({ target: conversationEntryTargetSchema }).optional(),
  ownerResolution: z.enum(['cancel_or_reassign']).nullable() })
  .refine(task => !task.activity || (task.activity.taskId === task.taskId &&
    (!task.origin || task.activity.botId === task.origin.botId)));
export type ConversationOrigin = z.infer<typeof conversationOriginSchema>;
export type ConversationDirectory = z.infer<typeof conversationDirectorySchema>;
export type ConversationHistory = z.infer<typeof conversationHistorySchema>;
export type ConversationThread = z.infer<typeof conversationThreadSchema>;
export type TaskProjection = z.infer<typeof taskProjectionSchema>;

// This context is derived and refreshed by the Host, never deserialized from a caller.
export type ConversationReadAuthority =
  | { viewer: 'owner' }
  | { viewer: 'member'; botId: string; membershipGeneration: number }
  | { viewer: 'paired'; deviceId: string; readGrant: boolean; visibleDmIds: ReadonlySet<string>;
      visibleGroupIds: ReadonlySet<string> };

export function pairedChannelReadable(authority: Extract<ConversationReadAuthority, { viewer: 'paired' }>,
  channel: { kind: 'dm' | 'group'; channelId: string }): boolean {
  return authority.readGrant && (channel.kind === 'dm' ? authority.visibleDmIds : authority.visibleGroupIds).has(channel.channelId);
}

export function matchesHintName(plainText: string, memberName: string): boolean {
  const name = memberName.normalize('NFC');
  if (!/^\p{Lu}/u.test(name)) return false;
  const escaped = name.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
  return new RegExp('(?<![\\p{L}\\p{N}\\p{M}_])' + escaped + '(?![\\p{L}\\p{N}\\p{M}_])', 'u')
    .test(plainText.normalize('NFC'));
}

const conversationPagePosition = z.strictObject({ channelId: id,
  cursor: cursor.optional(), around: id.optional(), limit: z.int().min(1).max(100).optional(),
});
export const conversationPageQuerySchema = conversationPagePosition.extend({ rootId: id.optional() })
  .refine(query => !(query.cursor && query.around));
export const conversationReadAckSchema = z.strictObject({ ...scope, rootId: id.nullable(),
  visibleFence: z.string().min(1).max(8192), throughSeq: count });
export const conversationSubscriptionSchema = z.strictObject({ ...scope, rootId: id.nullable() });

export function threadReplyAttention(input: { authorKind: 'owner' | 'bot' | 'human'; ownerParticipated: boolean; alsoSend: boolean }) {
  const incoming = input.authorKind !== 'owner';
  return { rootUnread: incoming && input.ownerParticipated,
    conversationAttention: incoming && (input.ownerParticipated || input.alsoSend) };
}

export const groupOperationResults = {
  resolveTask: z.strictObject({ taskId: id, assignmentId: id, resolutionId: id }),
  readHints: hintReadResult,
  readVisibility: z.strictObject({ ...position, deviceId: id, visible: z.boolean() }),
  readSettings: globalConversationSettingsSchema,
  updateSettings: globalConversationSettingsSchema,
  create: z.strictObject(position),
  requestInvite: z.strictObject({ ...position, askId: id }),
  membership: z.strictObject({ ...position, botId: id, generation: count, active: z.boolean() }),
  visibility: z.strictObject({ ...position, deviceId: id, visible: z.boolean() }),
  selectHint: z.strictObject({ ...position, messageId: id, botId: id, dispatchId: id }),
  dismissHint: z.strictObject({ ...hintScope, dismissed: z.literal(true) }),
  retryDispatch: z.strictObject({ ...position, dispatchId: id, state: channelDispatchStateSchema, queuePosition: z.int().positive().optional() }),
} satisfies Record<keyof typeof groupOperationSchemas, z.ZodType>;

/** The empty method table is the production default until the group adapter is installed. */
export function groupMethodsForHost(groupAdapterReady = false) {
  return groupAdapterReady ? groupOperationSchemas : {};
}

// Owner-wide revision and badge cover the complete authorized set, across all pages.
export const followedThreadsQuerySchema = z.strictObject({ cursor: cursor.optional(), limit: z.int().min(1).max(100).optional() });
const followedReason = z.enum(['started', 'replied', 'mentioned', 'bot_replied_to_owner_post', 'manual']);
const followedReply = z.strictObject({ id, author: actor, at: count, excerpt: z.string().max(512) });
const followedRoot = conversationRootSchema.pick({ kind: true, id: true, seq: true, createdAt: true, author: true })
  .extend({ text: z.string().max(512), summary: z.strictObject({
    replyCount: count, unreadReplyCount: count, hasUnreadReplies: z.boolean(), latestReply: followedReply.nullable(),
  }) });
export const followedThreadSchema = z.strictObject({ ...scope, channelKind: z.enum(['dm', 'group']), channelTitle: label,
  root: followedRoot, lastActivityAt: count, followedReason,
}).refine(row => {
  const summary = row.root.summary;
  return summary.unreadReplyCount <= summary.replyCount &&
    summary.hasUnreadReplies === (summary.unreadReplyCount > 0) &&
    (summary.latestReply === null) === (summary.replyCount === 0) &&
    row.lastActivityAt === (summary.latestReply?.at ?? row.root.createdAt);
});
export type FollowedThread = z.infer<typeof followedThreadSchema>;
function compareIds(a: string, b: string) { return a < b ? -1 : a > b ? 1 : 0; }
export function compareFollowedThreads(a: FollowedThread, b: FollowedThread) {
  return b.lastActivityAt - a.lastActivityAt || compareIds(a.channelId, b.channelId) || compareIds(a.root.id, b.root.id);
}
export const followedThreadsPageSchema = z.strictObject({ revision: count, unreadThreadCount: count,
  items: z.array(followedThreadSchema).max(100), nextCursor: cursor.nullable(),
}).refine(page => page.unreadThreadCount >= page.items.filter(item => item.root.summary.hasUnreadReplies).length &&
  new Set(page.items.map(row => JSON.stringify([row.channelId, row.root.id]))).size === page.items.length &&
  page.items.every((row, i) => i === 0 || compareFollowedThreads(page.items[i - 1]!, row) < 0));
export type FollowedThreadsPage = z.infer<typeof followedThreadsPageSchema>;
const followSelection = z.strictObject({ ...scope, rootId: id, following: z.boolean() });
const mutationKey = z.string().min(1).max(192).refine(key => Boolean(key.trim()));
export const setFollowingSchema = z.strictObject({ idempotency_key: mutationKey, params: followSelection });
export const followingReceiptSchema = followSelection.extend({ revision: count });
export const followedThreadsChangedSchema = z.strictObject({ type: z.literal('threads.followed.changed'),
  version: z.literal(1), revision: count });
export const followedThreadsSubscribeSchema = z.strictObject({ type: z.literal('threads.followed.subscribe'),
  version: z.literal(1), lastRevision: count });
/** Local WS envelopes. Remote peers have a separate display-only invalidation schema. */
export const conversationSocketSchemas = {
  'threads.followed.changed': followedThreadsChangedSchema,
  'threads.followed.subscribe': followedThreadsSubscribeSchema,
  'channels.changed': conversationEventSchema.extend({ type: z.literal('channels.changed'), version: z.literal(1) }),
  'channels.subscribe': conversationSubscriptionSchema.extend({ type: z.literal('channels.subscribe'),
    version: z.literal(1), lastRevision: count }),
} as const;

/** Host supplies its own authorized owner page from the current membership snapshot.
 * Reads are side-effect free. Never use a request body to construct this context. */
export function projectVisibleGroupHints(
  request: z.input<typeof hintReadRequest>,
  page: { groupsReady: boolean; authorizedViewer: 'owner' | 'member' | Extract<ConversationReadAuthority, { viewer: 'paired' }>; kind: 'dm' | 'group';
    channelId: string; epoch: string; revision: number; rootId: string | null;
    visibleMessageIds: ReadonlySet<string>; currentBotIds: ReadonlySet<string> },
  persisted: readonly z.output<typeof conversationHintSchema>[],
): z.output<typeof hintReadResult> {
  hintReadRequest.parse(request);
  const viewer = page.authorizedViewer;
  const readable = viewer === 'owner' || (typeof viewer === 'object' && pairedChannelReadable(viewer, page));
  if (!page.groupsReady || page.kind !== 'group' || !readable ||
      page.channelId !== request.channelId || page.epoch !== request.epoch || page.rootId !== request.rootId ||
      !request.messageIds.every(key => page.visibleMessageIds.has(key))) {
    throw new Error('Hint scope unavailable');
  }
  const requested = new Set(request.messageIds);
  const hints = persisted.filter(h => h.channelId === page.channelId && h.epoch === page.epoch &&
      h.rootId === page.rootId && requested.has(h.messageId))
    .map(h => ({ ...h, candidateBotIds: h.candidateBotIds.filter(key => page.currentBotIds.has(key)) }));
  return hintReadResult.parse({ channelId: page.channelId, epoch: page.epoch,
    rootId: page.rootId, revision: page.revision, hints });
}

const inputString = z.string().max(65536);
const answerInputs = z.record(z.string().min(1).max(2048),
  z.union([inputString, z.boolean(), z.array(inputString).max(100)]))
  .refine(inputs => Object.keys(inputs).length <= 100);
const decisionAnswer = z.strictObject({
  occurrenceId: id, target: conversationEntryTargetSchema, optionId: z.string().min(1).max(2048), inputs: answerInputs,
});
export const conversationDecisionAnswerSchema = z.strictObject({ idempotency_key: mutationKey, params: decisionAnswer });
export const conversationDecisionReceiptSchema = z.strictObject({
  occurrenceId: id, target: conversationEntryTargetSchema, answered: z.literal(true), revision: count,
});

/** Host-only binding loaded from the authorized, still-pending occurrence. The native
 * handler rechecks live permission, required fields and provider-specific value rules. */
type PendingDecision = {
  occurrenceId: string;
  target: ConversationEntryTarget;
  response: z.infer<typeof questionResponseSchema>;
  backing: z.infer<typeof channelQuestionSchema.shape.target>;
};

export function routeConversationDecisionAnswer(request: z.infer<typeof conversationDecisionAnswerSchema>, pending: PendingDecision) {
  const { params } = conversationDecisionAnswerSchema.parse(request);
  const { target } = pending;
  if (params.occurrenceId !== pending.occurrenceId || params.target.channelId !== target.channelId ||
      params.target.epoch !== target.epoch || params.target.rootId !== target.rootId || params.target.entryId !== target.entryId) {
    throw new Error('Decision occurrence unavailable');
  }
  const choices = pending.response.choices.filter(choice =>
    (choice.kind === 'decision' ? choice.decision : choice.optionId) === params.optionId);
  const choice = choices[0];
  if (choices.length !== 1 || !choice) throw new Error('Invalid decision option');
  for (const [key, value] of Object.entries(params.inputs)) {
    const input = pending.response.inputs.find(field => field.id === key);
    if (!input) throw new Error('Unknown decision input');
    const validType = input.type === 'multi_select' ? Array.isArray(value)
      : input.type === 'boolean' ? typeof value === 'boolean' : typeof value === 'string';
    if (!validType) throw new Error('Invalid decision input type');
    const values = Array.isArray(value) ? value : [value];
    const allowed = input.choices?.map(choice => choice.value);
    if (allowed?.length && values.some(v => typeof v !== 'string' || !allowed.includes(v))) {
      throw new Error('Invalid decision input choice');
    }
  }
  if (pending.backing.type === 'ask') {
    if (choice.kind !== 'ask' || Object.keys(params.inputs).length) throw new Error('Invalid ask response');
    return { ...pending.backing, optionId: choice.optionId } as const;
  }
  if (choice.kind === 'ask') throw new Error('Invalid interaction response');
  return { ...pending.backing, decision: choice.decision, answers: params.inputs,
    ...(choice.kind === 'native' ? { nativeOptionId: choice.optionId } : {}) } as const;
}

/** Parsed local operation payloads (path parameters included). Host owns HTTP registration. */
export const conversationLocalMethods = {
  answerDecision: { params: conversationDecisionAnswerSchema, result: conversationDecisionReceiptSchema },
  followedThreads: { params: followedThreadsQuerySchema, result: followedThreadsPageSchema },
  setFollowing: { params: setFollowingSchema, result: followingReceiptSchema },
  list: { params: z.strictObject({ cursor: cursor.optional(), limit: z.int().min(1).max(100).optional() }),
    result: conversationDirectorySchema },
  history: { params: conversationPagePosition
    .refine(p => !(p.cursor && p.around)), result: conversationHistorySchema },
  thread: { params: conversationPageQuerySchema.safeExtend({ rootId: id }), result: conversationThreadSchema },
  send: { params: conversationOwnerSendSchema, result: conversationReceiptSchema },
  acknowledge: { params: conversationReadAckSchema, result: z.strictObject({ ...position, rootId: id.nullable(), readThrough: count }) },
  tasks: { params: z.strictObject({ botId: id, cursor: cursor.optional() }),
    result: z.strictObject({ items: z.array(taskProjectionSchema).max(100), nextCursor: cursor.nullable() }) },
  task: { params: z.strictObject({ botId: id, taskId: id }), result: taskProjectionSchema },
  taskActivity: { params: z.strictObject({ botId: id, taskId: id, cursor: cursor.optional(), limit: z.int().min(1).max(100).optional() }),
    result: taskActivityPageSchema },
} as const;

/** Paths and verbs shared by local Host and desktop clients. IDs in URLs are authoritative.
 * The adapter supplies them to the params validator with the body/query. */
export const conversationRoutes = {
  answerDecision: 'POST /api/pa/decisions/:occurrenceId/answer',
  followedThreads: 'GET /api/pa/followed-threads',
  setFollowing: 'PUT /api/pa/followed-threads',
  list: 'GET /api/pa/channels',
  history: 'GET /api/pa/channels/:channelId/history',
  thread: 'GET /api/pa/channels/:channelId/threads/:rootId',
  send: 'POST /api/pa/channels/:channelId/messages',
  acknowledge: 'PUT /api/pa/channels/:channelId/reads',
  tasks: 'GET /api/pa/bots/:botId/tasks',
  task: 'GET /api/pa/bots/:botId/tasks/:taskId/projection',
  taskActivity: 'GET /api/pa/bots/:botId/tasks/:taskId/activity',
} as const satisfies Record<keyof typeof conversationLocalMethods, string>;

export const groupRoutes = {
  readHints: 'POST /api/pa/channels/:channelId/hints/query',
  selectHint: 'POST /api/pa/channels/:channelId/hints/select',
  dismissHint: 'POST /api/pa/channels/:channelId/hints/dismiss',
  create: 'POST /api/pa/channels',
  requestInvite: 'POST /api/pa/channels/:channelId/invitations',
  membership: 'PUT /api/pa/channels/:channelId/members/:botId',
  readVisibility: 'GET /api/pa/channels/:channelId/devices/:deviceId',
  visibility: 'PUT /api/pa/channels/:channelId/devices/:deviceId',
  readSettings: 'GET /api/pa/group-settings',
  updateSettings: 'PUT /api/pa/group-settings',
  resolveTask: 'POST /api/pa/group-tasks/:taskId/resolutions',
  retryDispatch: 'POST /api/pa/channels/:channelId/dispatches/:dispatchId/retry',
} as const satisfies Record<keyof typeof groupOperationSchemas, string>;

export const remoteBotSummarySchema = z.strictObject({
  memberId: id.nullable(),
  environmentId: id,
  environmentName: label,
  remoteBotId: id,
  name: label,
  icon: z.string().min(1).max(128),
  color: z.string().min(1).max(128),
  connected: z.boolean(),
  allowExternalChannels: z.boolean(),
  status: channelMemberStatusSchema,
  handle: id.optional(),
  hostDeviceId: id.optional(),
  avatarUrl: z.string().min(1).max(2048).optional(),
  dmVisibility: z.enum(['private', 'public']).optional(),
  canDm: z.boolean().optional(),
});
export type RemoteBotSummary = z.infer<typeof remoteBotSummarySchema>;

/** Maximum number of remote bots returned in a single directory list (aligned with host-go). */
export const MAX_REMOTE_BOTS_LIST = 1000;

export const remoteBotsListResultSchema = z.strictObject({
  items: z.array(remoteBotSummarySchema).max(MAX_REMOTE_BOTS_LIST),
});
export const remoteBotLinkRequestSchema = z.strictObject({
  environmentId: id,
  remoteBotId: id,
});
export const remoteBotLinkResultSchema = z.strictObject({
  memberId: id,
  bot: remoteBotSummarySchema,
});
export const remoteBotRoutes = {
  list: 'GET /api/pa/remote-bots',
  link: 'POST /api/pa/remote-bots/link',
} as const;
