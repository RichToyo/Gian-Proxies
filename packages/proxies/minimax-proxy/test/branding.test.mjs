import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { readFileSync } from 'node:fs';
import test from 'node:test';

const read = path => readFileSync(new URL(path, import.meta.url));

test('MiniMax package and catalog use matching, distinct light and dark artwork', () => {
  const manifest = JSON.parse(read('../manifest.json'));
  const catalog = '../../../../catalog/official-source/plugins/io.minimax.code/';
  assert.deepEqual(JSON.parse(read(catalog + 'sidecar.json')), manifest);
  const entry = JSON.parse(read(catalog + 'entry.json'));
  const { light, dark } = manifest.branding.logo;
  assert.notEqual(light.sha256, dark.sha256);
  for (const [asset, source] of [[light, entry.branding.logoLight], [dark, entry.branding.logoDark]]) {
    const bytes = read('../' + asset.path);
    assert.deepEqual(bytes, read(catalog + source.path));
    assert.equal(createHash('sha256').update(bytes).digest('hex'), asset.sha256);
  }
});
