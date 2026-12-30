import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';
import test from 'node:test';

import { satisfies } from 'semver';

const here = dirname(fileURLToPath(import.meta.url));
// Compiled tests run from dist/test: package.json is two levels up, the
// repository root five.
const pkgRoot = join(here, '..', '..');
const repoRoot = join(here, '..', '..', '..', '..', '..');

// Do not mask an incompatible release lock or a stale Proxy manifest.
test('bridge peer range admits the pinned DSH runtime and only preset-compatible Runtimes', () => {
  const bridgePkg = JSON.parse(readFileSync(join(pkgRoot, 'package.json'), 'utf8'));
  const range = bridgePkg.peerDependencies['@deepseek-ai/dsh'];
  assert.equal(typeof range, 'string');

  const runtimePkg = JSON.parse(readFileSync(
    join(repoRoot, 'runtimes', 'deepseek-harness', 'package.json'), 'utf8'));
  const pinned = runtimePkg.dependencies['@deepseek-ai/dsh'];
  const lock = JSON.parse(readFileSync(
    join(repoRoot, 'runtimes', 'deepseek-harness', 'package-lock.json'), 'utf8'));
  const locked = lock.packages['node_modules/@deepseek-ai/dsh']?.version;
  assert.equal(locked, pinned, 'lock must resolve the exact pinned version');

  const manifest = JSON.parse(readFileSync(
    join(repoRoot, 'packages', 'proxies', 'dsh-proxy', 'manifest.json'), 'utf8'));
  assert.deepEqual(manifest.runtime.verifiedVersions, [pinned],
    'the Proxy manifest must verify exactly the pinned runtime');

  assert.equal(satisfies(pinned, range, { includePrerelease: false }), true,
    `${pinned} must satisfy the bridge peer range ${range}`);
});

test('only the qualified Office Kit and PTC registry runtime is admitted', () => {
  const bridgePkg = JSON.parse(readFileSync(join(pkgRoot, 'package.json'), 'utf8'));
  const range = bridgePkg.peerDependencies['@deepseek-ai/dsh'];
  assert.equal(range, '0.3.0-rc.5');
  assert.equal(satisfies('0.3.0-rc.5', range), true);
  assert.equal(satisfies('0.4.0-rc.1', range), false, 'missing workflow-ptc and tool-workflow');
  assert.equal(satisfies('0.3.0-rc.4', range), false, 'requires Bridge 0.1.15');
  assert.equal(satisfies('0.3.0-rc.3', range), false, 'previous preset baseline');
  assert.equal(satisfies('0.2.2-rc.5', range), false, 'requires Bridge 0.1.13');
  assert.equal(satisfies('0.2.2-rc.3', range), false, 'missing tool-registry-ptc');
  assert.equal(satisfies('0.2.2-rc.4', range), false, 'an unqualified prerelease must not be admitted');
  assert.equal(satisfies('0.2.1-rc.2', range), false, 'Runtimes without the preset packages must be refused');
  assert.equal(satisfies('0.2.0-rc.2', range), false, 'Runtimes without the preset packages must be refused');
  assert.equal(satisfies('0.2.1-alpha.5', range), false,
    'the alpha channel must not be silently admitted');
  assert.equal(satisfies('0.3.0', range), false,
    'unqualified stable releases must stay outside the admitted range');
});
