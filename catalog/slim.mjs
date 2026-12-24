import { createHash } from 'node:crypto';
import { constants } from 'node:fs';
import { open, readdir } from 'node:fs/promises';
import { createRequire } from 'node:module';
import { join } from 'node:path';
import {
  MAX_CATALOG_INDEX_BYTES, MAX_CATALOG_PLUGIN_COUNT, PLATFORM_IDS,
  catalogEntryV1Schema, catalogIndexV1Schema, catalogSignatureEnvelopeV1Schema,
  catalogAssetManifestV1Schema, compiledCatalogEntryV1Schema, downloadAssetSchema,
  httpsUrlSchema, isCanonicalRelativePath, managedRuntimeNativeBinarySchema,
  certifiedRuntimeCombinationSchema, managedRuntimeDistributionSchema, signCatalogAssetManifest,
  verifyCatalogAssetManifestWithPinnedKeys,
  verifyDetachedEd25519, verifyOfficialCatalogSource,
} from '../packages/proxy-catalog-contract/dist/src/index.js';

// Resolve the exact protocol and validator versions pinned by the contract in
// both the workspace and the standalone export.
const require = createRequire(new URL('../packages/proxy-catalog-contract/package.json', import.meta.url));
const { manifestSchema, KNOWN_PROTOCOL_VERSIONS, protocolRangeIncludes } = require('@gian/proxy-protocol');
const { z } = require('zod');
const hash = bytes => createHash('sha256').update(bytes).digest('hex');
const encode = value => Buffer.from(JSON.stringify(value) + '\n');
const entrySchema = catalogEntryV1Schema.omit({ documentation: true, branding: true })
  .extend({ homepageUrl: httpsUrlSchema.optional(), tagline: catalogEntryV1Schema.shape.tagline.optional() });
const envelopeSchema = catalogSignatureEnvelopeV1Schema.extend({ signedAsset: z.literal('catalog.json') });
const { stable, displayName, tagline, pluginId } = compiledCatalogEntryV1Schema.shape;
const { generationId, certificate, companions } = certifiedRuntimeCombinationSchema.shape;
const { format, entryRelativePath } = managedRuntimeNativeBinarySchema.shape;
const runtimeSchema = z.discriminatedUnion('kind', [
  managedRuntimeNativeBinarySchema.omit({ format: true, entryRelativePath: true })
    .extend({ asset: downloadAssetSchema.extend({ format, entryRelativePath }) }),
  managedRuntimeDistributionSchema.options.find(schema => schema.shape.kind.value === 'external-app'),
]);
const pluginSchema = z.strictObject({
  id: pluginId, displayName, tagline: tagline.optional(), homepageUrl: httpsUrlSchema.optional(),
  proxyVersion: stable.shape.pluginVersion, protocolRange: stable.shape.protocolRange,
  processScope: stable.shape.processScope, manifest: downloadAssetSchema,
  platforms: z.partialRecord(z.enum(PLATFORM_IDS), z.strictObject({
    proxyAsset: downloadAssetSchema.extend({ format: z.literal('tar.gz'), entryRelativePath }),
  })),
  runtimeRequirement: stable.shape.runtime.unwrap(), runtime: runtimeSchema.nullable(),
  certificate, generationId, companions: companions.optional(),
});
const indexSchema = z.strictObject({
  schemaVersion: z.literal(2), sourceId: z.literal('gian-official'),
  sequence: catalogIndexV1Schema.shape.sequence, publishedAt: catalogIndexV1Schema.shape.issuedAt,
  plugins: z.array(pluginSchema).min(1).max(MAX_CATALOG_PLUGIN_COUNT),
});

async function readSource(path) {
  const file = await open(path, constants.O_RDONLY | constants.O_NOFOLLOW | constants.O_NONBLOCK);
  try {
    const stat = await file.stat();
    if (!stat.isFile() || stat.size > MAX_CATALOG_INDEX_BYTES) throw new Error('Invalid Catalog source file');
    return await file.readFile();
  } finally { await file.close(); }
}

export async function loadSlimSource(sourceRoot) {
  const root = join(sourceRoot, 'plugins');
  const plugins = [];
  for (const dir of await readdir(root, { withFileTypes: true })) {
    if (!dir.isDirectory()) throw new Error('Expected a regular plugin directory');
    const path = join(root, dir.name);
    const { documentation, branding, ...metadata } = JSON.parse(await readSource(join(path, 'entry.json')));
    const entry = entrySchema.parse(metadata);
    const sidecar = await readSource(join(path, 'sidecar.json'));
    const manifest = manifestSchema.parse(JSON.parse(sidecar));
    const channel = entry.channels.stable;
    if (dir.name !== entry.pluginId || dir.name === 'io.gian.fixture' || manifest.id !== dir.name
      || manifest.schemaVersion !== 4 || manifest.pluginVersion !== channel.pluginVersion
      || !isCanonicalRelativePath(manifest.entry)
      || !KNOWN_PROTOCOL_VERSIONS.some(version => protocolRangeIncludes(manifest.protocol.range, version))) {
      throw new Error(`Invalid Manifest identity or protocol for ${dir.name}`);
    }
    if (channel.manifest && (channel.manifest.size !== sidecar.length || channel.manifest.sha256 !== hash(sidecar))) {
      throw new Error(`Manifest bytes differ for ${dir.name}`);
    }
    plugins.push({ entry, manifest });
  }
  return plugins.sort((a, b) => a.entry.featuredOrder - b.entry.featuredOrder || a.entry.pluginId.localeCompare(b.entry.pluginId));
}

function toWire({ entry, manifest }) {
  const { pluginId: id, displayName, tagline, homepageUrl } = entry;
  const channel = entry.channels.stable;
  if (!channel.manifest || !channel.combination) throw new Error(`Missing certified coordinates for ${id}`);
  const { generationId, certificate, companions, runtime } = channel.combination;
  return {
    id, displayName, tagline, homepageUrl, proxyVersion: channel.pluginVersion,
    protocolRange: manifest.protocol.range, processScope: manifest.process.scope,
    manifest: channel.manifest,
    platforms: Object.fromEntries(Object.entries(channel.artifacts).map(([platform, asset]) =>
      [platform, { proxyAsset: { ...asset, format: 'tar.gz', entryRelativePath: manifest.entry } }])),
    runtimeRequirement: manifest.runtime,
    runtime: runtime?.kind === 'native-binary' ? {
      kind: runtime.kind, runtimeId: runtime.runtimeId, version: runtime.version,
      asset: { ...runtime.asset, format: runtime.format, entryRelativePath: runtime.entryRelativePath },
    } : runtime,
    generationId, certificate, ...(companions.length ? { companions } : {}),
  };
}

// Normalize to the existing qualification policy's exact stable tuple. Never
// compare a reduced set of fields when retaining unselected executables.
function normalize(doc, policy) {
  const index = indexSchema.parse(doc);
  const plugins = index.plugins.map(p => {
    const { id, displayName, tagline, homepageUrl, generationId, certificate, runtime, runtimeRequirement } = p;
    if (!Object.keys(p.platforms).length || (runtimeRequirement.kind === 'none' ? runtime !== null
      : !runtime || runtime.runtimeId !== runtimeRequirement.id || !runtimeRequirement.verifiedVersions.includes(runtime.version))) {
      throw new Error(`Invalid certified runtime or platform for ${id}`);
    }
    const artifacts = Object.fromEntries(Object.entries(p.platforms).map(([platform, { proxyAsset }]) => {
      const { format, entryRelativePath, ...asset } = proxyAsset;
      return [platform, asset];
    }));
    let distribution = runtime;
    if (runtime?.kind === 'native-binary') {
      const { format, entryRelativePath, ...asset } = runtime.asset;
      distribution = { ...runtime, asset, format, entryRelativePath };
    }
    const channel = stable.parse({
      pluginVersion: p.proxyVersion, protocolRange: p.protocolRange, processScope: p.processScope,
      runtime: runtimeRequirement, manifest: p.manifest, artifacts,
      combination: { generationId, certificate, runtime: distribution, companions: p.companions ?? [] },
    });
    if (new Set(certificate.sha256).size === 1 || (runtime?.kind === 'external-app' && new Set(runtime.artifactSha256).size === 1)) {
      throw new Error('Placeholder Catalog digest');
    }
    return { pluginId: id, displayName, tagline, homepageUrl, stable: channel };
  });
  verifyOfficialCatalogSource(plugins.map(p => ({ entry: { pluginId: p.pluginId, channels: { stable: p.stable } } })), policy);
  return { sourceId: index.sourceId, sequence: index.sequence, issuedAt: index.publishedAt, plugins };
}

export async function compileSlimCatalog({ sourceRoot, sequence, issuedAt, signingKey, ...policy }) {
  const plugins = await loadSlimSource(sourceRoot);
  const doc = { schemaVersion: 2, sourceId: 'gian-official', sequence, publishedAt: issuedAt, plugins: plugins.map(toWire) };
  const index = normalize(doc, policy);
  const bytes = encode(doc);
  if (bytes.length > MAX_CATALOG_INDEX_BYTES) throw new Error('Catalog exceeds index size limit');
  // Reuse the established key decoder and detached signer. Only the envelope
  // target changes; the signature covers the input bytes, not the envelope.
  const envelope = { ...signCatalogAssetManifest(bytes, signingKey), signedAsset: 'catalog.json' };
  return { index, files: new Map([['catalog.json', bytes], ['catalog.sig', encode(envelope)]]) };
}

export function verifySlimCatalog({ files, pinnedPublicKeys, expectedSourceId }) {
  const message = files.get('catalog.json');
  if (files.size !== 2 || !message || message.length > MAX_CATALOG_INDEX_BYTES || !files.has('catalog.sig')) {
    throw new Error('Expected only catalog.json and catalog.sig');
  }
  const envelope = envelopeSchema.parse(JSON.parse(files.get('catalog.sig')));
  if (!Object.hasOwn(pinnedPublicKeys, envelope.keyId) || !verifyDetachedEd25519({
    publicKey: pinnedPublicKeys[envelope.keyId], message, signature: envelope.signature,
  })) throw new Error('Invalid Catalog signature');
  const index = normalize(JSON.parse(message));
  if (index.sourceId !== expectedSourceId) throw new Error('Unexpected Catalog source');
  return index;
}

export function verifyBaseCatalog({ files, pinnedPublicKeys, expectedSourceId }) {
  if (files.has('catalog.json') || files.has('catalog.sig')) return verifySlimCatalog({ files, pinnedPublicKeys, expectedSourceId });
  const bytes = files.get('catalog-v1.json');
  const assets = files.get('catalog-assets-v1.json');
  if (files.size !== 3 || !bytes || !assets || bytes.length > MAX_CATALOG_INDEX_BYTES
    || !verifyCatalogAssetManifestWithPinnedKeys({ pinnedPublicKeys, assetManifestUtf8: assets,
      envelope: JSON.parse(files.get('catalog-v1.sig')) })) throw new Error('Invalid legacy Catalog signature');
  const ref = catalogAssetManifestV1Schema.parse(JSON.parse(assets)).files.find(file => file.path === 'catalog-v1.json');
  if (!ref || ref.size !== bytes.length || ref.sha256 !== hash(bytes)) throw new Error('Invalid legacy Catalog digest');
  const index = catalogIndexV1Schema.parse(JSON.parse(bytes));
  if (index.sourceId !== expectedSourceId) throw new Error('Unexpected Catalog source');
  return index;
}
