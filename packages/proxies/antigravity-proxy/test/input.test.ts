import assert from 'node:assert/strict';
import { mkdtemp, rm, truncate, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { test } from 'node:test';
import { pathToFileURL } from 'node:url';

import { AntigravityProxyError } from '../src/core/errors.js';
import { MAX_IMAGE_BYTES, normalizeInputItems, parseInputItems, toPromptBlocks } from '../src/core/input.js';

function throwsCode(run: () => unknown, domainCode: 'CAPABILITY_NOT_SUPPORTED' | 'CONFIG_VALUE_INVALID'): void {
  assert.throws(run, (error: unknown) => {
    assert.ok(error instanceof AntigravityProxyError);
    assert.equal(error.domainCode, domainCode);
    assert.equal(error.retryable, false);
    return true;
  });
}

test('normalizeInputItems keeps text blocks and is stable on a second pass', () => {
  const raw = [
    { type: 'text', text: 'one' },
    { type: 'text', text: '  two  ' },
  ];
  const once = normalizeInputItems(raw);
  assert.deepEqual(once, [
    { type: 'text', text: 'one' },
    { type: 'text', text: '  two  ' },
  ]);
  assert.deepEqual(normalizeInputItems(once), once);
});

test('normalizeInputItems rejects empty, non-array, and blank text', () => {
  for (const raw of [undefined, null, 'hello', { type: 'text', text: 'hi' }, []]) {
    throwsCode(() => normalizeInputItems(raw), 'CONFIG_VALUE_INVALID');
  }
  throwsCode(() => normalizeInputItems([null]), 'CONFIG_VALUE_INVALID');
  throwsCode(() => normalizeInputItems(['hello']), 'CONFIG_VALUE_INVALID');
  throwsCode(() => normalizeInputItems([{ type: 'text' }]), 'CONFIG_VALUE_INVALID');
  throwsCode(() => normalizeInputItems([{ type: 'text', text: '' }]), 'CONFIG_VALUE_INVALID');
  throwsCode(() => normalizeInputItems([{ type: 'text', text: '   ' }]), 'CONFIG_VALUE_INVALID');
  throwsCode(() => normalizeInputItems([{ type: 'text', text: 1 }]), 'CONFIG_VALUE_INVALID');
});

test('normalizeInputItems rejects non-text and mixed attachments instead of dropping them', () => {
  const rejected = [
    [{ type: 'audio', data: 'aaaa', mimeType: 'audio/wav' }],
    [{ type: 'resource', resource: { uri: 'file:///tmp/a', text: 'body' } }],
    [{ type: 'localImage', path: '/tmp/a.png' }],
    [{ type: 'localFile', path: '/tmp/a.txt' }],
    [{ type: 'skill', name: 'review' }],
    [{ type: 'text', text: 'keep', path: '/tmp/a.txt' }],
    [{ type: 'text', text: 'keep', uri: 'file:///tmp/a' }],
    [{ type: 'text', text: 'keep', data: 'aaaa' }],
    [{ type: 'text', text: 'keep', mimeType: 'text/plain' }],
    [{ type: 'text', text: 'keep', mime: 'text/plain' }],
    [{ type: 'text', text: 'keep', resource: { text: 'x' } }],
    [{ type: 'text', text: 'keep', source: 'disk' }],
    [{ type: 'text', text: 'keep', size: 4 }],
  ];
  for (const raw of rejected) {
    throwsCode(() => normalizeInputItems(raw), 'CAPABILITY_NOT_SUPPORTED');
  }
});

test('normalizeInputItems keeps inline images and local file links and is stable', () => {
  const blocks = [
    { type: 'text', text: 'look' },
    { type: 'image', data: 'aaaa', mimeType: 'image/png' },
    { type: 'resource_link', uri: 'file:///tmp/a.txt', name: 'a.txt', size: 3 },
  ];
  const once = normalizeInputItems(blocks);
  assert.deepEqual(once, blocks);
  assert.deepEqual(normalizeInputItems(once), once);
  throwsCode(() => normalizeInputItems([{ type: 'image', data: 'aaaa', mimeType: 'text/plain' }]), 'CONFIG_VALUE_INVALID');
  throwsCode(() => normalizeInputItems([{ type: 'resource_link', uri: 'https://example.com/a', name: 'a' }]), 'CONFIG_VALUE_INVALID');
});

test('Gian files become file links and images go inline only when agy accepts them', async (t) => {
  const dir = await mkdtemp(join(tmpdir(), 'agy-input-'));
  t.after(() => rm(dir, { recursive: true, force: true }));
  await writeFile(join(dir, 'notes.md'), 'hello');
  await writeFile(join(dir, 'pic.png'), Buffer.from([1, 2, 3]));
  const raw = [
    { type: 'text', text: 'see attached' },
    { type: 'localFile', path: 'notes.md' },
    { type: 'localImage', path: join(dir, 'pic.png'), name: 'Screenshot' },
  ];
  throwsCode(() => parseInputItems(raw, { image: false }, dir), 'CAPABILITY_NOT_SUPPORTED');
  throwsCode(() => parseInputItems([{ type: 'localFile', path: 'notes.md' }], { image: true }), 'CONFIG_VALUE_INVALID');
  throwsCode(() => parseInputItems([{ type: 'skill', name: 'review', path: '/s' }], { image: true }, dir), 'CAPABILITY_NOT_SUPPORTED');
  throwsCode(() => parseInputItems([{ type: 'localImage', path: join(dir, 'notes.md') }], { image: true }, dir), 'CONFIG_VALUE_INVALID');
  const blocks = await toPromptBlocks(parseInputItems(raw, { image: true }, dir));
  assert.deepEqual(blocks, [
    { type: 'text', text: 'see attached' },
    { type: 'resource_link', uri: pathToFileURL(join(dir, 'notes.md')).href, name: 'notes.md', size: 5 },
    { type: 'image', data: Buffer.from([1, 2, 3]).toString('base64'), mimeType: 'image/png' },
  ]);
  await assert.rejects(toPromptBlocks(parseInputItems([{ type: 'localFile', path: join(dir, 'gone.txt') }], { image: true })),
    (error: unknown) => error instanceof AntigravityProxyError && error.domainCode === 'CONFIG_VALUE_INVALID');
  await writeFile(join(dir, 'big.png'), '');
  await truncate(join(dir, 'big.png'), MAX_IMAGE_BYTES + 1);
  await assert.rejects(toPromptBlocks(parseInputItems([{ type: 'localImage', path: join(dir, 'big.png') }], { image: true })),
    (error: unknown) => error instanceof AntigravityProxyError && /larger than/.test(error.message));
});
