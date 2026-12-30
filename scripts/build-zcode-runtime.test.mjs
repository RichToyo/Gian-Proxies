import assert from 'node:assert/strict';
import { existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import test from 'node:test';

import {
  checkZcodeBuilder,
  formatZcodeCommandFailure,
  sanitizeZcodeCommandOutput,
  stageZcodeCredentialKeyring,
  ZCODE_KEYRING_PACKAGES,
  zcodeBuildEnv,
} from './build-zcode-runtime.mjs';

test('ZCode accepts compatible Node 24 builders and rejects ABI or platform drift', () => {
  for (const node of ['24.14.0', '24.22.2']) {
    checkZcodeBuilder('darwin-arm64', { node, modules: '137' });
  }
  assert.throws(() => checkZcodeBuilder('darwin-arm64', { node: '25.0.0', modules: '137' }), /Node 24/);
  assert.throws(() => checkZcodeBuilder('darwin-arm64', { node: '24.22.2', modules: '138' }), /ABI/);
  assert.throws(() => checkZcodeBuilder('linux-arm64', { node: '24.22.2', modules: '137' }), /darwin-arm64/);
});

function put(path, value) {
  mkdirSync(dirname(path), { recursive: true });
  writeFileSync(path, value);
}

/** pnpm layout: packages/shared sees only @napi-rs/keyring; the platform
 * binding sits beside it in the store, not beside packages/shared. */
function fakeCheckout(root, { native = true } = {}) {
  const store = join(root, 'checkout/node_modules/.pnpm/@napi-rs+keyring@2.1.2/node_modules/@napi-rs');
  put(join(store, 'keyring/package.json'), JSON.stringify({ name: '@napi-rs/keyring', version: '2.1.2', main: 'index.js' }));
  put(join(store, 'keyring/index.js'), 'module.exports = require("@napi-rs/keyring-darwin-arm64");\n');
  put(join(store, 'keyring/node_modules/nested/package.json'), '{}');
  put(join(store, 'keyring-darwin-arm64/package.json'), JSON.stringify({
    name: '@napi-rs/keyring-darwin-arm64', version: '2.1.2', main: 'keyring.darwin-arm64.node',
  }));
  if (native) put(join(store, 'keyring-darwin-arm64/keyring.darwin-arm64.node'), 'native');
  put(join(root, 'checkout/packages/shared/package.json'), '{"name":"@zcode/shared"}');
  // pnpm links the direct dependency only.
  mkdirSync(join(root, 'checkout/packages/shared/node_modules/@napi-rs'), { recursive: true });
  return { checkout: join(root, 'checkout'), store };
}

test('ZCode Runtime staging ships the darwin-arm64 key-store binding next to zcode.cjs', async (t) => {
  const root = mkdtempSync(join(tmpdir(), 'zcode-keyring-'));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const { checkout, store } = fakeCheckout(root);
  const { symlinkSync } = await import('node:fs');
  symlinkSync(join(store, 'keyring'), join(checkout, 'packages/shared/node_modules/@napi-rs/keyring'));
  const agent = join(root, 'runtime/zcode/agent');
  put(join(agent, 'zcode.cjs'), '');

  assert.deepEqual(ZCODE_KEYRING_PACKAGES, ['@napi-rs/keyring', '@napi-rs/keyring-darwin-arm64']);
  await stageZcodeCredentialKeyring(checkout, agent);
  assert.equal(readFileSync(join(agent, 'node_modules/@napi-rs/keyring-darwin-arm64/keyring.darwin-arm64.node'), 'utf8'), 'native');
  assert.ok(existsSync(join(agent, 'node_modules/@napi-rs/keyring/index.js')));
  assert.equal(existsSync(join(agent, 'node_modules/@napi-rs/keyring/node_modules')), false,
    'nested dependency trees are not copied');
  // A tree that already resolves the binding is left untouched.
  await stageZcodeCredentialKeyring(checkout, agent);
});

test('ZCode Runtime staging fails closed when the native binding is missing', async (t) => {
  const root = mkdtempSync(join(tmpdir(), 'zcode-keyring-missing-'));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const { checkout, store } = fakeCheckout(root, { native: false });
  const { symlinkSync } = await import('node:fs');
  symlinkSync(join(store, 'keyring'), join(checkout, 'packages/shared/node_modules/@napi-rs/keyring'));
  const agent = join(root, 'runtime/zcode/agent');
  put(join(agent, 'zcode.cjs'), '');
  await assert.rejects(stageZcodeCredentialKeyring(checkout, agent), /ENOENT/);
});

test('ZCode build environment strips leaked parent npm/pnpm config while preserving tool paths', () => {
  const env = zcodeBuildEnv({
    PATH: '/usr/bin:/bin',
    HOME: '/tmp/home',
    PNPM_HOME: '/tmp/pnpm-home',
    HTTPS_PROXY: 'http://127.0.0.1:6152',
    npm_config_engine_strict: 'true',
    NPM_CONFIG_AUTO_INSTALL_PEERS: 'true',
    npm_config_frozen_lockfile: '',
    pnpm_config_verify_deps_before_run: 'false',
    npm_lifecycle_event: 'qualify',
    npm_package_name: 'gian-proxies',
    npm_package_json: '/work/Gian-Proxies/package.json',
    npm_command: 'run-script',
    npm_execpath: '/opt/pnpm/pnpm.cjs',
    npm_node_execpath: '/opt/node/bin/node',
    PNPM_SCRIPT_SRC_DIR: '/work/Gian-Proxies',
    PNPM_PACKAGE_NAME: 'gian-proxies',
  });
  assert.deepEqual(env, {
    PATH: '/usr/bin:/bin',
    HOME: '/tmp/home',
    PNPM_HOME: '/tmp/pnpm-home',
    HTTPS_PROXY: 'http://127.0.0.1:6152',
    ELECTRON_SKIP_BINARY_DOWNLOAD: '1',
    CI: 'true',
  });
});

test('ZCode command failure formatter surfaces sanitized tail stdout and stderr', () => {
  const secretToken = ['ghp', 'FixtureSecretToken123456'].join('_');
  const error = formatZcodeCommandFailure('pnpm', ['install', '--frozen-lockfile'], {
    code: 1,
    signal: null,
    stdout: `\x1b[31mERR_PNPM_UNSUPPORTED_ENGINE\x1b[0m\nExpected version: 24.14.0\nGot: v24.24.0\ntoken=${secretToken}`,
    stderr: `Authorization: Bearer super-secret-value\nhttps://user:pass@registry.example.invalid/pkg.tgz\nfetch failed`,
  });
  assert.match(error.message, /ZCode build command failed: pnpm install --frozen-lockfile \(code 1, signal none;/);
  assert.match(error.message, /stdout: ERR_PNPM_UNSUPPORTED_ENGINE \| Expected version: 24\.14\.0 \| Got: v24\.24\.0/);
  assert.match(error.message, /stderr:.*https:\/\/\[redacted\]@registry\.example\.invalid\/pkg\.tgz \| fetch failed/);
  assert.doesNotMatch(error.message, /FixtureSecretToken123456/);
  assert.doesNotMatch(error.message, /super-secret-value/);
  assert.doesNotMatch(error.message, /user:pass/);
  assert.equal(sanitizeZcodeCommandOutput('x'.repeat(2000), 120).length, 120);
});
