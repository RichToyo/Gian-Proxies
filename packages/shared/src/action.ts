// The marks Gian puts around its own text in a session's messages, and what
// takes them out again before a person reads them. An older Host had agents
// write an action as a JSON envelope in their final text, so transcripts of
// that time still hold such blocks (`docs/archive/proposals/gian-task-pm-engineer.md`
// §4A.A):
//
//   <<gian:action>>
//   {"method":"create_subtask","params":{"workspace":"repoA","executor":"claude","brief":"…"}}
//   <</gian:action>>

// ── The ROLE header (RoleInjector, §4A.C / §4.8 ①) ───────────────────────────

// Gian injects a small ROLE header at the top of a session. On the Codex /
// Claude-structured "prepend to first message" path it is wrapped in these
// sentinels so the web can strip it from the visible transcript (the text still
// reaches the model). On the retired Claude hook path it
// never entered the visible conversation, so no stripping was needed there.
export const GIAN_ROLE_OPEN = '<<gian:role>>';
export const GIAN_ROLE_CLOSE = '<</gian:role>>';

/** Strip a leading sentinel-wrapped ROLE header from a message, if present.
 *  Mirrors `stripManagerSystemPrefix`: only leading blocks are removed, so a
 *  sentinel literal later in the user's own text is left intact. Returns the
 *  text unchanged when no header is found. */
export function stripGianRolePrefix(text: string): string {
  let out = text.replace(/^\s+/, '');
  while (out.startsWith(GIAN_ROLE_OPEN)) {
    const close = out.indexOf(GIAN_ROLE_CLOSE);
    if (close === -1) break;
    out = out.slice(close + GIAN_ROLE_CLOSE.length).replace(/^\s+/, '');
  }
  return out;
}

// ── The action envelope ──────────────────────────────────────────────────────

export const GIAN_ACTION_OPEN = '<<gian:action>>';
export const GIAN_ACTION_CLOSE = '<</gian:action>>';

/** Remove every `<<gian:action>>…<</gian:action>>` block from assistant text so
 *  the raw JSON envelope never shows in the transcript. Leaves surrounding
 *  prose intact. */
export function stripGianActionBlocks(text: string): string {
  let out = text;
  for (;;) {
    const open = out.indexOf(GIAN_ACTION_OPEN);
    if (open === -1) break;
    const close = out.indexOf(GIAN_ACTION_CLOSE, open);
    if (close === -1) {
      out = out.slice(0, open).trimEnd();
      break;
    }
    out = out.slice(0, open) + out.slice(close + GIAN_ACTION_CLOSE.length);
  }
  return out.replace(/\n{3,}/g, '\n\n').trim();
}
