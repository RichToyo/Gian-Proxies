import { isAbsolute, relative } from 'node:path';

/**
 * agy titles a file tool with the file's path relative to its own process
 * directory ("File ../../../../Users/me/project/notes.md"). One agy process
 * serves every session, so that directory belongs to none of them. Show the
 * path relative to the session's workspace instead, or absolute outside it.
 */
export function workspaceTitle(title: string, paths: readonly string[], cwd: string | undefined, processCwd = process.cwd()): string {
  let next = title;
  for (const path of paths) {
    if (!isAbsolute(path)) continue;
    const fromProcess = relative(processCwd, path);
    if (!fromProcess || fromProcess === path || !next.includes(fromProcess)) continue;
    const fromWorkspace = cwd ? relative(cwd, path) : '';
    const shown = cwd && fromWorkspace && !fromWorkspace.startsWith('..') && !isAbsolute(fromWorkspace) ? fromWorkspace : path;
    next = next.split(fromProcess).join(shown);
  }
  return next;
}

/** The absolute paths an ACP tool call names: its locations and diff targets. */
export function toolPaths(toolCall: { locations?: unknown; content?: unknown }): string[] {
  const paths: string[] = [];
  for (const list of [toolCall.locations, toolCall.content]) {
    if (!Array.isArray(list)) continue;
    for (const item of list) {
      const path = typeof item === 'object' && item !== null ? (item as { path?: unknown }).path : undefined;
      if (typeof path === 'string' && isAbsolute(path) && !paths.includes(path)) paths.push(path);
    }
  }
  return paths.sort((a, b) => b.length - a.length);
}
