import { createHash } from 'node:crypto';
import { createReadStream } from 'node:fs';
import qualified from './qualified-agy.json' with { type: 'json' };
import { isAntigravityCliBinary } from './layout.js';

/**
 * An exact `agy` build: the version its archive is published as, the version
 * its ACP handshake reports (the 1.5.20 archive reports 1.5.21), and the
 * SHA-256 of the executable. Neither a similarly named custom launcher nor a
 * self-reported ACP version qualifies a build; the bytes do.
 */
export interface QualifiedAgyBuild {
  archiveVersion: string;
  acpVersion: string;
  platform: 'darwin-arm64';
  sha256: string;
}

/**
 * Builds whose handling of the per-session stdio Gian tool relay was proven
 * with a real handshake (`scripts/real-smoke.mjs <spawn.js> <agy> gianTools`):
 * agy starts the relay for the session that names it and only that session,
 * calls reach the admitted Host endpoint with its bearer, and resume, load,
 * fork and Side Chat neither lose admitted tools nor inherit unadmitted ones.
 * A new pinned agy is added here only after that run passes; the
 * Runtime recipe's test fails while the pinned build is missing.
 */
export const RELAY_QUALIFIED_AGY_BUILDS: readonly QualifiedAgyBuild[] = Object.freeze(
  qualified.relay.map((build) => Object.freeze({ ...build, platform: 'darwin-arm64' as const })),
);

/** The build audited for the transient no-overage launch below. */
export const SUBSCRIPTION_ONLY_AGY_BUILD: QualifiedAgyBuild = Object.freeze({
  ...qualified.subscriptionOnly, platform: 'darwin-arm64' as const,
});

export const AGY_1527_DIGEST = '55432efe2bd326182fcdba1d7492a31e2e5b10ce8282beee6e3951e25131ffd3';
export const AGY_1528_DIGEST = 'c3d7830aea80434d3be632b5a8a11e47bb3f765856c2aa010bc4f9f775eebac2';
export const AGY_1529_DIGEST = '73515a20ad4c9902aabf1bb2198099eaf1d9b5d96b700c96d16dbc166a1093a4';
export const AGY_1530_DIGEST = '7cd27f5a70f4ac8987f71f63bd46cea9be4eb02eb7782495dce665c7b37adc11';
export const AGY_161_DIGEST = 'dac8e7543ff4327494157505beac2f0ceb9f4f36c8a2040a7508da451c3c202f';
export const AGY_166_DIGEST = 'af5cb9c6a6a336a42dbaa3333a123dafc7f2bfc2403c030a88a95295007057fc';

/** Qualified `agy` builds that support `--process-per-session` with isolated config/app-data dirs. */
export const AGY_ISOLATED_WORKER_DIGESTS: ReadonlySet<string> = new Set([
  AGY_1527_DIGEST,
  AGY_1528_DIGEST,
  AGY_1529_DIGEST,
  AGY_1530_DIGEST,
  AGY_161_DIGEST,
  AGY_166_DIGEST,
]);

// Worker isolation does not prove subscription-only billing behavior.
const SUBSCRIPTION_ONLY_DIGESTS = new Set([
  SUBSCRIPTION_ONLY_AGY_BUILD.sha256,
  AGY_1527_DIGEST,
  AGY_1528_DIGEST,
  AGY_1529_DIGEST,
  AGY_1530_DIGEST,
]);

export const AGY_SUBSCRIPTION_ONLY_ARGS = Object.freeze([
  '--settings',
  '{"useG1Credits":false,"allowNonWorkspaceAccess":false}',
  'acp',
  '--disable-telemetry',
  '--include-default-customizations=false',
]);

/** SHA-256 of an `agy` executable on macOS arm64, or null when it is not one. */
export async function agyBinaryDigest(path: string | undefined): Promise<string | null> {
  if (process.platform !== 'darwin' || process.arch !== 'arm64' || !path || !isAntigravityCliBinary(path)) return null;
  try {
    const hash = createHash('sha256');
    for await (const bytes of createReadStream(path)) hash.update(bytes);
    return hash.digest('hex');
  } catch {
    return null;
  }
}

/** The qualified build that `path` is and whose ACP version the running server reported, if any. */
export async function qualifiedAgyBuild(
  path: string | undefined,
  acpVersion: string | undefined,
  builds: readonly QualifiedAgyBuild[] = RELAY_QUALIFIED_AGY_BUILDS,
): Promise<QualifiedAgyBuild | null> {
  const candidates = builds.filter((build) => build.acpVersion === acpVersion);
  if (!candidates.length) return null;
  const digest = await agyBinaryDigest(path);
  return candidates.find((build) => build.sha256 === digest) ?? null;
}

export async function isIsolatedWorkerAgyBinary(path: string | undefined): Promise<boolean> {
  const digest = await agyBinaryDigest(path);
  return digest !== null && AGY_ISOLATED_WORKER_DIGESTS.has(digest);
}

export async function isSubscriptionOnlyAgyBinary(path: string | undefined): Promise<boolean> {
  const digest = await agyBinaryDigest(path);
  return digest !== null && SUBSCRIPTION_ONLY_DIGESTS.has(digest);
}
