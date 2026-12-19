import { isDeepStrictEqual } from 'node:util';
import { createHash } from 'node:crypto';

const documents = ['overview', 'setup', 'usage', 'troubleshooting'];

/** Matches scripts/build-proxy-artifacts.mjs for darwin-arm64 without sibling
 * imports so this module works both in Gian-Dev and in exported Gian-Proxies. */
export function expectedProxyManifest(definition, { legacyTS = false } = {}) {
  const manifest = structuredClone(definition.manifest);
  if (legacyTS) {
    manifest.entry = 'proxy.mjs';
    return manifest;
  }
  const binaryName = definition.goBinaryName ?? definition.directory;
  if (!binaryName) {
    throw new Error(`${definition.pluginId ?? definition.id ?? 'Proxy'} is missing goBinaryName`);
  }
  manifest.entry = binaryName;
  return manifest;
}

export function assertQualifiedRuntime(record, definition, certificate) {
  if (!definition.runtimeQualification) return;
  // The 0.0.9 Owner waiver reuses these already published ACP bytes, never a new Runtime.
  if (certificate.releaseMode === 'owner-authorized-no-tests' && certificate.status === 'NOT_RUN'
    && certificate.authorization?.scope === 'Antigravity Proxy 0.0.9 without tests'
    && definition.id === 'antigravity' && definition.pluginVersion === '0.0.9'
    && record.provider === 'antigravity' && record.version === '0.0.9'
    && record.publishRuntime === false && record.runtimeAsset === null
    && isDeepStrictEqual(record.runtime, {
      kind: 'native-binary', runtimeId: 'antigravity-acp', version: '1.5.0',
      asset: {
        url: 'https://github.com/RichToyo/Gian-Proxies/releases/download/proxy-antigravity-v0.0.8/gian-runtime-antigravity-1.5.0-darwin-arm64.tar.gz',
        sha256: '7c5e7eeac38488aa4a2f635f448a92365424bbc83ce7ab3407d435556b93f034',
        size: 100235809,
      },
      format: 'tar.gz', entryRelativePath: 'agy_acp_server.par',
    })) return;
  const expectedUrl = `https://github.com/${certificate.repository}/releases/download/${record.tag}/${record.runtimeAsset}`;
  if (record.runtime?.kind !== 'native-binary' || record.runtime.runtimeId !== definition.runtime.id
    || !definition.runtime.verifiedCliVersions.includes(record.runtime.version) || record.publishRuntime !== true
    || !record.runtimeAsset || record.runtime.asset?.url !== expectedUrl
    || !certificate.assets?.some(item => item.name === record.runtimeAsset
      && item.sha256 === record.runtime.asset.sha256 && item.size === record.runtime.asset.size)) {
    throw new Error('Package-owned probe certificate does not bind its published Runtime archive');
  }
}

export function certifiedStable(record, certificate, certificateSha256) {
  const coordinate = name => {
    const artifact = certificate.assets.find(item => item.name === name);
    if (!artifact) throw new Error(`Qualified asset missing: ${name}`);
    return { url: `https://github.com/${certificate.repository}/releases/download/${record.tag}/${name}`, size: artifact.size, sha256: artifact.sha256 };
  };
  return { pluginVersion: record.version, manifest: coordinate(`${record.archive}.manifest.json`),
    artifacts: { 'darwin-arm64': coordinate(record.archive) }, combination: {
      generationId: `${record.provider}-${record.version}-runtime-${record.runtime.version}`,
      certificate: { id: certificate.certificateId, sha256: certificateSha256 }, runtime: record.runtime, companions: [],
    } };
}

export function assertSelectedCatalogPlan(previous, sequence, proof, { removedPluginIds = [] } = {}) {
  assertQualifiedProof(proof);
  const removed = new Set(removedPluginIds);
  const updates = new Map(proof.certificate.proxies.map(record => [record.pluginId,
    { pluginId: record.pluginId, stable: certifiedStable(record, proof.certificate, proof.certificateSha256) }]));
  const next = { sourceId: previous.sourceId, sequence,
    plugins: [...previous.plugins.filter(plugin => !removed.has(plugin.pluginId)).map(plugin => updates.get(plugin.pluginId) ?? plugin),
      ...[...updates.values()].filter(plugin => !previous.plugins.some(old => old.pluginId === plugin.pluginId))] };
  assertSelectedCatalogExecutables(previous, next, [...updates.keys()], proof, { removedPluginIds });
}

function assertQualifiedProof(proof) {
  if (!(proof?.certificateBytes instanceof Uint8Array)
    || createHash('sha256').update(proof.certificateBytes).digest('hex') !== proof.certificateSha256
    || !isDeepStrictEqual(JSON.parse(Buffer.from(proof.certificateBytes).toString('utf8')), proof.certificate)) {
    throw new Error('New Proxy requires matching qualified certificate bytes');
  }
}

/** Input bytes have already passed the pinned-key bundle/localization verifier. */
export function retainedCatalogContent(previous, files, selectedIds, localized, { removedPluginIds = [] } = {}) {
  const excluded = new Set([...selectedIds, ...removedPluginIds]);
  const read = ref => {
    const bytes = files.get(ref.path);
    if (!bytes || bytes.length !== ref.size || createHash('sha256').update(bytes).digest('hex') !== ref.sha256) {
      throw new Error(`Retained Catalog content changed: ${ref.path}`);
    }
    return bytes;
  };
  const plugins = previous.plugins.filter(plugin => !excluded.has(plugin.pluginId)).map(plugin => ({
    pluginId: plugin.pluginId, displayName: plugin.displayName, tagline: plugin.tagline, featuredOrder: plugin.featuredOrder,
    documents: Object.fromEntries(documents.map(key => [key, read(plugin.documentation[key])])),
    branding: Object.fromEntries(['light', 'dark'].map(key => [key, { ref: plugin.branding[key], bytes: read(plugin.branding[key]) }])),
  }));
  const localizations = {};
  for (const plugin of localized?.plugins ?? []) {
    if (excluded.has(plugin.pluginId)) continue;
    if (!plugins.some(item => item.pluginId === plugin.pluginId)) throw new Error('Unknown retained localized Proxy');
    localizations[plugin.pluginId] = Object.fromEntries(Object.entries(plugin.locales).map(([locale, content]) => [locale, {
      displayName: content.displayName, tagline: content.tagline,
      documents: Object.fromEntries(documents.map(key => [key, read(content.documentation[key])])),
    }]));
  }
  return { plugins, localizations };
}

/** Publication target. New code-only Releases are created here. */
export const PUBLICATION_CATALOG_REPOSITORY = 'RichToyo/Gian-Proxies';
/** Immutable Catalog generations published before the repository move. */
export const LEGACY_CATALOG_REPOSITORY = 'RichLogic/Gian-Proxies';
export const APPROVED_BASE_CATALOG_REPOSITORIES = [
  LEGACY_CATALOG_REPOSITORY,
  PUBLICATION_CATALOG_REPOSITORY,
];
/** Both must be readable. The new repository's empty release list is not a reset. */
export const CATALOG_SEQUENCE_REPOSITORIES = [
  PUBLICATION_CATALOG_REPOSITORY,
  LEGACY_CATALOG_REPOSITORY,
];
const CATALOG_TAG = /^catalog-v1\.([1-9][0-9]*)\.0$/;
const LEGACY_SEQUENCE_FLOOR = 6;

export function assertApprovedBaseCatalog(repository, tag) {
  const match = CATALOG_TAG.exec(tag ?? '');
  const sequence = match ? Number(match[1]) : Number.NaN;
  if (!APPROVED_BASE_CATALOG_REPOSITORIES.includes(repository) || !Number.isSafeInteger(sequence)) {
    throw new Error('Invalid explicit Proxy release selection or signed base Catalog');
  }
  return { repository, tag, sequence };
}

export function assertNextCatalogSequence({ sequence, issuedAt, baseSequence, publishedSequences }) {
  if (!Number.isSafeInteger(sequence) || sequence <= LEGACY_SEQUENCE_FLOOR || !Number.isFinite(Date.parse(issuedAt ?? ''))) {
    throw new Error('Catalog sequence must exceed the legacy sequence 6 and have an explicit issue time');
  }
  if (!Number.isSafeInteger(baseSequence) || !Array.isArray(publishedSequences)
    || publishedSequences.some(value => !Number.isSafeInteger(value) || value < 1)) {
    throw new Error('Catalog publication metadata cannot be read');
  }
  const ceiling = Math.max(baseSequence, LEGACY_SEQUENCE_FLOOR, ...publishedSequences);
  if (sequence <= ceiling) throw new Error('Catalog sequence is not newer than all published generations');
}

export function catalogDocumentationReleaseNotes(sequence, baseRepository, baseTag) {
  return `Signed Catalog sequence ${sequence}: English Proxy descriptions, tutorials, and version histories. Legacy locale keys remain only for wire compatibility. Executable and certification coordinates are unchanged from ${baseRepository}@${baseTag}; no Proxy or App release. Older clients retain the original v1 documents.`;
}

export function selectRemovedPluginIds(definitions, selection) {
  if (selection?.removedPluginIds === undefined) return [];
  const shippingPluginIds = new Set(definitions.filter(item => item.shipping).map(item => item.pluginId).filter(Boolean));
  if (!Array.isArray(selection.removedPluginIds)
    || selection.removedPluginIds.some(id => typeof id !== 'string' || !id.trim() || shippingPluginIds.has(id))
    || new Set(selection.removedPluginIds).size !== selection.removedPluginIds.length) {
    throw new Error('Invalid explicit Proxy removal selection');
  }
  return [...selection.removedPluginIds];
}

export function selectReleaseDefinitions(definitions, selection) {
  const shipping = definitions.filter(item => item.shipping);
  let base;
  try {
    base = assertApprovedBaseCatalog(selection?.baseCatalogRepository, selection?.baseCatalogTag);
  } catch {
    base = null;
  }
  if (selection?.schema !== 1 || !Array.isArray(selection.providers) || !selection.providers.length
    || new Set(selection.providers).size !== selection.providers.length
    || selection.providers.some(id => !shipping.some(item => item.id === id))
    || !base) {
    throw new Error('Invalid explicit Proxy release selection or signed base Catalog');
  }
  selectRemovedPluginIds(definitions, selection);
  return selection.providers.map(id => shipping.find(item => item.id === id));
}

export function selectedCatalogRecords(previous, qualified, { removedPluginIds = [] } = {}) {
  if (new Set(qualified.map(record => record.pluginId)).size !== qualified.length) throw new Error('Duplicate qualified Proxy');
  const removed = new Set(removedPluginIds);
  const records = new Map(previous.plugins.filter(plugin => !removed.has(plugin.pluginId)).map(plugin => [plugin.pluginId,
    { pluginId: plugin.pluginId, version: plugin.stable.pluginVersion, runtime: plugin.stable.combination.runtime }]));
  for (const record of qualified) {
    if (removed.has(record.pluginId)) throw new Error(`Removed Proxy cannot be qualified: ${record.pluginId}`);
    records.set(record.pluginId, record);
  }
  return [...records.values()];
}

function assertQualifiedAddition(plugin, proof) {
  assertQualifiedProof(proof);
  const certificate = proof?.certificate;
  const definition = proof?.definitions?.find(item => item.pluginId === plugin.pluginId && item.shipping === true);
  const record = certificate?.proxies?.find(item => item.pluginId === plugin.pluginId);
  const required = ['source', 'build', 'proxy-contracts', 'runtime-artifacts', 'archive-self-tests'];
  const expectedManifest = definition?.manifest && typeof definition.manifest === 'object'
    ? expectedProxyManifest(definition, { legacyTS: proof?.legacyTS === true })
    : null;
  if (!definition || !record || !expectedManifest || certificate.status !== 'PASS' || certificate.repository !== PUBLICATION_CATALOG_REPOSITORY
    || !/^[a-f0-9]{64}$/.test(proof.certificateSha256 ?? '')
    || required.some(id => certificate.steps?.filter(step => step.id === id && step.status === 'PASS').length !== 1)
    || definition.pluginVersion !== record.version || !isDeepStrictEqual(expectedManifest, record.manifest)
    || record.manifest?.id !== plugin.pluginId || record.manifest.pluginVersion !== record.version
    || record.tag !== `proxy-${definition.id}-v${record.version}`
    || plugin.stable.pluginVersion !== record.version
    || !isDeepStrictEqual(plugin.stable.combination?.runtime, record.runtime)
    || !isDeepStrictEqual(plugin.stable.combination?.certificate, { id: certificate.certificateId, sha256: proof.certificateSha256 })) {
    throw new Error(`New Proxy requires exact selected shipping metadata and qualified evidence: ${plugin.pluginId}`);
  }
  const coordinates = [[plugin.stable.manifest, `${record.archive}.manifest.json`],
    [plugin.stable.artifacts['darwin-arm64'], record.archive]];
  if (Object.keys(plugin.stable.artifacts).length !== 1) throw new Error('New Proxy has an unqualified platform');
  for (const [coordinate, name] of coordinates) {
    const artifact = certificate.assets?.find(item => item.name === name);
    if (!artifact || coordinate?.url !== `https://github.com/${certificate.repository}/releases/download/${record.tag}/${name}`
      || coordinate.sha256 !== artifact.sha256 || coordinate.size !== artifact.size) {
      throw new Error(`New Proxy artifact differs from qualification: ${plugin.pluginId}`);
    }
  }
}

export function assertSelectedCatalogExecutables(previous, next, selectedIds, proof, { removedPluginIds = [] } = {}) {
  if (next.sourceId !== previous.sourceId || next.sequence <= previous.sequence
    || new Set(selectedIds).size !== selectedIds.length
    || selectedIds.some(id => !next.plugins.some(plugin => plugin.pluginId === id))) {
    throw new Error('Invalid selected Catalog update identity');
  }
  const removed = new Set(removedPluginIds);
  if (!Array.isArray(removedPluginIds) || removed.size !== removedPluginIds.length
    || removedPluginIds.some(id => typeof id !== 'string' || !id.trim()
      || selectedIds.includes(id)
      || !previous.plugins.some(plugin => plugin.pluginId === id)
      || next.plugins.some(plugin => plugin.pluginId === id))) {
    throw new Error('Invalid explicit Proxy removal identity');
  }
  const ids = index => index.plugins.map(plugin => plugin.pluginId).sort();
  if (new Set(ids(previous)).size !== previous.plugins.length || new Set(ids(next)).size !== next.plugins.length) {
    throw new Error('Duplicate Catalog Proxy identity');
  }
  if (previous.plugins.some(plugin => !removed.has(plugin.pluginId) && !next.plugins.some(item => item.pluginId === plugin.pluginId))) {
    throw new Error('Selected update cannot remove Proxies');
  }
  for (const plugin of next.plugins) {
    if (previous.plugins.some(item => item.pluginId === plugin.pluginId)) continue;
    if (!selectedIds.includes(plugin.pluginId)) throw new Error('Selected update cannot add an unselected Proxy');
    assertQualifiedAddition(plugin, proof);
  }
  for (const old of previous.plugins) {
    if (!selectedIds.includes(old.pluginId) && !removed.has(old.pluginId)
      && !isDeepStrictEqual(old.stable, next.plugins.find(plugin => plugin.pluginId === old.pluginId)?.stable)) {
      throw new Error(`Excluded Proxy executable identity changed: ${old.pluginId}`);
    }
  }
}

export function assertSameCatalogExecutables(previous, next) {
  if (next.sourceId !== previous.sourceId || next.sequence <= previous.sequence) {
    throw new Error('Documentation refresh must retain source identity and increase sequence');
  }
  const identities = index => index.plugins.map(plugin => ({ pluginId: plugin.pluginId, stable: plugin.stable }))
    .sort((left, right) => left.pluginId.localeCompare(right.pluginId));
  if (!isDeepStrictEqual(identities(previous), identities(next))) {
    throw new Error('Documentation refresh cannot change Proxy, Runtime or certification coordinates');
  }
}
