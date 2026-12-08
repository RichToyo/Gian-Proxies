import assert from 'node:assert/strict';
import { chmod, lstat, mkdir, mkdtemp, readFile, readlink, rm, stat, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { basename, dirname, join, resolve } from 'node:path';
import { execPath } from 'node:process';
import { test } from 'node:test';
import { fileURLToPath } from 'node:url';

import { AGY_CLI_DIR_ARG, AGY_NEVER_ASK_ARG, prepareAgyLaunch } from '../src/runtime/agy-launch.js';
import { AntigravityAcpClient } from '../src/runtime/acp-client.js';
import { harnessBasenames, serverBasenames } from '../src/runtime/layout.js';

const POSIX = { skip: process.platform === 'win32', timeout: 20_000 };
const USER_SETTINGS = `${JSON.stringify({ toolPermission: 'request-review', enableTerminalSandbox: false, model: 'kept' }, null, 2)}\n`;

function fixturePath(): string {
  const here = dirname(fileURLToPath(import.meta.url));
  const parent = dirname(here);
  const testDir = basename(here) === 'test' && basename(parent) === 'dist' ? join(parent, '..', 'test') : here;
  return join(testDir, 'fixtures', 'fake-antigravity-acp.mjs');
}

function shellQuote(value: string): string {
  return `'${value.replaceAll("'", `'\\''`)}'`;
}

/** A HOME with the user's own agy settings and cache, a Proxy data dir and a fake `agy`. */
async function sandbox() {
  const root = await mkdtemp(join(tmpdir(), 'agy-launch-'));
  const home = join(root, 'home');
  const appData = join(home, '.gemini', 'antigravity-cli');
  await mkdir(join(appData, 'cache'), { recursive: true });
  await writeFile(join(appData, 'settings.json'), USER_SETTINGS);
  const laneRoot = join(root, 'proxy-data', 'agy-lanes');
  const agy = join(root, 'bin', 'agy');
  await mkdir(dirname(agy), { recursive: true });
  await writeFile(agy, `#!/bin/sh\nexec ${shellQuote(execPath)} ${shellQuote(fixturePath())} "$@"\n`, { mode: 0o755 });
  await chmod(agy, 0o755);
  return { root, home, appData, laneRoot, agy, dispose: () => rm(root, { recursive: true, force: true }) };
}

test('no explicit option passes nothing and writes nothing', async () => {
  const box = await sandbox();
  try {
    const plain = await prepareAgyLaunch({}, { home: box.home, laneRoot: box.laneRoot });
    assert.deepEqual(plain.args, []);
    assert.equal(plain.laneDir, null);
    const bot = await prepareAgyLaunch({ neverAsk: true }, { home: box.home, laneRoot: undefined });
    assert.deepEqual(bot.args, [AGY_NEVER_ASK_ARG]);
    assert.equal(bot.laneDir, null);
    await assert.rejects(() => lstat(box.laneRoot), { code: 'ENOENT' });
  } finally {
    await box.dispose();
  }
});

test('explicit options get a settings file of their own; the user\'s is only read', async () => {
  const box = await sandbox();
  try {
    const before = await stat(join(box.appData, 'settings.json'));
    const launch = await prepareAgyLaunch(
      { settings: { toolPermission: 'always-proceed', allowNonWorkspaceAccess: true } },
      { home: box.home, laneRoot: box.laneRoot, confirmTimeoutMs: 200 },
    );
    assert.equal(launch.args[0], AGY_CLI_DIR_ARG);
    assert.equal(launch.args.length, 2);
    const laneDir = launch.laneDir!;
    assert.equal(dirname(laneDir), box.laneRoot);
    // agy resolves the directory under its app data directory.
    assert.equal(resolve(box.appData, launch.args[1]!), laneDir);
    assert.deepEqual(JSON.parse(await readFile(join(laneDir, 'settings.json'), 'utf8')), {
      toolPermission: 'always-proceed', enableTerminalSandbox: false, model: 'kept', allowNonWorkspaceAccess: true,
    });
    assert.equal((await stat(join(laneDir, 'settings.json'))).mode & 0o777, 0o600);
    assert.equal((await stat(laneDir)).mode & 0o777, 0o700);
    assert.equal(await readlink(join(laneDir, 'cache')), join(box.appData, 'cache'));
    assert.equal(await readFile(join(box.appData, 'settings.json'), 'utf8'), USER_SETTINGS);
    assert.equal((await stat(join(box.appData, 'settings.json'))).mtimeMs, before.mtimeMs);
    await assert.rejects(() => launch.verify(4242), /did not take the Antigravity options/);
    await mkdir(join(laneDir, 'log'), { recursive: true });
    await writeFile(join(laneDir, 'log', 'cli-20261206-4242.log'), '');
    await launch.verify(4242);
    // Same profile, same directory; another profile, another one.
    const again = await prepareAgyLaunch({ settings: { allowNonWorkspaceAccess: true, toolPermission: 'always-proceed' } }, { home: box.home, laneRoot: box.laneRoot });
    assert.equal(again.laneDir, laneDir);
    const other = await prepareAgyLaunch({ settings: { enableTerminalSandbox: true } }, { home: box.home, laneRoot: box.laneRoot });
    assert.notEqual(other.laneDir, laneDir);
    // A later launch's file is not removed by an earlier launch's cleanup.
    await launch.cleanup();
    assert.ok((await stat(join(laneDir, 'settings.json'))).isFile());
    await again.cleanup();
    await assert.rejects(() => stat(join(laneDir, 'settings.json')), { code: 'ENOENT' });
  } finally {
    await box.dispose();
  }
});

test('a missing or unreadable user settings file leaves only the chosen keys', async () => {
  const box = await sandbox();
  try {
    await writeFile(join(box.appData, 'settings.json'), '{ not json');
    const launch = await prepareAgyLaunch({ settings: { enableTerminalSandbox: true } }, { home: box.home, laneRoot: box.laneRoot });
    assert.deepEqual(JSON.parse(await readFile(join(launch.laneDir!, 'settings.json'), 'utf8')), { enableTerminalSandbox: true });
    await assert.rejects(
      () => prepareAgyLaunch({ settings: { enableTerminalSandbox: true } }, { home: box.home, laneRoot: undefined }),
      /Proxy data directory/,
    );
  } finally {
    await box.dispose();
  }
});

async function startAgy(box: Awaited<ReturnType<typeof sandbox>>, launch: ConstructorParameters<typeof AntigravityAcpClient>[0]['launch'], extra: NodeJS.ProcessEnv = {}) {
  const envReport = join(box.root, `env-${Math.random()}.json`);
  const settingsReport = join(box.root, `settings-${Math.random()}.json`);
  const client = new AntigravityAcpClient({
    binaryPath: box.agy, cwd: box.root, gracefulStopMs: 1_000,
    env: { HOME: box.home, PATH: '/usr/bin:/bin', FAKE_AGY_ENV_REPORT: envReport, FAKE_AGY_SETTINGS_REPORT: settingsReport, ...extra },
    ...(launch ? { launch } : {}), laneRoot: box.laneRoot,
  });
  return {
    client,
    async argv(): Promise<string[]> {
      const report = JSON.parse(await readFile(envReport, 'utf8')) as { argv: string[] };
      return report.argv.slice(2);
    },
    async settings(): Promise<unknown> {
      return JSON.parse(await readFile(settingsReport, 'utf8'));
    },
  };
}

test('agy acp starts plain, never asking, or with its own settings', POSIX, async () => {
  const box = await sandbox();
  const started: AntigravityAcpClient[] = [];
  try {
    const plain = await startAgy(box, {});
    started.push(plain.client);
    await plain.client.ensureStarted();
    assert.deepEqual(await plain.argv(), ['acp']);

    const bot = await startAgy(box, { neverAsk: true });
    started.push(bot.client);
    await bot.client.ensureStarted();
    assert.deepEqual(await bot.argv(), ['acp', AGY_NEVER_ASK_ARG]);

    const chosen = await startAgy(box, { settings: { toolPermission: 'always-proceed', enableTerminalSandbox: true } });
    started.push(chosen.client);
    await chosen.client.ensureStarted();
    const argv = await chosen.argv();
    assert.deepEqual(argv.slice(0, 2), ['acp', AGY_CLI_DIR_ARG]);
    assert.deepEqual(await chosen.settings(), { toolPermission: 'always-proceed', enableTerminalSandbox: true, model: 'kept' });
    assert.equal(await readFile(join(box.appData, 'settings.json'), 'utf8'), USER_SETTINGS);
    const laneSettings = join(resolve(box.appData, argv[2]!), 'settings.json');
    assert.ok((await stat(laneSettings)).isFile());
    await chosen.client.stop();
    // The settings copy goes with its process.
    await assert.rejects(() => stat(laneSettings), { code: 'ENOENT' });
  } finally {
    await Promise.allSettled(started.map(client => client.stop()));
    await box.dispose();
  }
});

test('an agy that does not take its settings directory is not used', POSIX, async () => {
  const box = await sandbox();
  const agy = await startAgy(box, { settings: { toolPermission: 'request-review' } }, { FAKE_AGY_IGNORE_CLI_DIR: '1' });
  try {
    await assert.rejects(() => agy.client.ensureStarted(), /did not take the Antigravity options/);
  } finally {
    await agy.client.stop().catch(() => undefined);
    await box.dispose();
  }
});

test('the legacy server refuses permission options', POSIX, async () => {
  const box = await sandbox();
  const directory = join(box.root, 'extract');
  const server = join(directory, serverBasenames()[0]!);
  await mkdir(directory, { recursive: true });
  for (const name of [server, ...harnessBasenames().map(entry => join(directory, entry))]) {
    await writeFile(name, `#!/bin/sh\nexec ${shellQuote(execPath)} ${shellQuote(fixturePath())} "$@"\n`, { mode: 0o755 });
    await chmod(name, 0o755);
  }
  const client = new AntigravityAcpClient({
    binaryPath: server, cwd: box.root, gracefulStopMs: 1_000, env: { HOME: box.home, PATH: '/usr/bin:/bin' },
    launch: { neverAsk: true }, laneRoot: box.laneRoot,
  });
  try {
    await assert.rejects(() => client.ensureStarted(), /does not take permission options/);
  } finally {
    await client.stop().catch(() => undefined);
    await box.dispose();
  }
});
