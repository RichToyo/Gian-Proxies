/**
 * A bot's look (0.7 bots): an icon from a curated set of Lucide icons and a
 * colour from a small palette that reads in the warm and the dark themes.
 * The Host accepts only these values; clients render them as a tinted,
 * rounded tile.
 */
export const BOT_ICONS = [
  'bot', 'sparkles', 'brain', 'inbox', 'mail', 'message-square', 'megaphone', 'bell',
  'git-branch', 'git-pull-request', 'code', 'terminal', 'bug', 'wrench', 'hammer', 'rocket',
  'shield', 'shield-check', 'flask-conical', 'microscope', 'telescope', 'book-open', 'library', 'notebook',
  'file-text', 'newspaper', 'calendar', 'calendar-clock', 'clock', 'list-checks', 'clipboard-list', 'chart-line',
  'chart-bar', 'gauge', 'activity', 'radar', 'database', 'server', 'cloud', 'globe',
  'compass', 'target', 'briefcase', 'wallet', 'users', 'palette', 'lightbulb', 'languages',
] as const;

export type BotIcon = (typeof BOT_ICONS)[number];

export const BOT_COLORS = [
  'plum', 'rose', 'brick', 'amber', 'olive', 'green', 'teal', 'blue', 'indigo', 'slate',
] as const;

export type BotColor = (typeof BOT_COLORS)[number];

export const DEFAULT_BOT_ICON: BotIcon = 'bot';

export function isBotIcon(value: unknown): value is BotIcon {
  return typeof value === 'string' && (BOT_ICONS as readonly string[]).includes(value);
}

export function isBotColor(value: unknown): value is BotColor {
  return typeof value === 'string' && (BOT_COLORS as readonly string[]).includes(value);
}

/** A colour that stays the same for a bot (by its id) until one is chosen. */
export function defaultBotColor(seed: string): BotColor {
  let hash = 2166136261;
  for (let index = 0; index < seed.length; index += 1) {
    hash ^= seed.charCodeAt(index);
    hash = Math.imul(hash, 16777619);
  }
  return BOT_COLORS[(hash >>> 0) % BOT_COLORS.length]!;
}
