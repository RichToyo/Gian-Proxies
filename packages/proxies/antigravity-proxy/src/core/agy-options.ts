import type { ConfigValue, ConfigValues, GianConfigOption } from '../contracts.js';
import { ConfigValidationError } from './catalog.js';

/**
 * Permission options for the `agy` CLI Runtime. agy 1.5.24 reads these from
 * its `settings.json` once, when the process starts, so they hold per agy
 * process: each distinct choice runs in an agy process of its own (see
 * `lanes.ts`). The `agy --settings` flag is ignored by `agy acp` 1.5.24
 * (checked against the real binary), so the Proxy gives that process a
 * settings file of its own instead (see `runtime/agy-launch.ts`).
 *
 * Every option defaults to `agy-settings`: nothing is passed for that key and
 * the user's own agy setting applies. Only an explicit choice is passed. The
 * user's own agy settings file is never written.
 *
 * agy's `strict` Tool Permission (which also asks before reading files in
 * the project) is not offered: Gian shows a card for every request, so it
 * mostly adds cards for reads. Someone who wants it sets it in agy and keeps
 * "Use my agy settings".
 */
export const AGY_SETTINGS = 'agy-settings';

export const AGY_SANDBOX_OPTION = 'agy_terminal_sandbox';
export const AGY_TOOL_PERMISSION_OPTION = 'agy_tool_permission';
export const AGY_OUTSIDE_FILES_OPTION = 'agy_outside_files';

export const AGY_OPTION_IDS: ReadonlySet<string> = new Set([
  AGY_SANDBOX_OPTION, AGY_TOOL_PERMISSION_OPTION, AGY_OUTSIDE_FILES_OPTION,
]);

export type AgyToolPermission = 'request-review' | 'proceed-in-sandbox' | 'always-proceed';

/** The agy `settings.json` keys one agy process is started with. */
export interface AgySettingsOverrides {
  enableTerminalSandbox?: boolean;
  toolPermission?: AgyToolPermission;
  allowNonWorkspaceAccess?: boolean;
}

/**
 * How one agy process is started. `neverAsk` (bots and their Workers) adds
 * `--dangerously-skip-permissions`, which approves every request agy would
 * otherwise ask about; `settings` are written to that process's own
 * settings file. An empty profile is a plain `agy acp`.
 */
export interface AgyLaunchProfile {
  neverAsk?: boolean;
  settings?: AgySettingsOverrides;
}

const FOLLOW_AGY = {
  value: AGY_SETTINGS,
  displayName: 'Use my agy settings',
} as const;

const NEW_CHATS = 'A chat keeps the value it started with; new chats use the new value.';

/** The three options as Gian session options, in display order. */
export function agyPermissionOptions(): GianConfigOption[] {
  return [
    {
      id: AGY_SANDBOX_OPTION,
      displayName: 'Terminal sandbox',
      description: `Runs Antigravity's terminal commands in agy's sandbox, which limits what a command can change on this Mac. ${NEW_CHATS}`,
      binding: 'session',
      control: 'select',
      required: false,
      defaultValue: AGY_SETTINGS,
      choices: [
        { ...FOLLOW_AGY, description: 'Follow Terminal Sandbox in agy\'s own settings.' },
        { value: 'on', displayName: 'On', description: 'Run terminal commands in the sandbox.' },
        { value: 'off', displayName: 'Off', description: 'Run terminal commands without the sandbox.' },
      ],
    },
    {
      id: AGY_TOOL_PERMISSION_OPTION,
      displayName: 'Tool permission',
      description: `When Antigravity asks you before it runs a command or changes a file. Bots and the Workers they start never ask. ${NEW_CHATS}`,
      binding: 'session',
      control: 'select',
      required: false,
      defaultValue: AGY_SETTINGS,
      choices: [
        { ...FOLLOW_AGY, description: 'Follow Tool Permission in agy\'s own settings.' },
        {
          value: 'request-review', displayName: 'Ask',
          description: 'Ask before every command and every file change.',
        },
        {
          value: 'proceed-in-sandbox', displayName: 'Run sandboxed without asking',
          description: 'Run commands in the terminal sandbox without asking, and ask before a command leaves it. File changes still ask. With the sandbox off, every command asks.',
        },
        {
          value: 'always-proceed', displayName: 'Never ask',
          description: 'Run commands, file changes and tools without asking. Commands are not kept in the sandbox.',
        },
      ],
    },
    {
      id: AGY_OUTSIDE_FILES_OPTION,
      displayName: 'Files outside the project',
      description: `Whether Antigravity asks before it reads a file outside the chat's folder. ${NEW_CHATS}`,
      binding: 'session',
      control: 'select',
      required: false,
      defaultValue: AGY_SETTINGS,
      choices: [
        { ...FOLLOW_AGY, description: 'Follow Non-Workspace Access in agy\'s own settings.' },
        { value: 'ask', displayName: 'Ask', description: 'Ask before reading a file outside the chat\'s folder.' },
        {
          value: 'allow', displayName: 'Allow',
          description: 'Read files outside the chat\'s folder without asking. Changing them still follows Tool permission.',
        },
      ],
    },
  ];
}

function invalid(id: string): ConfigValidationError {
  return new ConfigValidationError('invalid_config_value', id, `Config '${id}' does not accept the provided value.`);
}

function choice(values: ConfigValues, id: string, allowed: readonly string[]): string | undefined {
  if (!Object.hasOwn(values, id)) return undefined;
  const value: ConfigValue | undefined = values[id];
  // A cleared value is the default: follow the user's agy settings.
  if (value === null || value === AGY_SETTINGS) return undefined;
  if (typeof value !== 'string' || !allowed.includes(value)) throw invalid(id);
  return value;
}

/** Explicit choices among `values` as agy settings (validated). */
export function agySettingsFromConfig(values: ConfigValues): AgySettingsOverrides {
  const settings: AgySettingsOverrides = {};
  const sandbox = choice(values, AGY_SANDBOX_OPTION, ['on', 'off']);
  if (sandbox) settings.enableTerminalSandbox = sandbox === 'on';
  const permission = choice(values, AGY_TOOL_PERMISSION_OPTION, ['request-review', 'proceed-in-sandbox', 'always-proceed']);
  if (permission) settings.toolPermission = permission as AgyToolPermission;
  const outside = choice(values, AGY_OUTSIDE_FILES_OPTION, ['ask', 'allow']);
  if (outside) settings.allowNonWorkspaceAccess = outside === 'allow';
  return settings;
}

/** Splits Proxy-owned option values from the ones agy's session takes. */
export function splitAgyConfig(values: ConfigValues): { native: ConfigValues; agy: ConfigValues } {
  const native: ConfigValues = {};
  const agy: ConfigValues = {};
  for (const [key, value] of Object.entries(values)) {
    (AGY_OPTION_IDS.has(key) ? agy : native)[key] = value;
  }
  return { native, agy };
}

/**
 * The process a conversation runs in. A conversation the Host gave Gian
 * tools to (a bot's own chat or a Worker it started) never asks, whatever
 * the user chose: its process starts with `--dangerously-skip-permissions`
 * and the user's own agy settings otherwise. Other chats run with exactly
 * the options chosen for them.
 */
export function agyLaunchProfile(values: ConfigValues, bot: boolean): AgyLaunchProfile {
  const settings = agySettingsFromConfig(values);
  if (bot) return { neverAsk: true };
  return Object.keys(settings).length ? { settings } : {};
}

/** Stable identity of a launch profile; equal profiles share one process. */
export function agyLaunchKey(profile: AgyLaunchProfile | undefined): string {
  const settings = profile?.settings ?? {};
  const ordered = Object.fromEntries(Object.keys(settings).sort().map(key => [key, settings[key as keyof AgySettingsOverrides]]));
  return JSON.stringify({ neverAsk: profile?.neverAsk === true, settings: ordered });
}

export const PLAIN_AGY_LAUNCH_KEY = agyLaunchKey({});
