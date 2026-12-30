/**
 * The one way to write a time (v0.8.5): "4:05 PM" or "16:05", as the Mac is
 * set, in the reader's own zone. The app, its messages and the menu bar panel
 * all take it from here, so a time never reads one way in a list and another in
 * the page beside it. What is stored and sent stays as it is.
 *
 * The desktop app reads the setting and says it (`setClockHours`), again when
 * it changes; what shows a time listens (`onClockChange`). Without the desktop
 * app the language of the browser decides.
 */
export type ClockHours = 12 | 24;

/** `window.gianClock`: what the desktop app tells each of its windows. */
export interface GianClockBridge {
  hours(): ClockHours;
  onChanged(listener: (hours: ClockHours) => void): () => void;
}

/** The hours a language and its region count to: "en-US" 12, "en-DE" 24. */
export function clockHoursOf(locale?: string): ClockHours {
  const { hourCycle } = new Intl.DateTimeFormat(locale, { hour: 'numeric' }).resolvedOptions();
  return hourCycle === 'h11' || hourCycle === 'h12' ? 12 : 24;
}

let told: ClockHours | null = null;
let usual: ClockHours | null = null;
const listeners = new Set<() => void>();

export const clockHours = (): ClockHours => told ?? (usual ??= clockHoursOf());

/** Null: nobody says it, so the language decides (again). */
export function setClockHours(hours: ClockHours | null): void {
  const before = clockHours();
  told = hours === 12 || hours === 24 ? hours : null;
  if (told === null) usual = null;
  if (clockHours() !== before) for (const listener of [...listeners]) listener();
}

export function onClockChange(listener: () => void): () => void {
  listeners.add(listener);
  return () => { listeners.delete(listener); };
}

const pad = (n: number) => String(n).padStart(2, '0');

/** The hour as it is written, and the half of the day where it needs one. The
 *  space before it doesn't break. */
function written(hour: number, rest: string, half = true): string {
  if (clockHours() === 24) return `${pad(hour)}${rest}`;
  return `${hour % 12 || 12}${rest}${half ? `\u00a0${hour < 12 ? 'AM' : 'PM'}` : ''}`;
}

export function formatTime(at: number | Date, seconds = false): string {
  const date = new Date(at);
  return written(date.getHours(), `:${pad(date.getMinutes())}${seconds ? `:${pad(date.getSeconds())}` : ''}`);
}

/** In a margin with no room for more, beside others of the same hour: "4:05". */
export function formatShortTime(at: number | Date): string {
  const date = new Date(at);
  return written(date.getHours(), `:${pad(date.getMinutes())}`, false);
}

/** A stored time of the day ("16:05") as it is written; anything else stays. */
export function formatClock(time: string): string {
  const [, hour, minute] = /^(\d{1,2}):(\d\d)$/.exec(time) ?? [];
  return hour === undefined || Number(hour) > 23 ? time : written(Number(hour), `:${minute}`);
}

/** What somebody typed ("4:05 PM", "4pm", "16:05", "1605") as it is stored, or
 *  null. A time without AM or PM goes by the 24 hours, and "4:05" by `like`:
 *  the half of the day the field had. */
export function readClock(typed: string, like?: string): string | null {
  const [, hours, minutes = '00', half] = /^\s*(\d{1,2})(?:[:.\s]?(\d\d))?\s*([ap])?\.?\s*(?:m\.?)?\s*$/i.exec(typed) ?? [];
  if (hours === undefined) return null;
  let hour = Number(hours);
  if (Number(minutes) > 59 || hour > 23 || (half && (hour < 1 || hour > 12))) return null;
  if (half) hour = (hour % 12) + (half.toLowerCase() === 'p' ? 12 : 0);
  else if (clockHours() === 12 && hours.length < 3 && hour >= 1 && hour <= 12 && !hours.startsWith('0')) {
    hour = (hour % 12) + (Number(like?.slice(0, 2) ?? 0) >= 12 ? 12 : 0);
  }
  return `${pad(hour)}:${minutes}`;
}

/** A time where no day stands over it: "4:05 PM" today, "Dec 12, 4:05 PM" on
 *  another day, "Dec 12, 2025, 4:05 PM" in another year. */
export function formatDayTime(at: number | Date, now: number | Date = Date.now(), seconds = false): string {
  const date = new Date(at);
  const today = new Date(now);
  const time = formatTime(date, seconds);
  if (date.toDateString() === today.toDateString()) return time;
  const day = date.toLocaleDateString('en-US', {
    month: 'short', day: 'numeric', ...(date.getFullYear() === today.getFullYear() ? {} : { year: 'numeric' }),
  });
  return `${day}, ${time}`;
}
