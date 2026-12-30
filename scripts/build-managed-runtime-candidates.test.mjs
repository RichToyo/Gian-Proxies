import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { existsSync, readFileSync } from 'node:fs';
import { mkdtemp, readFile, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test from 'node:test';

import { proxyReleaseMetadata } from './proxy-release-metadata.mjs';
import {
  ZCODE_RUNTIME_ASSET_NAME,
  upstreamRuntimeCandidates,
  validateRuntimeCandidateDefinitions,
  selectRuntimeProviders,
} from './build-managed-runtime-candidates.mjs';
import { assertZcodeSourceBinding, validateZcodeRuntimeSource, zcodeRuntimeSource } from './zcode-runtime-source.mjs';
import { verifyZcodeRuntimeProtocol } from './verify-zcode-runtime-protocol.mjs';
import { applyZcodeIntegrationEdits, integrateZcodeEntrypoint } from './zcode-runtime-integration.mjs';

test('managed Runtime candidates pin exact official Pi, Claude, Codex, Kimi, and Grok assets', () => {
  assert.equal(validateRuntimeCandidateDefinitions(), true);
  assert.deepEqual(Object.keys(upstreamRuntimeCandidates), ['pi', 'claude', 'codex', 'kimi', 'grok']);
  assert.equal(upstreamRuntimeCandidates.pi.url, 'https://github.com/earendil-works/pi/releases/download/v1.12.0/pi-darwin-arm64.tar.gz');
  assert.equal(upstreamRuntimeCandidates.pi.entryRelativePath, 'pi/pi');
  assert.equal(upstreamRuntimeCandidates.pi.format, 'tar.gz');
  assert.equal(upstreamRuntimeCandidates.pi.publish, true);
  assert.match(upstreamRuntimeCandidates.pi.repacked.sha256, /^[a-f0-9]{64}$/);
  assert.notEqual(upstreamRuntimeCandidates.pi.repacked.sha256, upstreamRuntimeCandidates.pi.sha256);
  assert.equal(upstreamRuntimeCandidates.claude.format, 'raw');
  assert.equal(upstreamRuntimeCandidates.claude.publish, true);
  assert.match(upstreamRuntimeCandidates.claude.url, /^https:\/\/downloads\.claude\.ai\//);
  assert.equal(upstreamRuntimeCandidates.codex.format, 'tar.gz');
  assert.match(upstreamRuntimeCandidates.codex.url, /^https:\/\/github\.com\/openai\/codex\/releases\/download\//);
  assert.equal(upstreamRuntimeCandidates.kimi.format, 'tar.gz');
  assert.equal(upstreamRuntimeCandidates.kimi.entryRelativePath, 'kimi');
  assert.equal(upstreamRuntimeCandidates.kimi.publish, true);
  assert.equal(upstreamRuntimeCandidates.grok.format, 'raw');
  assert.equal(upstreamRuntimeCandidates.grok.entryRelativePath, 'bin/grok');
  assert.equal(upstreamRuntimeCandidates.grok.version, '1.0.122');
  assert.equal(upstreamRuntimeCandidates.grok.publish, true);
  assert.match(upstreamRuntimeCandidates.grok.url, /^https:\/\/x\.ai\/cli\/grok-1\.0\.122-macos-aarch64$/);
  const { kimi } = upstreamRuntimeCandidates;
  assert.equal(kimi.url,
    `https://github.com/MoonshotAI/kimi-code/releases/download/%40moonshot-ai/kimi-code%40${kimi.version}/kimi-code-darwin-arm64.tar.gz`);
});

test('Dev pins raw upstream bytes or the published strict USTAR product, never the source tarball', () => {
  const root = new URL('../', import.meta.url);
  const sourceCoordinates = new URL('packages/host/src/runtime/dev-runtime-coordinates.json', root);
  const coordinates = JSON.parse(readFileSync(existsSync(sourceCoordinates) ? sourceCoordinates
    : new URL('support/runtime-extractor/dev-runtime-coordinates.json', root), 'utf8'));
  for (const [id, candidate] of Object.entries(upstreamRuntimeCandidates)) {
    const directory = id === 'claude' ? 'cc-proxy' : `${id}-proxy`;
    const manifest = JSON.parse(readFileSync(new URL(`packages/proxies/${directory}/manifest.json`, root), 'utf8'));
    const coordinate = coordinates.find(item => item.pluginId === manifest.id);
    if (id === 'pi') {
      assert.equal(manifest.id, 'works.earendil.pi');
      assert.deepEqual(manifest.runtime.verifiedVersions, [candidate.version]);
      assert.equal(coordinate, undefined, 'No Dev distribution before publication');
      continue;
    }
    assert.ok(coordinate, id);
    assert.equal(manifest.id, id);
    assert.deepEqual(manifest.runtime.verifiedVersions, [candidate.version], id);
    assert.equal(coordinate.runtimeId, manifest.runtime.id, id);
    assert.equal(coordinate.version, candidate.version, id);
    assert.equal(coordinate.format, candidate.format, id);
    assert.equal(coordinate.entryRelativePath, candidate.entryRelativePath, id);
    const { url, sha256, size } = candidate;
    if (candidate.format === 'raw') {
      assert.deepEqual(coordinate.asset, { url, sha256, size }, id);
    } else {
      assert.equal(candidate.publish, true);
      assert.equal(coordinate.asset.url,
        `https://github.com/RichToyo/Gian-Proxies/releases/download/${proxyReleaseMetadata(id).tag}/${id}-${candidate.version}-darwin-arm64.tar.gz`);
      assert.match(coordinate.asset.sha256, /^[a-f0-9]{64}$/);
      assert.notEqual(coordinate.asset.sha256, sha256);
      assert.ok(coordinate.asset.size > 0);
    }
  }
});

test('DeepSeek Harness Runtime has a complete exact npm lock', async () => {
  const lock = JSON.parse(await readFile(
    new URL('../runtimes/deepseek-harness/package-lock.json', import.meta.url),
    'utf8',
  ));
  assert.equal(lock.lockfileVersion, 3);
  assert.equal(lock.packages[''].dependencies['@deepseek-ai/dsh'], '0.3.0-rc.5');
  for (const name of ['dsh', 'dsh-mcp-client', 'dsh-office-kit', 'dsh-tool-document', 'dsh-tool-registry-ptc']) {
    assert.equal(lock.packages[`node_modules/@deepseek-ai/${name}`].version, '0.3.0-rc.5', name);
  }
  assert.equal(lock.packages['node_modules/@modelcontextprotocol/client'].version, '2.3.1');
  assert.equal(lock.packages['node_modules/fflate'].version, '0.8.3');
  const { overrides } = JSON.parse(await readFile(new URL('../runtimes/deepseek-harness/package.json', import.meta.url), 'utf8'));
  for (const [name, version] of Object.entries(overrides)) {
    assert.equal(lock.packages[`node_modules/${name}`].version, version, name);
  }
  for (const [path, candidate] of Object.entries(lock.packages)) {
    if (!path || candidate.link) continue;
    assert.match(candidate.resolved, /^https:\/\/registry\.npmjs\.org\//, path);
    assert.match(candidate.integrity, /^sha512-/, path);
  }
});

test('MiniMax ships the official direct CLI with its locked native SQLite dependency', async () => {
  const lock = JSON.parse(await readFile(new URL('../runtimes/minimax-code/package-lock.json', import.meta.url)));
  assert.deepEqual(lock.packages[''].dependencies, { '@minimax-ai/code': '0.9.4' });
  assert.equal(lock.packages['node_modules/@minimax-ai/code'].version, '0.9.4');
  assert.equal(lock.packages['node_modules/better-sqlite3'].version, '12.11.1');
  assert.ok(Object.values(lock.packages).slice(1).every(pkg => pkg.integrity?.startsWith('sha512-')));
  const metadata = proxyReleaseMetadata('minimax');
  assert.equal(metadata.pluginId, 'io.minimax.code');
  assert.equal(metadata.processScope, 'session');
  assert.deepEqual(metadata.runtime.verifiedVersions, ['0.9.4']);
});

test('ZCode source lock binds CLI, immutable Git revision, toolchain and dependencies', () => {
  assert.equal(ZCODE_RUNTIME_ASSET_NAME, 'zcode.tar.gz');
  assert.ok(ZCODE_RUNTIME_ASSET_NAME.length <= 16, 'GitHub CDN redirect must fit existing Host URL bounds');
  assert.equal(validateZcodeRuntimeSource(), zcodeRuntimeSource);
  for (const commit of ['main', 'v3.14.3', '328c1a0']) {
    assert.throws(() => validateZcodeRuntimeSource({ ...zcodeRuntimeSource, commit }), /source lock/);
  }
  const candidate = {
    version: zcodeRuntimeSource.cliVersion, source: zcodeRuntimeSource,
    format: 'tar.gz', entryRelativePath: zcodeRuntimeSource.entryRelativePath,
  };
  assert.doesNotThrow(() => assertZcodeSourceBinding(candidate));
  for (const key of ['commit', 'lockfileSha256', 'nodeVersion', 'pnpmVersion']) {
    assert.throws(() => assertZcodeSourceBinding({ ...candidate,
      source: { ...zcodeRuntimeSource, [key]: 'changed' },
    }), /pinned Git source/);
  }
  assert.throws(() => assertZcodeSourceBinding({ ...candidate, source: undefined }), /pinned Git source/);
  assert.throws(() => assertZcodeSourceBinding({ ...candidate, format: 'raw' }), /pinned Git source/);
});

test('macOS Runtime qualification keeps the ZCode socket path inside sun_path', () => {
  const source = readFileSync(new URL('./verify-managed-runtime-candidates.mjs', import.meta.url), 'utf8');
  assert.match(source, /process\.platform === 'darwin' \? '\/tmp' : tmpdir\(\)/);
  assert.match(source, /'grv-'/);
});

test('ZCode qualification reports a redacted stderr tail when the probe exits early', async (t) => {
  const root = await mkdtemp(join(tmpdir(), 'zcode-protocol-exit-'));
  t.after(() => rm(root, { recursive: true, force: true }));
  const entry = join(root, 'zcode.cjs');
  await writeFile(entry, "console.error('startup failed token=super-secret');\nprocess.exit(7);\n");
  await assert.rejects(
    verifyZcodeRuntimeProtocol(entry, root, root),
    /code 7, signal none; stderr: startup failed \[redacted\]/,
  );
});

test('ZCode startup diagnostics mask the value after the authorization scheme', async (t) => {
  const root = await mkdtemp(join(tmpdir(), 'zcode-protocol-auth-'));
  t.after(() => rm(root, { recursive: true, force: true }));
  const entry = join(root, 'zcode.cjs');
  await writeFile(entry, "console.error('startup failed Authorization: Bearer fixture-only');\nprocess.exit(7);\n");
  await assert.rejects(verifyZcodeRuntimeProtocol(entry, root, root), error => {
    assert.match(error.message, /code 7, signal none; stderr: startup failed \[redacted\]/);
    assert.doesNotMatch(error.message, /fixture-only/);
    return true;
  });
});

test('ZCode qualification rejects an upstream catalog method removal despite a valid version', async (t) => {
  const root = await mkdtemp(join(tmpdir(), 'zcode-protocol-check-'));
  t.after(() => rm(root, { recursive: true, force: true }));
  const entry = join(root, 'zcode.cjs');
  const fixture = (reply, history = { result: { sessions: [] } }) => `
    const readline = require('node:readline');
    if (process.argv.includes('--version')) { console.log('${zcodeRuntimeSource.cliVersion}'); process.exit(0); }
    const input = readline.createInterface({ input: process.stdin });
    input.on('line', line => {
      const request = JSON.parse(line);
      if (request.method === 'workspace/readState') process.exit(2);
      const answer = request.method === 'workspace/readPresentation'
        ? { result: { mode: 'build', slashCommands: [] } }
        : request.method === 'session/list' ? ${JSON.stringify(history)} : ${JSON.stringify(reply)};
      console.log(JSON.stringify({ id: request.id, ...answer }));
    });
  `;
  await writeFile(entry, fixture({ result: { schemaVersion: 1, models: [] } }));
  await verifyZcodeRuntimeProtocol(entry, root, root);
  await writeFile(entry, fixture({ error: { code: -32601, message: 'Method not found' } }));
  await assert.rejects(verifyZcodeRuntimeProtocol(entry, root, root), /gian\/modelCatalog contract/);
  await writeFile(entry, fixture({ result: { schemaVersion: 99, models: [] } }));
  await assert.rejects(verifyZcodeRuntimeProtocol(entry, root, root), /incompatible schema/);
  await writeFile(entry, fixture({ result: { schemaVersion: 1, models: [] } }, { result: {} }));
  await assert.rejects(verifyZcodeRuntimeProtocol(entry, root, root), /native history list.*incompatible schema/);
});

test('the Runtime integration is anchored to reviewed source and owns standalone authentication', () => {
  const snippet = [
    'create: () => startProcessProviderRegistryRuntime(runtimeEnv),',
    '          env: {\n            ...telemetryEnv,',
    '    const mcpCredentialStore = createSharedZCodeCredentialStore({\n      env: options.env,\n'
      + '      cipher: credentialCipherBridge.cipher,\n    });',
    '      handleMessage: (message) => server.handleMessage(message),',
  ].join('\n');
  assert.throws(() => integrateZcodeEntrypoint(snippet), /reviewed integration source/);
  const integrated = applyZcodeIntegrationEdits(snippet);
  assert.match(integrated, /startProcessProviderRegistryRuntime\(prepareGianProviderRuntimeEnv\(runtimeEnv\), createGianStandaloneRuntimeOptions\(runtimeEnv\)\)/);
  assert.match(integrated, /providerRuntimeHeadersPort: activeProviderRegistryRuntime.providerRuntimeHeadersPort/);
  assert.match(integrated, /serializeModelCatalog\(modelSelectionFacade.getView\(preferred\)\)/);
  assert.match(integrated, /return server.handleMessage\(message\)/, 'all native session/reverse traffic keeps the upstream handler');
  // The MCP OAuth store uses the standalone in-process cipher, never the
  // Desktop-only client round trip.
  assert.doesNotMatch(integrated, /cipher: credentialCipherBridge\.cipher/);
  assert.match(integrated, /createSharedZCodeCredentialStore\(\{\n      env: options\.env,\n      \/\/ Gian: standalone/);
  // Catalog failures keep one bounded, masked reason instead of a fixed text.
  assert.match(integrated, /"ZCode model catalog is unavailable: " \+ reason/);
  assert.throws(() => applyZcodeIntegrationEdits(snippet + '\n' + snippet), /ambiguous/);
  for (const missing of [0, 1, 2, 3]) {
    const parts = snippet.split('\n');
    assert.throws(() => applyZcodeIntegrationEdits(parts.filter((_, index) => index !== [0, 1, 5, 7][missing]).join('\n')),
      /missing or ambiguous/);
  }
});


test('the English ZCode fixture preserves overlay routing without replacing the upstream source pin', () => {
  const directory = new URL('../packages/proxies/zcode-proxy/test/fixtures/upstream/', import.meta.url);
  const provenance = JSON.parse(readFileSync(new URL('fixture-provenance.json', directory), 'utf8'));
  const fixture = readFileSync(new URL('zcode-protocol-entrypoint.ts.txt', directory), 'utf8');
  const digest = bytes => createHash('sha256').update(bytes).digest('hex');
  assert.equal(provenance.schema, 1);
  assert.equal(provenance.upstream.repository, zcodeRuntimeSource.repository);
  assert.ok([provenance.upstream.commit, ...provenance.compatibleRuntimeCommits].includes(zcodeRuntimeSource.commit));
  assert.equal(provenance.upstream.entrypointSha256, zcodeRuntimeSource.protocolEntrypointSha256);
  assert.equal(digest(fixture), provenance.englishFixture.entrypointSha256);
  assert.notEqual(digest(fixture), provenance.upstream.entrypointSha256);
  assert.equal(digest(readFileSync(new URL('NOTICE.md', directory))), provenance.englishFixture.noticeSha256);
  assert.equal(digest(readFileSync(new URL('LICENSE', directory))), provenance.upstream.licenseSha256);
  assert.equal(provenance.englishFixture.licenseSha256, provenance.upstream.licenseSha256);
  assert.doesNotMatch(fixture, /\p{Script=Han}/u);
  assert.throws(() => integrateZcodeEntrypoint(fixture), /reviewed integration source/);
  const integrated = applyZcodeIntegrationEdits(fixture);
  assert.match(integrated, /startProcessProviderRegistryRuntime\(prepareGianProviderRuntimeEnv\(runtimeEnv\), createGianStandaloneRuntimeOptions\(runtimeEnv\)\)/);
  assert.match(integrated, /providerRuntimeHeadersPort: activeProviderRegistryRuntime.providerRuntimeHeadersPort/);
  assert.match(integrated, /serializeModelCatalog\(modelSelectionFacade.getView\(preferred\)\)/);
  assert.match(integrated, /resolveProcessProviderEndpointRoutingPort/);
  assert.match(integrated, /elicitationServer = server;/);
  assert.match(integrated, /return server.handleMessage\(message\)/);
  assert.doesNotMatch(integrated, /cipher: credentialCipherBridge\.cipher/);
  assert.match(integrated, /mcpOAuth: \{ credentialStore: mcpCredentialStore \}/);
});

test('explicit Runtime selection excludes unrelated builds and rejects ambiguous providers', () => {
  assert.deepEqual(selectRuntimeProviders(['kimi', 'grok']), ['kimi', 'grok']);
  assert.deepEqual(selectRuntimeProviders(['antigravity']), ['antigravity']);
  for (const selection of [[], ['kimi', 'kimi'], ['unknown'], [undefined]]) {
    assert.throws(() => selectRuntimeProviders(selection), /provider selection/);
  }
  assert.deepEqual(selectRuntimeProviders(), ['pi', 'claude', 'codex', 'kimi', 'grok', 'dsh', 'zcode', 'antigravity', 'minimax']);
});
