// Per-Task Manager (PRD-v3). codex-proxy has no system/instructions channel
// (CreateSessionParams / StartTurnParams carry no such field), so the Manager's
// system prompt is prepended to its FIRST user message, wrapped in these
// sentinels. The web strips the wrapped block when rendering the Manager
// transcript (stripManagerSystemPrefix) — the prompt still reaches codex, but is
// not shown to the user. The strip happens at render time and keys on the
// sentinels, so it is robust to the codex JSONL watcher re-reading the raw
// payload (text-match reconciliation would otherwise re-surface the prompt).

export const MANAGER_SYS_OPEN = '<<gian:manager-system>>';
export const MANAGER_SYS_CLOSE = '<<gian:manager-system-end>>';

/** Strip the sentinel-wrapped Manager system prefix from a message, if present.
 *  Returns the text unchanged when no sentinels are found. The first turn can
 *  carry MULTIPLE stacked leading blocks — the host wraps its system prompt, and
 *  an older web app put a note about subtasks before the message in the SAME
 *  sentinels — so strip every leading block, not just one. Only
 *  leading blocks are stripped, so a sentinel literal later in the user's own
 *  text is left intact. */
export function stripManagerSystemPrefix(text: string): string {
  let out = text.replace(/^\s+/, '');
  while (out.startsWith(MANAGER_SYS_OPEN)) {
    const close = out.indexOf(MANAGER_SYS_CLOSE);
    if (close === -1) break;
    out = out.slice(close + MANAGER_SYS_CLOSE.length).replace(/^\s+/, '');
  }
  return out;
}
