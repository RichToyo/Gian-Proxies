/** Release captain scenes for the web harness. All times and identities are deterministic. */
import { askQuestionResponse } from './bot-channel.js';
import { parseProxyPluginId } from './plugin-id.js';
import type { z } from 'zod';
import type { PaNeedsYouItem } from './bots.js';
import type { channelQuestionSchema, replyResultSchema, messageSchema } from './bot-channel.js';
import type { BackgroundPage, BotChannelChanged, ChannelPage, JobCard, ThreadPage, ThreadReply } from './bot-channel.js';

const botId = 'release-captain';
const channel = { scope: 'channel' as const, botId };
const thread = (rootId: string) => ({ scope: 'thread' as const, rootId, botId });
const time = (seq: number) => Date.UTC(2026, 11, seq < 3 ? 7 : 8, 9) + seq * 60_000;
const viewerActorId = 'owner-local';
const owner = { kind: 'owner', name: 'You' } as const;
const bot = { kind: 'bot', name: 'Release captain' } as const;
const codex = { kind: 'worker', agentKind: parseProxyPluginId('codex'), name: 'Codex' } as const;
const claude = { kind: 'worker', agentKind: parseProxyPluginId('claude'), name: 'Claude' } as const;
const row = (id: string, seq: number) => ({ id, seq, createdAt: time(seq), revision: 1 });
const window = { version: 1 as const, epoch: 'release-day', revision: 1, nextCursor: null, newerCursor: null };
const page = { ...window, viewerActorId, readThrough: 0, deliveredThrough: 0 };
const empty = { replyCount: 0, newCount: 0, questionCount: 0, lastReplyAt: null, participants: [], questionEntryId: null };
function message(id: string, seq: number, author: 'owner' | 'bot', text: string, replies = 0): z.infer<typeof messageSchema> {
  return { ...row(id, seq), kind: 'message' as const, destination: channel, author, text, attachments: [],
    reactions: [], receiptDetail: null, receipt: author === 'owner' ? 'done' as const : null,
    attention: author === 'owner' ? 'none' as const : 'channel' as const,
    summary: { ...empty, replyCount: replies, participants: replies ? [owner, bot] : [] } };
}
const morning = message('morning', 1, 'bot', 'Checkout is green. Two items need a decision before 2.4.1.', 2);
const request = message('request', 2, 'owner', 'Please double-check checkout on Safari.', 1);
function reply(root: string, seq: number, author: 'owner' | 'bot', text: string): ThreadReply {
  return { ...row('reply-' + seq, seq), kind: 'reply', destination: thread(root), author, text, reactions: [],
    receiptDetail: null, receipt: author === 'owner' ? 'done' : null, attention: author === 'owner' ? 'none' : 'thread', attachments: [] };
}
const live: JobCard = { ...row('checkout', 3), kind: 'job', destination: channel, attention: 'none',
  startedAt: time(3), closedAt: null, latestUpdateAt: time(11), jobId: 'work-checkout', title: 'Validate checkout', state: 'needs_you',
  step: { index: 2, total: 3, title: 'Compare snapshots' }, latestUpdate: 'Safari passed. The header moved by two pixels.',
  workers: [{ agent: 'Codex', agentKind: codex.agentKind, sessionId: 'worker-safari', title: 'Safari smoke', state: 'done' },
    { agent: 'Claude', agentKind: claude.agentKind, sessionId: 'worker-visual', title: 'Compare snapshots', state: 'working' }],
  summary: { replyCount: 3, newCount: 2, questionCount: 1, questionEntryId: 'snapshot-question',
    lastReplyAt: time(11), participants: [codex, claude, owner, bot] } };
const closed: JobCard = { ...live, ...row('electron', 4), jobId: 'work-electron', title: 'Update Electron',
  startedAt: time(4), closedAt: time(12), latestUpdateAt: time(12), state: 'cancelled', step: null, latestUpdate: 'Deferred to 2.4.2.',
  workers: [{ agent: 'Codex', agentKind: codex.agentKind, sessionId: 'worker-electron', title: 'Verify signing', state: 'denied' }],
  summary: { ...empty, replyCount: 1, participants: [bot], lastReplyAt: time(12) } };
const finished: JobCard = { ...closed, ...row('docs', 5), title: 'Publish release notes', jobId: 'work-docs',
  startedAt: time(5), closedAt: time(14), latestUpdateAt: time(14), state: 'done', latestUpdate: 'Release notes are ready.', workers: [], summary: { ...closed.summary, lastReplyAt: time(14) } };
const question = { ...row('snapshot-question', 11), kind: 'question' as const, destination: thread(live.id),
  attention: 'thread' as const, text: 'Accept the Safari header change?', options: ['Accept', 'Investigate'], response: askQuestionResponse('ask-safari', ['Accept', 'Investigate']),
  target: { type: 'ask' as const, askId: 'ask-safari' }, resolution: null, resolvedAt: null, freeText: true };
const quiet = { attention: 'none' as const, countsAsUnread: false as const };
function terminal(job: JobCard, seq: number, outcome: 'cancelled' | 'done') {
  const result = { ...row('result-' + job.id, seq), ...quiet, kind: 'result' as const, destination: thread(job.id),
    jobId: job.jobId, outcome, text: job.latestUpdate };
  const excerpt = { ...row('excerpt-' + job.id, seq + 1), ...quiet, kind: 'excerpt' as const, destination: channel,
    originTitle: job.title, originEntryId: result.id, originRootId: job.id, jobId: job.jobId, outcome, text: result.text };
  return { result, excerpt };
}
const close = terminal(closed, 12, 'cancelled');
const finish = terminal(finished, 14, 'done');
const imageReply = reply(live.id, 10, 'bot', 'Here is the Safari comparison.');
imageReply.attachments.push({ kind: 'image', ref: 'safari-comparison', name: 'Safari comparison.png' });
morning.summary.lastReplyAt = time(7);
request.summary.lastReplyAt = time(8);
request.reactions.push({ emoji: '👍', actorId: 'release-captain' });
request.reactions.push({ emoji: '👍', actorId: viewerActorId });
request.receipt = 'picked_up';
const failed = message('failed-owner', 21, 'owner', 'Re-run the signing checks.');
failed.receipt = 'failed';
failed.receiptDetail = 'Codex stopped: rate limit reached';
const channelQuestion: z.infer<typeof channelQuestionSchema> = {
  ...question, ...row('window-question', 17), attention: 'channel', destination: channel,
  target: { type: 'ask', askId: 'ask-window' }, text: 'Keep the current release window?', options: ['Keep it', 'Move it'], response: askQuestionResponse('ask-window', ['Keep it', 'Move it']),
  summary: { ...empty, replyCount: 1, newCount: 0, participants: [owner], lastReplyAt: time(32) },
};
const approval = { ...question, ...row('signing-approval', 22), destination: thread(morning.id),
  target: { type: 'approval' as const, sessionId: 'signer', interactionId: 'approve-signing' },
  text: 'Allow the signing check?', options: ['Allow', 'Deny'], response: { choices: [
    {kind: 'native' as const, optionId: 'sign/run-once', decision: 'allow_once' as const, label: 'Allow'},
    {kind: 'native' as const, optionId: 'sign/skip', decision: 'decline' as const, label: 'Deny'},
  ], inputs: [] }, freeText: false };
morning.summary = { ...morning.summary, replyCount: 3, newCount: 1, questionCount: 1,
  questionEntryId: approval.id, lastReplyAt: time(22) };
const alsoSent = reply(live.id, 23, 'owner', 'Include this Safari comparison in the release notes.');
alsoSent.attachments.push(...imageReply.attachments);
alsoSent.reactions.push({ emoji: '👍', actorId: botId });
export const alsoSentResult = {
  version: 1, entry: alsoSent, deliveryId: 'delivery-23',
  mirror: { ...alsoSent, ...row('also-sent', 24), ...quiet, kind: 'mirror', destination: channel,
    originEntryId: alsoSent.id, originRootId: live.id, originTitle: live.title },
} satisfies z.infer<typeof replyResultSchema>;
type Activity = Extract<ThreadPage['items'][number], { kind: 'timeline' }>;
function activity(seq: number, event: Activity['event'], tone: Activity['tone'], actor: Activity['actor'], text: string): Activity {
  return { ...row('activity-' + seq, seq), kind: 'timeline', destination: thread(live.id), event, tone, actor, text,
    workerSessionId: actor.kind === 'worker' ? 'worker-visual' : null, attention: 'thread' };
}
const activities = [
  activity(25, 'worker', 'started', claude, 'Snapshot comparison started.'),
  activity(26, 'progress', 'progress', claude, 'Two browser targets checked.'),
  activity(27, 'worker', 'failed', claude, 'The signing sandbox timed out.'),
  activity(28, 'decision', 'denied', bot, 'Denied unrestricted network access.'),
  activity(29, 'decision', 'allowed', bot, 'Allowed local snapshot access.'),
  activity(30, 'artifact', 'info', claude, 'Saved the comparison image.'),
  activity(31, 'follow_up', 'info', bot, 'Re-check the bisect after signing.'),
];
live.summary = { ...live.summary, replyCount: 11, newCount: 9, lastReplyAt: time(31) };
const working: JobCard = { ...live, ...row('packaging', 33), title: 'Package release candidate', jobId: 'work-package',
  state: 'working', startedAt: time(33), latestUpdateAt: time(33), latestUpdate: 'Collecting artifacts.',
  workers: [], step: { index: 1, total: 3, title: 'Collect artifacts' }, summary: empty };
export const channelScene: ChannelPage = { ...page, readThrough: 15, deliveredThrough: 33, items: [
  morning, request, live, closed, finished, close.excerpt, finish.excerpt,
  message('empty-owner', 16, 'owner', 'Leave the release window open.'), channelQuestion, failed, alsoSentResult.mirror, working,
] };
export const threadScenes: Record<string, ThreadPage> = {
  morning: { ...page, root: morning, deliveredThrough: 22, readThrough: 7, items: [
    reply(morning.id, 6, 'owner', 'Which platform is left?'), reply(morning.id, 7, 'bot', 'Safari on macOS.'), approval] },
  request: { ...page, root: request, deliveredThrough: 8, readThrough: 8,
    items: [reply(request.id, 8, 'bot', 'I added Safari to the smoke test.')] },
  checkout: { ...page, root: live, deliveredThrough: 31, readThrough: 9, items: [
    { ...row('smoke', 9), kind: 'timeline', destination: thread(live.id), event: 'worker', text: 'Safari smoke passed.',
      actor: codex, tone: 'done', workerSessionId: 'worker-safari', attention: 'thread' }, imageReply, question, alsoSent, ...activities] },
  'window-question': { ...page, root: channelQuestion, deliveredThrough: 32, items: [
    reply(channelQuestion.id, 32, 'owner', 'I can keep the original window.')] },
  electron: { ...page, root: closed, items: [close.result], deliveredThrough: 12 },
  docs: { ...page, root: finished, items: [finish.result], deliveredThrough: 14 },
};
export const needsYouScene: PaNeedsYouItem[] = [
  { kind: 'ask', id: 'ask-safari', title: live.title, detail: question.text, options: question.options, response: question.response,
    at: question.createdAt, taskId: live.jobId, sessionId: null, interactionId: null,
    focus: { kind: 'job_question', botId, rootId: live.id, questionEntryId: question.id } },
  { kind: 'ask', id: 'ask-window', title: 'Release window', detail: channelQuestion.text, options: channelQuestion.options, response: channelQuestion.response,
    at: channelQuestion.createdAt, taskId: null, sessionId: null, interactionId: null,
    focus: { kind: 'channel_question', botId, entryId: channelQuestion.id } },
  { kind: 'approval', id: approval.target.interactionId, title: 'Signing check', detail: approval.text, options: approval.options, response: approval.response,
    at: approval.createdAt, taskId: null, sessionId: approval.target.sessionId, interactionId: approval.target.interactionId,
    focus: { kind: 'message_question', botId, rootId: morning.id, questionEntryId: approval.id } },
];
export const backgroundScene: BackgroundPage = { ...window,
  items: (['memory_prompt', 'automation', 'connector_event'] as const).map((category, i) => ({
    ...row('background-' + i, 18 + i), ...quiet, kind: 'background', destination: { scope: 'background', botId },
    category, hasDetail: i !== 2, subtitle: ['Scheduled memory review', 'Updated the release journal', 'Main checks completed'][i]!, sourceId: 'run-' + i,
    sourceName: ['Memory review', 'Release watch', 'GitHub'][i]!, title: ['Review overnight notes', 'Check release window', 'PR merged'][i]!,
  })) };
export const memoryDetailScene = { version: 1, entry: backgroundScene.items[0]!, safeDetail: 'Review yesterday’s release decisions and retain durable preferences.' } as const;

/** Request newest first, then follow nextCursor. Display each page in ascending order. */
export function longHistoryScene(): ChannelPage[] {
  return [100, 50, 0].map(start => ({ ...page, deliveredThrough: start + 50,
    nextCursor: start ? 'older-' + start : null,
    items: Array.from({ length: 50 }, (_, i) => message('history-' + (start + i + 1), start + i + 1, 'bot',
      'Release check ' + (start + i + 1) + ' passed.')) }));
}

/** Same checkout card after acceptance. Its earlier unread replies survive completion. */
const completedCheckout: JobCard = {
  ...live, revision: 3, latestUpdateAt: time(35), closedAt: time(35), state: 'done', step: null, latestUpdate: 'Safari comparison accepted. Checkout passed.',
  workers: live.workers.map(worker => ({ ...worker, state: 'done' })),
  summary: { ...live.summary, replyCount: live.summary.replyCount + 1, questionCount: 0, questionEntryId: null, lastReplyAt: time(35) },
};
const checkoutFinish = terminal(completedCheckout, 35, 'done');
const advanced: JobCard = { ...working, revision: 2, latestUpdate: 'Artifacts collected. Signing in progress.',
  latestUpdateAt: time(34), step: { index: 2, total: 3, title: 'Sign the build' } };
export const advancedChannelScene: ChannelPage = { ...channelScene, revision: 2,
  items: channelScene.items.map(item => item.id === working.id ? advanced : item) };
export const completedChannelScene: ChannelPage = { ...advancedChannelScene, revision: 3, deliveredThrough: 36,
  items: [...advancedChannelScene.items.map(item => {
    if (item.id === live.id) return completedCheckout;
    if (item.id === request.id) return { ...request, revision: 3, receipt: 'done' as const };
    return item;
  }),
    { ...checkoutFinish.excerpt, revision: 3 }] };
export const completedThreadScene: ThreadPage = {
  ...threadScenes.checkout!, revision: 3, deliveredThrough: 35, root: completedCheckout,
  items: [...threadScenes.checkout!.items.map(item => item.kind === 'question' ? { ...item, revision: 3, resolution: 'Accept', resolvedAt: time(35) } : item),
    { ...checkoutFinish.result, revision: 3 }],
};

export const changeNotices: BotChannelChanged[] = [
  { type: 'bot.channel.changed', version: 1, botId, epoch: page.epoch, baseRevision: 1, revision: 2,
    scopes: ['channel'], rootIds: [working.id], changedEntryIds: [working.id], reset: false },
  { type: 'bot.channel.changed', version: 1, botId, epoch: page.epoch, baseRevision: 2, revision: 3,
    scopes: ['channel', 'thread'], rootIds: [live.id, request.id],
    changedEntryIds: [live.id, request.id, question.id, checkoutFinish.result.id, checkoutFinish.excerpt.id], reset: false },
];

// A fresh snapshot per call so a UI test can simulate a revocation or acknowledgment.
export function conversationScene() {
  const scope = { channelId: 'build', epoch: 'epoch-1' };
  const page = { ...scope, readThrough: 1, deliveredThrough: 3, visibleFence: 'issued', revision: 3, nextCursor: null, newerCursor: null };
  const owner = { id: 'owner', kind: 'owner', name: 'Owner' } as const;
  const bot = { id: 'inbox', kind: 'bot', name: 'Inbox' } as const;
  const other = { id: 'review', kind: 'bot', name: 'Review' } as const;
  const body = { attachments: [], mentionedBotIds: [] };
  const root = { ...body, id: 'question', kind: 'post', seq: 1, createdAt: 1000, author: owner,
    text: 'Check the build', summary: { replyCount: 2, latestReply: { id: 'public', at: 3000, author: other }, hasUnreadReplies: true } } as const;
  const decisionTarget = { kind: 'channel_entry', ...scope, rootId: root.id, entryId: 'private-thread' } as const;
  const ownerDecision = { occurrenceId: 'occurrence', target: decisionTarget,
    response: { inputs: [], choices: [{ kind: 'native' as const, optionId: 'once', label: 'Allow once', decision: 'allow_once' as const }] } };
  const first = { ...body, decision: ownerDecision, kind: 'reply', id: 'private-thread', seq: 2, createdAt: 2000, author: bot,
    text: 'Build passed.', rootId: root.id, alsoSend: false } as const;
  const second = { ...body, kind: 'reply' as const, rootId: root.id, id: 'public', seq: 3, createdAt: 3000, author: other, text: 'Reviewed.', alsoSend: true } as const;
  const origin = { ...scope, rootId: root.id, triggerId: root.id, botId: bot.id, dispatchId: 'dispatch', membershipGeneration: 1 };
  const worker = { origin, detailId: 'worker-detail', botId: bot.id, assignmentId: 'assignment', sessionId: 'worker', readOnly: true,
    latestProgress: 'Awaiting approval', progressAt: 2000, title: 'Check build', status: 'waiting' };
  const followedDm = {
    channelId: 'inbox-dm', epoch: 'dm-epoch', channelKind: 'dm', channelTitle: 'Inbox',
    root: { id: 'update', kind: 'post', seq: 1, createdAt: 3500, author: bot, text: 'Release notes?',
      summary: { replyCount: 3, unreadReplyCount: 2, hasUnreadReplies: true,
        latestReply: { id: 'done', author: bot, at: 4200, excerpt: 'Published the notes.' } } },
    lastActivityAt: 4200, followedReason: 'replied',
  } as const;
  const dmScope = { channelId: followedDm.channelId, epoch: followedDm.epoch };
  const dmEntry = { ...dmScope, revision: 4, title: bot.name, kind: 'dm' as const, members: [owner, bot],
    busy: false, unread: 2, needsYou: 0 };
  const dmPage = { ...dmScope, revision: 4, readThrough: 2, deliveredThrough: 4, visibleFence: 'dm-issued',
    nextCursor: null, newerCursor: null };
  const dmRoot = { ...body, id: followedDm.root.id, kind: 'post' as const, seq: 1, createdAt: followedDm.root.createdAt,
    author: bot, text: followedDm.root.text, summary: { replyCount: 3, hasUnreadReplies: true,
      latestReply: { id: 'done', author: bot, at: 4200 } } };
  const reply = { ...body, kind: 'reply' as const, rootId: dmRoot.id, alsoSend: false };
  const dmReplies = [
    { ...reply, id: 'publish', seq: 2, createdAt: 3600, author: owner, text: 'Please publish them.' },
    { ...reply, id: 'publishing', seq: 3, createdAt: 3900, author: bot, text: 'Publishing now.' },
    { ...reply, id: 'done', seq: 4, createdAt: 4200, author: bot, text: followedDm.root.summary.latestReply.excerpt },
  ];
  const dm = { directory: { nextCursor: null, items: [dmEntry] }, history: { ...dmPage, items: [dmRoot] },
    thread: { ...dmPage, root: dmRoot, items: dmReplies } };
  const assignment = { assignmentId: worker.assignmentId, workerSessionId: worker.sessionId };
  const workerAuthor = { kind: 'worker' as const, id: worker.sessionId, name: worker.title };
  const taskActivity = { taskId: 'task', botId: bot.id, revision: 3, nextCursor: null, items: [
    { ...assignment, id: 'delegate', seq: 1, at: 1100, from: bot, tone: 'started' as const, text: 'Check the build output.' },
    { ...assignment, id: 'progress', seq: 2, at: 1500, from: workerAuthor, tone: 'progress' as const, text: 'Found the signing step.' },
    { ...assignment, id: 'waiting', seq: 3, at: 2000, from: workerAuthor, tone: 'progress' as const, text: worker.latestProgress },
  ] };
  const followedGroup = { ...scope, channelKind: 'group', channelTitle: 'Build',
    root: { id: root.id, kind: root.kind, seq: root.seq, createdAt: root.createdAt, author: root.author, text: root.text,
      summary: { ...root.summary, unreadReplyCount: 2, latestReply: { ...root.summary.latestReply, excerpt: second.text } } },
    lastActivityAt: 3000, followedReason: 'bot_replied_to_owner_post',
  } as const;
  const quietDm = { ...followedDm, channelId: 'review-dm', epoch: 'review-epoch', channelTitle: 'Review',
    root: { ...followedDm.root, id: 'later', createdAt: 2000, author: owner, text: 'Review tomorrow',
      summary: { replyCount: 0, unreadReplyCount: 0, hasUnreadReplies: false, latestReply: null } },
    lastActivityAt: 2000, followedReason: 'started',
  } as const;
  return {
    dm,
    followedThreads: { revision: 3, items: [followedDm, quietDm], unreadThreadCount: 1, nextCursor: null },
    followedThreadsWithGroups: { revision: 4, items: [followedDm, followedGroup, quietDm], unreadThreadCount: 2, nextCursor: null },
    directory: { nextCursor: null, items: [{ ...scope, revision: 3, title: 'Build', kind: 'group',
      members: [owner, bot, other], busy: false, unread: 2, needsYou: 1 }, dmEntry] },
    history: { ...page, items: [root, second] }, thread: { ...page, root, items: [first, second] },
    hint: { ...scope, rootId: null, messageId: root.id, candidateBotIds: [bot.id], dismissed: false, lastShownAt: 1000 },
    task: { taskId: 'task', title: 'Verify', status: 'waiting', workers: [worker], ownerResolution: null,
      origin, ownerDecision, activity: taskActivity,
      decision: { ...ownerDecision, sessionId: worker.sessionId, interactionId: 'interaction' } },
    decisionAnswer: { idempotency_key: 'owner-choice', params: { occurrenceId: ownerDecision.occurrenceId,
      target: decisionTarget, optionId: 'once', inputs: {} } },
    revoked: { ...scope, revision: 4, reason: 'revoked' },
  };
}
