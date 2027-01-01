/**
 * The Messages badge: one reading shared by the Web activity-bar badge, the
 * Messages filters and the Host's Dock badge (`attention:badge`), so the
 * Dock never shows a number the app does not.
 *
 * - Unread: Done conversations not yet read.
 * - Needs you: conversations waiting on an approval or an answer
 *   (`pending`), plus a bot with an open question.
 *
 * Quiet conversations (a bot's Workers, chats another conversation made)
 * never count. A bot's channel only marks its conversation unread for posts
 * that reach the owner; Finished/Closed job posts and Status › Background
 * items do not (Host `pa_channel_entries.attention = 'none'`), so they never
 * reach this count either.
 *
 * Since v0.8.7 the messages in the IM count as well: what is addressed to the
 * owner and not read (`conversationBadge`). The Host says that number for each
 * conversation, the sidebar shows it on the row, the IM's place on the rail
 * shows the sum, and the Dock adds it to the number above.
 */

export interface BadgeSession {
  id: string;
  archived: number;
  type: string;
  status: string;
  unread: number;
  quiet_for_owner?: boolean;
  created_by_actor_kind?: string | null;
}

export interface BadgeBot {
  sessionId: string | null;
  pausedAt: number | null;
  activity?: string;
  openAsks: number;
}

/** Which of a conversation's messages may notify the owner. */
export const NOTIFICATION_LEVELS = ['all', 'mentions', 'none'] as const;
export type NotificationLevel = typeof NOTIFICATION_LEVELS[number];
export const isNotificationLevel = (value: unknown): value is NotificationLevel =>
  typeof value === 'string' && (NOTIFICATION_LEVELS as readonly string[]).includes(value);

/** Unread messages of one conversation, each in one of the three only. */
export interface BadgeConversation {
  /** In a direct message: all that somebody else wrote. */
  direct: number;
  /** Elsewhere: those that mention the owner. */
  mentions: number;
  /** Elsewhere: the other replies in threads the owner takes part in. */
  replies: number;
  /** What the owner chose for this conversation; null when nothing. */
  level: NotificationLevel | null;
  /** A channel mirrored from Slack while the owner has those switched off. */
  slackOff?: boolean;
}

export interface MessagesCounts {
  unread: number;
  later: number;
  needsYou: number;
}

/** A conversation the list shows at all: not archived, not a Task's
 *  manager (those live in the task itself). */
export function isListed(session: Pick<BadgeSession, 'archived' | 'type'>): boolean {
  return session.archived === 0 && session.type !== 'manager';
}

// Older Hosts omit the attention policy and only expose creator provenance.
export function isQuietSession(session: { quiet_for_owner?: boolean; created_by_actor_kind?: string | null }): boolean {
  return session.quiet_for_owner ?? (session.created_by_actor_kind === 'internal_session');
}

export function isUnreadDone(session: BadgeSession): boolean {
  return isListed(session) && !isQuietSession(session) && session.status === 'done' && session.unread === 1;
}

/** In Later: set aside by the owner. Only Done conversations can be there;
 *  the Host takes one out as soon as it leaves Done. */
export function isInLater(session: { status: string; later_at?: string | null; archived?: number; type?: string }): boolean {
  return session.status === 'done' && !!session.later_at
    && (session.archived ?? 0) === 0 && session.type !== 'manager';
}

export function isNeedsYou(session: BadgeSession): boolean {
  return isListed(session) && !isQuietSession(session) && session.status === 'pending';
}

/** A bot asking the owner something in its own conversation. */
export function botAsks(bot: BadgeBot): boolean {
  return !bot.pausedAt && bot.activity !== 'paused' && bot.openAsks > 0;
}

/** The ids of what needs the owner: pending conversations, then bots that ask
 *  or whose own conversation stopped at an approval. A bot's conversation has
 *  the type "manager" on some Hosts; it counts through its bot, once. */
export function needsYouIds(sessions: readonly BadgeSession[], bots: readonly BadgeBot[]): Set<string> {
  const ids = new Set(sessions.filter(isNeedsYou).map(session => session.id));
  const byId = new Map(sessions.map(session => [session.id, session]));
  for (const bot of bots) {
    const chat = bot.sessionId ? byId.get(bot.sessionId) : undefined;
    if (chat && chat.archived === 0 && (botAsks(bot) || (!isQuietSession(chat) && chat.status === 'pending'))) ids.add(chat.id);
  }
  return ids;
}

export function messagesCounts(
  sessions: readonly (BadgeSession & { later_at?: string | null })[],
  bots: readonly BadgeBot[] = [],
): MessagesCounts {
  return {
    unread: sessions.filter(isUnreadDone).length,
    later: sessions.filter(isInLater).length,
    needsYou: needsYouIds(sessions, bots).size,
  };
}

/** The Messages icon's badge: what waits on the owner plus what is unread. */
export function messagesBadge(counts: MessagesCounts): number {
  return counts.needsYou + counts.unread;
}

/** What a conversation adds: nothing when it is muted, or mirrored from Slack
 *  while those are off and nothing else was chosen for it. A plain message in
 *  a channel never counts, also not at the level "All messages". */
export function conversationBadge(conversation: BadgeConversation): number {
  if (conversation.level === 'none' || (conversation.slackOff && conversation.level === null)) return 0;
  return [conversation.direct, conversation.mentions, conversation.replies].reduce((sum, n) => sum + Math.max(0, n), 0);
}

/** The Dock badge count for one Host snapshot. */
export function messagesBadgeCount(sessions: readonly BadgeSession[], bots: readonly BadgeBot[], conversations: readonly BadgeConversation[] = []): number {
  return conversations.reduce((sum, conversation) => sum + conversationBadge(conversation), messagesBadge(messagesCounts(sessions, bots)));
}
