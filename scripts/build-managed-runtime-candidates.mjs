#!/usr/bin/env node
import { execFile } from 'node:child_process';
import { createHash } from 'node:crypto';
import {
  chmod,
  copyFile,
  mkdir,
  readFile,
  readdir,
  rm,
  stat,
  utimes,
  writeFile,
} from 'node:fs/promises';
import { basename, dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { promisify } from 'node:util';

import { packRuntimeUstar } from './pack-runtime-ustar.mjs';
import { proxyReleaseMetadata } from './proxy-release-metadata.mjs';
import { shippingProxyIds } from './build-proxy-artifacts.mjs';
import { stageZcodeRuntime } from './build-zcode-runtime.mjs';
import { validateZcodeRuntimeSource, zcodeRuntimeSource } from './zcode-runtime-source.mjs';
import { buildAntigravityRuntimeCandidate } from './build-antigravity-runtime.mjs';

const execFileAsync = promisify(execFile);
const rootDir = resolve(dirname(fileURLToPath(import.meta.url)), '..');
const MAX_RUNTIME_ASSET_BYTES = 512 * 1024 * 1024;
// GitHub's signed CDN redirect repeats the asset name in a long query string.
// Keep the filename short for existing Gian Hosts' URL length bound; the
// certificate and immutable release tag still bind the exact source.
export const ZCODE_RUNTIME_ASSET_NAME = 'zcode.tar.gz';

export const upstreamRuntimeCandidates = Object.freeze({
  claude: Object.freeze({
    version: '2.1.358',
    format: 'raw',
    entryRelativePath: 'bin/claude',
    url: 'https://downloads.claude.ai/claude-code-releases/2.1.358/darwin-arm64/claude',
    sha256: '82c0947e258f28cc8531d6d37fb367f06f2731c9bc06368a54038250c34b8d89',
    size: 339743312,
    publish: true,
  }),
  codex: Object.freeze({
    version: '0.180.0',
    format: 'tar.gz',
    entryRelativePath: 'bin/codex',
    url: 'https://github.com/openai/codex/releases/download/rust-v0.180.0/codex-package-aarch64-apple-darwin.tar.gz',
    sha256: '5f97f7d00c22de7823bfd2da5561a0f76c444749b7b0917fd6ffaa33831934b1',
    size: 177929905,
    publish: true,
  }),
  kimi: Object.freeze({
    version: '2.11.0',
    format: 'tar.gz',
    entryRelativePath: 'kimi',
    url: 'https://github.com/MoonshotAI/kimi-code/releases/download/%40moonshot-ai/kimi-code%402.11.0/kimi-code-darwin-arm64.tar.gz',
    sha256: 'bd326c8ebbb84f699dc33fd53878495e37c1a266970f4680c41c9cff9c32e25b',
    size: 61957754,
    publish: true,
  }),
  grok: Object.freeze({
    version: '1.0.116',
    format: 'raw',
    entryRelativePath: 'bin/grok',
    url: 'https://x.ai/cli/grok-1.0.116-macos-aarch64',
    sha256: 'f9a61bb280d4f9995055986ff31d7f802fd4877d65fd4082e12a98c87d6e080f',
    size: 198066672,
    publish: true,
  }),
});

function digest(bytes) {
  return createHash('sha256').update(bytes).digest('hex');
}

function parseVersion(output, provider) {
  const version = /(?:^|\s|v)(\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?)(?=\s|$)/u.exec(output)?.[1];
  if (!version) throw new Error(`${provider} --version did not expose SemVer.`);
  return version;
}

async function inspectEntry(provider, path, expectedVersion, environment = {}) {
  const bytes = await readFile(path);
  const script = /\.(?:c?js|mjs)$/.test(path);
  const { stdout, stderr } = await execFileAsync(script ? process.execPath : path, script ? [path, '--version'] : ['--version'], {
    cwd: rootDir,
    encoding: 'utf8',
    timeout: 20_000,
    maxBuffer: 64 * 1024,
    env: { ...process.env, ...environment },
  });
  const version = parseVersion(`${stdout}\n${stderr}`, provider);
  if (version !== expectedVersion) {
    throw new Error(`${provider} Runtime ${version} does not match ${expectedVersion}.`);
  }
  return { version, sha256: digest(bytes), size: bytes.length };
}

async function downloadPinned(candidate, path) {
  const response = await fetch(candidate.url, { redirect: 'follow', signal: AbortSignal.timeout(120_000) });
  if (!response.ok) throw new Error(`Runtime download failed (${response.status}): ${candidate.url}`);
  const declared = Number(response.headers.get('content-length') ?? 0);
  if (declared > MAX_RUNTIME_ASSET_BYTES) throw new Error('Runtime download exceeds the size limit.');
  const bytes = Buffer.from(await response.arrayBuffer());
  if (bytes.length !== candidate.size || digest(bytes) !== candidate.sha256) {
    throw new Error(`Official ${candidate.version} Runtime bytes differ from the pinned coordinate.`);
  }
  await writeFile(path, bytes, { flag: 'wx', mode: 0o600 });
  return bytes;
}

export async function buildUpstream(provider, outputDir, workDir) {
  const candidate = upstreamRuntimeCandidates[provider];
  const archive = candidate.format === 'tar.gz';
  const assetName = `${provider}-${candidate.version}-darwin-arm64${archive ? '.tar.gz' : ''}`;
  const assetPath = join(outputDir, assetName);
  const sourcePath = archive ? join(workDir, `${provider}-upstream.tar.gz`) : assetPath;
  await downloadPinned(candidate, sourcePath);
  let entryPath = assetPath;
  let { sha256, size } = candidate;
  if (archive) {
    // Released Hosts reject upstream PAX timestamps and GNU headers. Keep all
    // regular files (including Codex helpers and resources), not just the CLI.
    const extracted = join(workDir, provider);
    await mkdir(extracted, { mode: 0o700 });
    await execFileAsync('/usr/bin/tar', ['-xzf', sourcePath, '-C', extracted]);
    const paths = await archiveFileList(extracted, '', false);
    if (!paths.includes(candidate.entryRelativePath)) throw new Error(`Missing ${provider} Runtime entry.`);
    entryPath = join(extracted, candidate.entryRelativePath);
    const packed = await packRuntimeUstar(extracted, assetPath, join(workDir, `${provider}-runtime-files`), paths);
    sha256 = digest(packed);
    size = packed.length;
  }
  if (!archive) await chmod(entryPath, 0o700);
  const environment = {
    HOME: join(workDir, `${provider}-home`),
    CLAUDE_CONFIG_DIR: join(workDir, 'claude-home'),
    CODEX_HOME: join(workDir, 'codex-home'),
    DISABLE_AUTOUPDATER: '1',
    GROK_HOME: join(workDir, 'grok-home'),
    GROK_DISABLE_AUTOUPDATER: '1',
    GROK_SANDBOX: 'workspace',
  };
  await mkdir(environment.HOME, { recursive: true, mode: 0o700 });
  const entry = await inspectEntry(provider, entryPath, candidate.version, environment);
  return {
    provider,
    version: candidate.version,
    format: candidate.format,
    entryRelativePath: candidate.entryRelativePath,
    entry,
    asset: {
      name: basename(assetPath),
      path: assetPath,
      url: candidate.publish
        ? `https://github.com/RichToyo/Gian-Proxies/releases/download/${proxyReleaseMetadata(provider).tag}/${assetName}`
        : candidate.url,
      sha256,
      size,
      publish: candidate.publish === true,
    },
    candidateBin: entryPath,
  };
}

async function archiveFileList(directory, prefix = '', allowLinks = true) {
  const paths = [];
  for (const item of await readdir(directory, { withFileTypes: true })) {
    const relative = prefix ? `${prefix}/${item.name}` : item.name;
    const path = join(directory, item.name);
    if (relative === 'node_modules/.package-lock.json') continue;
    if (item.isDirectory()) paths.push(...await archiveFileList(path, relative, allowLinks));
    else if (item.isFile()) paths.push(relative);
    else if (allowLinks && item.isSymbolicLink()) {
      const target = await stat(path);
      if (!target.isFile()) throw new Error(`Runtime link must resolve to a file: ${relative}`);
      paths.push(relative);
    } else {
      throw new Error(`Runtime contains an unsupported filesystem entry: ${relative}`);
    }
  }
  return paths.sort((left, right) => left.localeCompare(right));
}

async function normalizeArchiveTimes(root, paths) {
  const epoch = new Date('2000-01-01T00:00:00.000Z');
  for (let index = 0; index < paths.length; index += 256) {
    await Promise.all(paths.slice(index, index + 256).map(relative => (
      utimes(join(root, ...relative.split('/')), epoch, epoch)
    )));
  }
}

async function packRuntime(runtimeRoot, path, listPath, paths) {
  await normalizeArchiveTimes(runtimeRoot, paths);
  await writeFile(listPath, Buffer.from(`${paths.join('\0')}\0`, 'utf8'));
  await execFileAsync('/usr/bin/tar', [
    '-czhf', path, '--format', 'ustar', '--uid', '0', '--gid', '0',
    '--uname', 'root', '--gname', 'root', '--numeric-owner',
    '--no-xattrs', '--no-acls', '--no-fflags', '--no-mac-metadata',
    '--options', 'gzip:!timestamp', '-C', runtimeRoot, '--null', '-T', listPath,
  ], { maxBuffer: 1024 * 1024, env: { ...process.env, COPYFILE_DISABLE: '1' } });
  const bytes = await readFile(path);
  if (bytes.length > MAX_RUNTIME_ASSET_BYTES) throw new Error('Runtime archive exceeds the size limit.');
  return bytes;
}

async function buildZcode(outputDir, workDir) {
  const metadata = proxyReleaseMetadata('zcode');
  const source = validateZcodeRuntimeSource();
  if (!metadata.runtime.verifiedVersions.includes(source.cliVersion)) {
    throw new Error('ZCode Proxy Manifest does not admit its pinned CLI version.');
  }
  const base = `https://github.com/RichToyo/Gian-Proxies/releases/download/${metadata.tag}/`;
  const runtimeRoot = await stageZcodeRuntime(workDir, base);
  const entryPath = join(runtimeRoot, source.entryRelativePath);
  const home = join(workDir, 'zcode-home');
  await mkdir(home, { mode: 0o700 });
  const entry = await inspectEntry('zcode', entryPath, source.cliVersion, { HOME: home });
  const name = ZCODE_RUNTIME_ASSET_NAME;
  const path = join(outputDir, name);
  const bytes = await packRuntime(runtimeRoot, path, join(workDir, 'zcode-runtime-files'),
    await archiveFileList(runtimeRoot));
  return {
    provider: 'zcode', version: source.cliVersion, source: zcodeRuntimeSource,
    format: 'tar.gz', entryRelativePath: source.entryRelativePath, entry,
    asset: { name, path, url: `${base}${name}`, sha256: digest(bytes), size: bytes.length, publish: true },
    candidateBin: entryPath,
  };
}

export async function buildDshRuntimeCandidate(outputDir, workDir) {
  const metadata = proxyReleaseMetadata('dsh');
  const lockedSource = resolve(rootDir, 'runtimes/deepseek-harness');
  const runtimeRoot = join(workDir, 'dsh-runtime');
  await mkdir(runtimeRoot, { recursive: true, mode: 0o700 });
  await Promise.all([
    copyFile(join(lockedSource, 'package.json'), join(runtimeRoot, 'package.json')),
    copyFile(join(lockedSource, 'package-lock.json'), join(runtimeRoot, 'package-lock.json')),
  ]);
  await execFileAsync(process.platform === 'win32' ? 'npm.cmd' : 'npm', [
    'ci',
    '--ignore-scripts',
    '--omit=dev',
    '--no-audit',
    '--no-fund',
  ], {
    cwd: runtimeRoot,
    encoding: 'utf8',
    timeout: 15 * 60_000,
    maxBuffer: 4 * 1024 * 1024,
  });
  const sourcePath = join(runtimeRoot, 'node_modules/@deepseek-ai/dsh/lib/bin.js');
  const version = metadata.runtime.verifiedVersions[0];
  const entry = await inspectEntry('dsh', sourcePath, version, {
    HOME: join(workDir, 'dsh-home'),
    DSH_HOME: join(workDir, 'dsh-home'),
    DSH_TELEMETRY_DISABLED: '1',
  });
  const name = `gian-runtime-dsh-${version}-darwin-arm64.tar.gz`;
  const path = join(outputDir, name);
  const listPath = join(workDir, 'dsh-runtime-files');
  const paths = await archiveFileList(join(runtimeRoot, 'node_modules'), 'node_modules');
  const bytes = await packRuntimeUstar(runtimeRoot, path, listPath, paths);
  return {
    provider: 'dsh', version, format: 'tar.gz',
    entryRelativePath: 'node_modules/@deepseek-ai/dsh/lib/bin.js', entry,
    asset: {
      name, path,
      url: `https://github.com/RichToyo/Gian-Proxies/releases/download/${metadata.tag}/${name}`,
      sha256: digest(bytes), size: bytes.length, publish: true,
    },
    candidateBin: sourcePath,
  };
}

export function validateRuntimeCandidateDefinitions() {
  for (const [provider, candidate] of Object.entries(upstreamRuntimeCandidates)) {
    if (!['raw', 'tar.gz'].includes(candidate.format)) throw new Error(`${provider} format is invalid.`);
    if (!/^https:\/\//u.test(candidate.url) || !/^[a-f0-9]{64}$/u.test(candidate.sha256)) {
      throw new Error(`${provider} upstream coordinate is invalid.`);
    }
    if (!Number.isSafeInteger(candidate.size) || candidate.size <= 0 || candidate.size > MAX_RUNTIME_ASSET_BYTES) {
      throw new Error(`${provider} upstream size is invalid.`);
    }
  }
  return true;
}

export function selectRuntimeProviders(providers = null) {
  const supported = [...Object.keys(upstreamRuntimeCandidates), 'dsh', 'antigravity'];
  if (providers === null) return supported.filter(provider => shippingProxyIds.includes(provider));
  if (!Array.isArray(providers) || providers.length === 0
    || new Set(providers).size !== providers.length
    || providers.some(provider => !supported.includes(provider))) {
    throw new Error('Invalid explicit Runtime provider selection.');
  }
  return [...providers];
}

export function withPublishedRuntimeAsset(candidate) {
  const metadata = proxyReleaseMetadata(candidate.provider);
  if (!metadata.runtime.verifiedVersions.includes(candidate.version) || candidate.asset.name !== basename(candidate.asset.name)
    || !/^[a-f0-9]{64}$/.test(candidate.asset.sha256) || !Number.isSafeInteger(candidate.asset.size) || candidate.asset.size <= 0) {
    throw new Error('Published Runtime candidate identity is invalid.');
  }
  return { ...candidate, asset: { ...candidate.asset, publish: true,
    url: `https://github.com/RichToyo/Gian-Proxies/releases/download/${metadata.tag}/${candidate.asset.name}` } };
}

export async function buildManagedRuntimeCandidates({ outputDir, githubEnv = null, providers = null }) {
  validateRuntimeCandidateDefinitions();
  const selected = selectRuntimeProviders(providers);
  const target = resolve(outputDir);
  await rm(target, { recursive: true, force: true });
  await mkdir(target, { recursive: true, mode: 0o700 });
  const workDir = resolve(dirname(target), '.runtime-work');
  await rm(workDir, { recursive: true, force: true });
  await mkdir(workDir, { recursive: true, mode: 0o700 });
  const candidates = [];
  for (const provider of selected) {
    if (provider === 'antigravity') {
      const candidate = await buildAntigravityRuntimeCandidate(target, workDir);
      const entry = await readFile(candidate.candidateBin);
      candidates.push({ ...withPublishedRuntimeAsset(candidate), probe: { kind: 'proxy' },
        entry: { version: candidate.version, sha256: digest(entry), size: entry.length } });
    }
    else if (provider === 'dsh') candidates.push(await buildDshRuntimeCandidate(target, workDir));
    else if (provider === 'zcode') candidates.push(await buildZcode(target, workDir));
    else candidates.push(await buildUpstream(provider, target, workDir));
  }
  const manifest = {
    schemaVersion: 1,
    platform: 'darwin-arm64',
    candidates: candidates.map(({ candidateBin, ...candidate }) => ({
      ...candidate,
      asset: { ...candidate.asset, path: candidate.asset.name },
    })),
  };
  await writeFile(join(target, 'runtime-candidates.json'), `${JSON.stringify(manifest, null, 2)}\n`, 'utf8');
  if (githubEnv) {
    const envNames = { claude: 'CLAUDE_BIN', codex: 'CODEX_BIN', kimi: 'KIMI_BIN', grok: 'GROK_BIN', dsh: 'DSH_BIN', zcode: 'ZCODE_BIN', antigravity: 'ANTIGRAVITY_BIN' };
    const body = candidates.map(candidate => `${envNames[candidate.provider]}=${candidate.candidateBin}`).join('\n');
    await writeFile(resolve(githubEnv), `${body}\n`, { flag: 'a' });
  }
  return manifest;
}

function parseArgs(argv) {
  const options = { outputDir: 'artifacts/runtimes', githubEnv: null, providers: null };
  for (let index = 0; index < argv.length; index += 1) {
    const arg = argv[index];
    if (arg === '--output') options.outputDir = argv[++index];
    else if (arg === '--github-env') options.githubEnv = argv[++index];
    else if (arg === '--provider') {
      options.providers ??= [];
      options.providers.push(argv[++index]);
    }
    else throw new Error(`Unknown Runtime candidate argument ${arg}.`);
  }
  if (!options.outputDir) throw new Error('--output requires a path.');
  return options;
}

if (process.argv[1] && resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  buildManagedRuntimeCandidates(parseArgs(process.argv.slice(2))).then(manifest => {
    console.log(`prepared ${manifest.candidates.length} managed Runtime candidates`);
  }).catch(error => {
    console.error(error instanceof Error ? error.message : String(error));
    process.exitCode = 1;
  });
}
