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

/** The ids the Needs you filter lists: pending conversations, then bots
 *  with an open question whose own conversation is not pending already. */
export function needsYouIds(sessions: readonly BadgeSession[], bots: readonly BadgeBot[]): Set<string> {
  const ids = new Set(sessions.filter(isNeedsYou).map(session => session.id));
  const byId = new Map(sessions.map(session => [session.id, session]));
  for (const bot of bots) {
    const chat = bot.sessionId ? byId.get(bot.sessionId) : undefined;
    if (chat && isListed(chat) && botAsks(bot)) ids.add(chat.id);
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

/** The Dock badge count for one Host snapshot. */
export function messagesBadgeCount(sessions: readonly BadgeSession[], bots: readonly BadgeBot[]): number {
  return messagesBadge(messagesCounts(sessions, bots));
}
