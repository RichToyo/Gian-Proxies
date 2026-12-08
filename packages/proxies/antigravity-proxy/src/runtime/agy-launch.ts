import { createHash } from 'node:crypto';
import { lstat, mkdir, readFile, readdir, rename, rm, stat, symlink, writeFile } from 'node:fs/promises';
import { isAbsolute, join, relative } from 'node:path';

import type { AgyLaunchProfile } from '../core/agy-options.js';
import { agyLaunchKey } from '../core/agy-options.js';
import { AntigravityRuntimeError } from './errors.js';

/** agy's app data directory under HOME, where it reads `settings.json`. */
export const AGY_APP_DATA_DIR = join('.gemini', 'antigravity-cli');
/** Auto-approves every request agy would ask about (bots and their Workers). */
export const AGY_NEVER_ASK_ARG = '--dangerously-skip-permissions';
/** Moves agy's settings, log and cache directory (`agy acp` 1.5.24). */
export const AGY_CLI_DIR_ARG = '--cli_dir_name';
const LOG_WAIT_MS = 3_000;
const KEPT_LOGS = 10;

export interface PreparedAgyLaunch {
  /** Arguments that follow `acp`. */
  args: string[];
  /** The process's own settings directory, or null for none. */
  laneDir: string | null;
  /** Fails when agy did not use `laneDir` (its log for this pid is not there). */
  verify(pid: number): Promise<void>;
  /** Removes the settings copy once the process is gone. */
  cleanup(): Promise<void>;
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return value !== null && typeof value === 'object' && !Array.isArray(value);
}

/** The user's own agy settings; agy itself falls back to defaults on a missing or unreadable file. */
async function userSettings(path: string): Promise<Record<string, unknown>> {
  try {
    const parsed: unknown = JSON.parse(await readFile(path, 'utf8'));
    return isRecord(parsed) ? parsed : {};
  } catch {
    return {};
  }
}

async function isDirectory(path: string): Promise<boolean> {
  try {
    return (await stat(path)).isDirectory();
  } catch {
    return false;
  }
}

async function exists(path: string): Promise<boolean> {
  try {
    await lstat(path);
    return true;
  } catch {
    return false;
  }
}

async function pruneLogs(directory: string): Promise<void> {
  let names: string[];
  try {
    names = (await readdir(directory)).filter(name => name.endsWith('.log')).sort();
  } catch {
    return;
  }
  for (const name of names.slice(0, Math.max(0, names.length - KEPT_LOGS))) {
    await rm(join(directory, name), { force: true }).catch(() => undefined);
  }
}

async function hasLogFor(directory: string, pid: number): Promise<boolean> {
  try {
    return (await readdir(directory)).some(name => name.endsWith(`-${pid}.log`));
  } catch {
    return false;
  }
}

/**
 * Turns a launch profile into the `agy acp` arguments and files for one
 * process. `agy acp` 1.5.24 ignores `agy --settings` and reads
 * `settings.json` from `--cli_dir_name`, a directory it resolves under its
 * app data directory (`~/.gemini/antigravity-cli`). The Proxy points that at
 * a directory of its own (`laneRoot/<profile>`) with a relative path and
 * writes there: the user's own settings with the chosen keys replaced. agy
 * keeps conversations, sign-in and project state in the app data directory,
 * so they stay shared with the user's other agy processes; only settings,
 * logs and the cache move. The cache links back to the user's own one so
 * onboarding and project choices are the same. The user's settings file is
 * only read.
 */
export async function prepareAgyLaunch(
  profile: AgyLaunchProfile | undefined,
  options: { home: string; laneRoot: string | undefined; confirmTimeoutMs?: number },
): Promise<PreparedAgyLaunch> {
  const args = profile?.neverAsk ? [AGY_NEVER_ASK_ARG] : [];
  const overrides = profile?.settings ?? {};
  if (Object.keys(overrides).length === 0) {
    return { args, laneDir: null, verify: async () => undefined, cleanup: async () => undefined };
  }
  if (!options.laneRoot || !isAbsolute(options.laneRoot) || !isAbsolute(options.home)) {
    throw new AntigravityRuntimeError('Antigravity options need a Proxy data directory and an absolute HOME.');
  }
  const appData = join(options.home, AGY_APP_DATA_DIR);
  const key = createHash('sha256').update(agyLaunchKey(profile)).digest('hex').slice(0, 16);
  const laneDir = join(options.laneRoot, `lane-${key}`);
  const fromAppData = relative(appData, laneDir);
  if (!fromAppData || isAbsolute(fromAppData)) {
    throw new AntigravityRuntimeError('The Proxy data directory cannot be reached from agy\'s app data directory.');
  }
  await mkdir(laneDir, { recursive: true, mode: 0o700 });
  await pruneLogs(join(laneDir, 'log'));
  const settingsPath = join(laneDir, 'settings.json');
  const merged = { ...await userSettings(join(appData, 'settings.json')), ...overrides };
  const staged = `${settingsPath}.${process.pid}.tmp`;
  await writeFile(staged, `${JSON.stringify(merged, null, 2)}\n`, { mode: 0o600 });
  await rename(staged, settingsPath);
  const written = await stat(settingsPath);
  const ownCache = join(laneDir, 'cache');
  const userCache = join(appData, 'cache');
  if (!(await exists(ownCache)) && await isDirectory(userCache)) {
    await symlink(userCache, ownCache, 'dir').catch(() => undefined);
  }
  return {
    args: [...args, AGY_CLI_DIR_ARG, fromAppData],
    laneDir,
    async verify(pid: number) {
      const logs = join(laneDir, 'log');
      const deadline = Date.now() + (options.confirmTimeoutMs ?? LOG_WAIT_MS);
      while (!(await hasLogFor(logs, pid))) {
        if (Date.now() >= deadline) {
          throw new AntigravityRuntimeError(
            'This agy did not take the Antigravity options Gian set for the chat, so the chat was not started. Set the options back to "Use my agy settings", or use agy 1.5.24.',
          );
        }
        await new Promise(resolve => setTimeout(resolve, 50));
      }
    },
    async cleanup() {
      // Only the copy this launch wrote: a later launch of the same profile
      // may already have written its own.
      try {
        const current = await stat(settingsPath);
        if (current.ino === written.ino && current.mtimeMs === written.mtimeMs) await rm(settingsPath, { force: true });
      } catch {
        // Already gone.
      }
    },
  };
}
