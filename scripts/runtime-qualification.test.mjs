import assert from 'node:assert/strict';
import { existsSync, readFileSync } from 'node:fs';
import test from 'node:test';
import { selectReleaseDefinitions } from './catalog-docs-policy.mjs';

const standalone = existsSync(new URL('./build-managed-runtime-candidates.mjs', import.meta.url));
const builderUrl = new URL(standalone ? './build-managed-runtime-candidates.mjs' : '../../../scripts/build-managed-runtime-candidates.mjs', import.meta.url);
const { withPublishedRuntimeAsset, selectRuntimeProviders } = await import(builderUrl.href);
const { proxyDefinitions } = await import(new URL('./build-proxy-artifacts.mjs', builderUrl).href);

test('the real standalone verifier imports without Host and retains the package-owned probe', async () => {
  const verifierUrl = new URL('./verify-managed-runtime-candidates.mjs', builderUrl);
  const verifier = await import(verifierUrl.href);
  assert.equal(typeof verifier.verifyProxyRuntimeCandidate, 'function');
  assert.doesNotMatch(readFileSync(verifierUrl, 'utf8'), /\bdev-runtime-(?:provision|coordinates)\.[cm]?js(?=['"`?#])/);
  if (standalone) {
    assert.equal(existsSync(new URL('../packages/host', builderUrl)), false);
    assert.doesNotMatch(readFileSync(verifierUrl, 'utf8'), /packages\/host\//);
  }
  assert.ok(existsSync(new URL('./build-antigravity-runtime.mjs', builderUrl)));
});

test('the 0.8.1 Proxy selection upgrades all six entries from signed RichToyo Catalog 94', () => {
  const selection = JSON.parse(readFileSync(new URL('../release-selection.json', import.meta.url), 'utf8'));
  const cliVersions = {
    antigravity: '1.6.4',
    claude: '2.1.358',
    codex: '0.180.0',
    dsh: '0.3.0-rc.4',
    grok: '1.0.116',
    kimi: '2.11.0',
  };
  const providers = Object.keys(cliVersions);
  assert.deepEqual(selection, {
    schema: 1, providers,
    baseCatalogRepository: 'RichToyo/Gian-Proxies', baseCatalogTag: 'catalog-v1.94.0',
  });
  const selected = selectReleaseDefinitions(proxyDefinitions, selection);
  assert.deepEqual(selected.map(item => item.id), providers);
  assert.deepEqual(selectRuntimeProviders(providers), providers);
  for (const item of selected) {
    assert.equal(item.pluginVersion, '0.8.1', item.id);
    assert.deepEqual(item.runtime.verifiedCliVersions, [cliVersions[item.id]], item.id);
  }
});

test('no selected Proxy reuses a withdrawn version', () => {
  const selection = JSON.parse(readFileSync(new URL('../release-selection.json', import.meta.url), 'utf8'));
  const docs = new URL(standalone ? '../catalog/proxy-information/' : '../../../catalog/proxy-information/', import.meta.url);
  for (const item of selectReleaseDefinitions(proxyDefinitions, selection)) {
    const history = JSON.parse(readFileSync(new URL(`${item.manifest.id}/changelog.json`, docs), 'utf8'));
    assert.ok(!history.withdrawnVersions.some(entry => entry.version === item.pluginVersion),
      `${item.id} ${item.pluginVersion} is a withdrawn version and must never be published again`);
  }
});

test('Runtime publication derives its URL and preserves actual candidate digest/size, not invented evidence', () => {
  // Synthetic candidate only; no Runtime, archive, certificate or release is produced.
  const candidate = { provider: 'antigravity', version: '1.6.4', asset: {
    name: 'runtime-fixture.tar.gz', path: '/fixture/runtime.tar.gz', size: 123, sha256: 'a'.repeat(64), publish: false,
  } };
  const result = withPublishedRuntimeAsset(candidate);
  const repository = standalone ? 'RichToyo/Gian-Proxies' : 'RichToyo/Gian';
  assert.equal(result.asset.url, `https://github.com/${repository}/releases/download/proxy-antigravity-v0.8.1/runtime-fixture.tar.gz`);
  assert.equal(result.asset.publish, true);
  assert.equal(result.asset.sha256, candidate.asset.sha256);
  assert.equal(result.asset.size, candidate.asset.size);
  assert.equal(candidate.asset.publish, false);
  assert.throws(() => withPublishedRuntimeAsset({ ...candidate, version: '1.3.0' }), /identity is invalid/);
});

test('hosted qualification and Catalog workflows execute the new regression surfaces without removing existing ones', () => {
  const product = readFileSync(new URL('./release-product.mjs', import.meta.url), 'utf8');
  const workflow = readFileSync(new URL('../.github/workflows/catalog.yml', import.meta.url), 'utf8');
  const qualifyWorkflow = readFileSync(new URL('../.github/workflows/qualify.yml', import.meta.url), 'utf8');
  assert.match(qualifyWorkflow, /pnpm audit --prod --audit-level=high/);
  assert.match(qualifyWorkflow, /actions\/setup-go@v6/);
  assert.match(qualifyWorkflow, /go-version:\s*1\.26\.4/);
  assert.match(qualifyWorkflow, /cache-dependency-path:\s*packages\/proxies-go\/go\.mod/);
  assert.match(qualifyWorkflow, /go vet \.\/\.\.\./);
  assert.match(qualifyWorkflow, /go test -count=1 \.\/\.\.\./);
  for (const name of ['scripts/build-managed-runtime-candidates.test.mjs', 'scripts/proxy-release-metadata.test.mjs',
    'scripts/catalog-docs-policy.test.mjs', 'scripts/runtime-qualification.test.mjs']) assert.ok(product.includes(name));
  for (const name of ['scripts/catalog-docs-policy.test.mjs', 'scripts/runtime-qualification.test.mjs']) {
    assert.ok(workflow.includes(name));
  }
  assert.ok(product.includes('expectedProxyManifest('));
  assert.ok(product.includes('assertPackagedProxySelfTest(temporary, expectedManifest)'));
  assert.ok(!product.includes("assertProxySelfTest(join(temporary, 'proxy.mjs')"));
  assert.ok(product.includes('assertQualifiedRuntime(record, definition, certificate)'));
  assert.ok(product.includes('if (proof) assertSelectedCatalogPlan(previous, sequence, proof)'));
  assert.ok(product.includes('compileSlimCatalog('));
  assert.ok(product.includes("publishRelease(tag, ['catalog.json', 'catalog.sig']"));
  assert.ok(!product.includes('projectInformation('));
  // Full release lists outgrew the gh output buffer; read only the fields the sequence check uses.
  assert.ok(!product.includes("'--slurp'"));
  assert.ok(product.includes("'--jq', '.[] | {tag_name, draft, prerelease}'"));
});
