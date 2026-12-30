import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test from 'node:test';

const read = path => JSON.parse(readFileSync(new URL(path, import.meta.url), 'utf8'));

test('Pi registers the session-scoped RPC binary and pinned runtime in both catalogs', () => {
  const pkg = read('../package.json');
  const manifest = read('../manifest.json');
  const catalog = '../../../../catalog/official-source/plugins/works.earendil.pi/';
  assert.deepEqual(read(catalog + 'sidecar.json'), manifest);
  assert.equal(read(catalog + 'entry.json').channels.stable.pluginVersion, pkg.version);
  assert.equal(manifest.id, 'works.earendil.pi');
  assert.equal(manifest.entry, 'pi-proxy');
  assert.equal(manifest.process.scope, 'session');
  assert.equal(manifest.runtime.id, pkg.gianProxy.releaseId);
  assert.deepEqual(manifest.runtime.verifiedVersions, ['1.12.0']);
  assert.equal(pkg.gianProxy.realAcceptance.binaryEnv, 'PI_BIN');
});
